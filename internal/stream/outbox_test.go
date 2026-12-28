package stream

// Wave 32: transactional-outbox relay — at-least-once drain, failure
// bookkeeping, no silent drops.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/store"
)

type fakeOutboxStore struct {
	mu         sync.Mutex
	rows       []store.OutboxRow
	published  map[int64]bool
	failures   map[int64]string
	fetchErr   error
	publishedC chan int64
}

func newFakeOutboxStore(rows ...store.OutboxRow) *fakeOutboxStore {
	return &fakeOutboxStore{rows: rows, published: map[int64]bool{}, failures: map[int64]string{}}
}

func (f *fakeOutboxStore) FetchUnpublishedOutbox(context.Context, int) ([]store.OutboxRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	var out []store.OutboxRow
	for _, r := range f.rows {
		if !f.published[r.ID] {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeOutboxStore) MarkOutboxPublished(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.published[id] = true
	if f.publishedC != nil {
		select {
		case f.publishedC <- id:
		default:
		}
	}
	return nil
}

func (f *fakeOutboxStore) MarkOutboxFailed(_ context.Context, id int64, err error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[id] = err.Error()
	return nil
}

func TestOutboxRelayPublishesAndMarks(t *testing.T) {
	fs := newFakeOutboxStore(
		store.OutboxRow{ID: 1, TenantID: "t1", EntryID: "le-1", Topic: "ledger.entry.posted", Payload: []byte(`{"entry_id":"le-1"}`), CreatedAt: time.Now()},
		store.OutboxRow{ID: 2, TenantID: "t1", EntryID: "le-2", Topic: "ledger.entry.posted", Payload: []byte(`{"entry_id":"le-2"}`), CreatedAt: time.Now()},
	)
	var published []string
	relay := NewOutboxRelay(fs, func(_ context.Context, row store.OutboxRow) error {
		published = append(published, row.EntryID)
		return nil
	}, 0, 0)
	relay.drainOnce(context.Background())
	if len(published) != 2 || published[0] != "le-1" || published[1] != "le-2" {
		t.Fatalf("all rows must publish in order: %v", published)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if !fs.published[1] || !fs.published[2] {
		t.Fatal("published rows must be marked")
	}
}

func TestOutboxRelayFailureKeepsRowAndRecordsError(t *testing.T) {
	fs := newFakeOutboxStore(
		store.OutboxRow{ID: 7, TenantID: "t1", EntryID: "le-7", Topic: "ledger.entry.posted", Payload: []byte(`{}`), CreatedAt: time.Now()},
	)
	pubErr := errors.New("broker unavailable")
	attempts := 0
	relay := NewOutboxRelay(fs, func(context.Context, store.OutboxRow) error {
		attempts++
		if attempts == 1 {
			return pubErr
		}
		return nil // second tick succeeds
	}, 0, 0)
	relay.drainOnce(context.Background())
	fs.mu.Lock()
	if fs.published[7] {
		t.Fatal("failed publish must NOT mark the row published")
	}
	if fs.failures[7] != "broker unavailable" {
		t.Fatalf("failure must be recorded for ops triage: %q", fs.failures[7])
	}
	fs.mu.Unlock()
	// The row stays unpublished, so the next tick retries it — at-least-once.
	relay.drainOnce(context.Background())
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if !fs.published[7] {
		t.Fatal("the retry tick must eventually publish the row")
	}
}

func TestOutboxRelaySurvivesFetchError(t *testing.T) {
	fs := newFakeOutboxStore()
	fs.fetchErr = errors.New("db down")
	calls := 0
	relay := NewOutboxRelay(fs, func(context.Context, store.OutboxRow) error { calls++; return nil }, 0, 0)
	relay.drainOnce(context.Background()) // must not panic, must not publish
	if calls != 0 {
		t.Fatal("no publish may happen when the outbox cannot be read")
	}
}

func TestOutboxRelayRunDrainsThenStops(t *testing.T) {
	fs := newFakeOutboxStore(
		store.OutboxRow{ID: 9, TenantID: "t1", EntryID: "le-9", Topic: "ledger.entry.posted", Payload: []byte(`{}`), CreatedAt: time.Now()},
	)
	fs.publishedC = make(chan int64, 1)
	relay := NewOutboxRelay(fs, func(context.Context, store.OutboxRow) error { return nil }, 10*time.Millisecond, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go relay.Run(ctx)
	select {
	case id := <-fs.publishedC:
		if id != 9 {
			t.Fatalf("wrong row published: %d", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not drain the backlog at boot")
	}
}

