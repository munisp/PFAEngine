package ledger

// Wave 32 (fund-flow atomicity): fail-closed persist mode + the
// background durability retry queue.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// togglableRepo fails SaveEntry while down, then accepts writes.
type togglableRepo struct {
	mu      sync.Mutex
	down    bool
	saved   map[string]Entry
	loadErr error
}

func (r *togglableRepo) SaveEntry(_ context.Context, tenantID string, e Entry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.down {
		return errors.New("pg: connection refused")
	}
	if r.saved == nil {
		r.saved = map[string]Entry{}
	}
	if prev, ok := r.saved[e.ID]; ok && prev.Reference != e.Reference {
		return ErrIDCollision
	}
	r.saved[e.ID] = e
	return nil
}

func (r *togglableRepo) LoadAll(context.Context, string) ([]Entry, error) { return nil, r.loadErr }

func (r *togglableRepo) recover() { r.mu.Lock(); r.down = false; r.mu.Unlock() }
func (r *togglableRepo) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.saved)
}

func openTestAccount(t *testing.T, l *Ledger, id string) {
	t.Helper()
	if err := l.OpenAccount(Account{ID: id, TenantID: "t1", Name: id, Type: Asset, Currency: "NGN"}); err != nil {
		t.Fatal(err)
	}
}

func TestPersistFailClosedRejectsAndKeepsJournalsInLockstep(t *testing.T) {
	repo := &togglableRepo{down: true}
	l := New()
	l.AttachRepo(repo)
	l.SetPersistFailClosed(true)
	openTestAccount(t, l, "a")
	openTestAccount(t, l, "b")

	prev := OnError
	var reported error
	OnError = func(err error) { reported = err }
	defer func() { OnError = prev }()

	_, err := l.Post("t1", "m", "ref-fc-1", []Posting{
		{AccountID: "a", Debit: 100}, {AccountID: "b", Credit: 100},
	})
	if err == nil {
		t.Fatal("fail-closed Post must return the persistence error")
	}
	if reported == nil {
		t.Fatal("failure must still be reported via OnError")
	}
	// Lockstep: the entry is in NEITHER journal.
	if l.Balance("a") != 0 || l.Balance("b") != 0 {
		t.Fatal("fail-closed post must not touch the in-memory projection")
	}
	if l.HasReference("ref-fc-1") {
		t.Fatal("fail-closed post must not index the reference")
	}
	if repo.count() != 0 {
		t.Fatal("nothing may be durable")
	}
	// Recovery: the caller's idempotent retry (same reference) succeeds.
	repo.recover()
	if _, err := l.Post("t1", "m", "ref-fc-1", []Posting{
		{AccountID: "a", Debit: 100}, {AccountID: "b", Credit: 100},
	}); err != nil {
		t.Fatalf("idempotent re-post after recovery: %v", err)
	}
	if l.Balance("a") != 100 || repo.count() != 1 {
		t.Fatal("recovered post must land in both journals exactly once")
	}
}

func TestPersistFailOpenQueuesAndRetryFlushes(t *testing.T) {
	repo := &togglableRepo{down: true}
	l := New()
	l.AttachRepo(repo)
	openTestAccount(t, l, "a")
	openTestAccount(t, l, "b")

	prev := OnError
	OnError = func(error) {}
	defer func() { OnError = prev }()

	// Default mode: hot path holds, entry queued for retry.
	if _, err := l.Post("t1", "m", "ref-retry-1", []Posting{
		{AccountID: "a", Debit: 700}, {AccountID: "b", Credit: 700},
	}); err != nil {
		t.Fatalf("fail-open hot path must hold: %v", err)
	}
	if l.Balance("a") != 700 {
		t.Fatal("in-memory projection must reflect the post immediately")
	}
	if l.PersistQueueDepth() != 1 {
		t.Fatalf("entry must be queued for durability retry, depth=%d", l.PersistQueueDepth())
	}
	if l.PersistFailures() != 1 {
		t.Fatalf("failure counter must increment, got %d", l.PersistFailures())
	}
	if repo.count() != 0 {
		t.Fatal("nothing durable while the repo is down")
	}

	// Repo recovers: one flush makes the queued entry durable.
	repo.recover()
	l.flushRetry()
	if l.PersistQueueDepth() != 0 {
		t.Fatalf("flush must drain the queue, depth=%d", l.PersistQueueDepth())
	}
	if repo.count() != 1 {
		t.Fatal("flushed entry must be durable exactly once")
	}
	// Flushing again is a no-op (idempotent by content).
	l.flushRetry()
	if repo.count() != 1 {
		t.Fatal("re-flush must not duplicate the durable entry")
	}
}

func TestPersistRetryLoopEndToEnd(t *testing.T) {
	repo := &togglableRepo{down: true}
	l := New()
	l.AttachRepo(repo)
	openTestAccount(t, l, "a")
	openTestAccount(t, l, "b")

	prev := OnError
	OnError = func(error) {}
	defer func() { OnError = prev }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.StartPersistRetry(ctx, 20*time.Millisecond)
	l.StartPersistRetry(ctx, 20*time.Millisecond) // idempotent second call

	if _, err := l.Post("t1", "m", "ref-loop-1", []Posting{
		{AccountID: "a", Debit: 50}, {AccountID: "b", Credit: 50},
	}); err != nil {
		t.Fatal(err)
	}
	repo.recover()
	deadline := time.Now().Add(2 * time.Second)
	for l.PersistQueueDepth() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if l.PersistQueueDepth() != 0 {
		t.Fatal("retry loop did not drain the queue")
	}
	if repo.count() != 1 {
		t.Fatal("retry loop did not make the entry durable")
	}
}

func TestPersistRetryDropsCollisionWithEscalation(t *testing.T) {
	repo := &togglableRepo{down: true}
	l := New()
	l.AttachRepo(repo)
	openTestAccount(t, l, "a")
	openTestAccount(t, l, "b")

	prev := OnError
	var escalated []string
	OnError = func(err error) { escalated = append(escalated, err.Error()) }
	defer func() { OnError = prev }()

	e, err := l.Post("t1", "m", "ref-coll-1", []Posting{
		{AccountID: "a", Debit: 10}, {AccountID: "b", Credit: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	if l.PersistQueueDepth() != 1 {
		t.Fatal("entry must be queued")
	}
	// Simulate a cross-engine collision: the durable store now holds
	// DIFFERENT content under the same ID (cannot remint — the in-memory
	// journal already carries this ID).
	repo.recover()
	repo.mu.Lock()
	if repo.saved == nil {
		repo.saved = map[string]Entry{}
	}
	repo.saved[e.ID] = Entry{ID: e.ID, TenantID: "t1", Reference: "someone-else"}
	repo.mu.Unlock()
	l.flushRetry()
	if l.PersistQueueDepth() != 0 {
		t.Fatal("unresolvable collision must leave the queue (escalated, not retried forever)")
	}
	found := false
	for _, m := range escalated {
		if strings.Contains(m, "durable ID collision") {
			found = true
		}
	}
	if !found {
		t.Fatal("collision must escalate via OnError for parity reconciliation")
	}
}
