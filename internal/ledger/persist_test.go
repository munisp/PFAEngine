package ledger

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/munisp/pfaengine/internal/money"
)

// fakeRepo is an in-memory ledger.Repo double; the Postgres
// implementation (store.LedgerRepo) is covered by DB-gated tests.
type fakeRepo struct {
	mu      sync.Mutex
	entries map[string]Entry // tenantID + "/" + id
	saved   int
	collide map[string]bool // IDs that always report ErrIDCollision
	fail    error           // non-ID failure injected into SaveEntry
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{entries: map[string]Entry{}, collide: map[string]bool{}}
}

func (f *fakeRepo) SaveEntry(_ context.Context, tenantID string, e Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.collide[e.ID] {
		return ErrIDCollision
	}
	if f.fail != nil {
		return f.fail
	}
	k := tenantID + "/" + e.ID
	if prev, ok := f.entries[k]; ok {
		if prev.Memo != e.Memo || prev.Reference != e.Reference || prev.ReversalOf != e.ReversalOf {
			return ErrIDCollision
		}
		return nil // idempotent re-save
	}
	f.entries[k] = e
	f.saved++
	return nil
}

func (f *fakeRepo) LoadAll(_ context.Context, tenantID string) ([]Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Entry
	for _, e := range f.entries {
		if e.TenantID == tenantID {
			out = append(out, e)
		}
	}
	return out, nil
}

func TestPostWritesThroughToRepo(t *testing.T) {
	l := setup(t)
	fr := newFakeRepo()
	l.AttachRepo(fr)
	e, err := l.Post("t1", "contribution", "sched-1", []Posting{
		{AccountID: "custody-cash", Debit: money.NGN(1000)},
		{AccountID: "member-rsa:m1", Credit: money.NGN(1000)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if fr.saved != 1 {
		t.Fatalf("expected 1 durable save, got %d", fr.saved)
	}
	got := fr.entries["t1/"+e.ID]
	if len(got.Postings) != 2 {
		t.Fatalf("durable entry missing postings: %+v", got)
	}
	rev, err := l.Reverse(e.ID, "correction")
	if err != nil {
		t.Fatal(err)
	}
	if rev.ReversalOf != e.ID {
		t.Fatalf("reversal link lost: %q", rev.ReversalOf)
	}
	if got := fr.entries["t1/"+rev.ID]; got.ReversalOf != e.ID {
		t.Fatalf("durable reversal missing ReversalOf: %+v", got)
	}
	if l.Balance("custody-cash") != 0 {
		t.Fatal("reversal should zero the balance")
	}
}

func TestRestoreMergesDurableJournalAcrossEngines(t *testing.T) {
	fr := newFakeRepo()
	a := setup(t)
	a.AttachRepo(fr)
	for i := 0; i < 3; i++ {
		if _, err := a.Post("t1", "c", "r", []Posting{
			{AccountID: "custody-cash", Debit: money.NGN(100)},
			{AccountID: "member-rsa:m1", Credit: money.NGN(100)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A second engine (another service) restores from the same repo.
	b := setup(t)
	b.AttachRepo(fr)
	n, err := b.Restore(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("restore applied %d entries, want 3", n)
	}
	if b.Balance("custody-cash") != a.Balance("custody-cash") {
		t.Fatalf("cross-engine balance mismatch: %v vs %v",
			b.Balance("custody-cash"), a.Balance("custody-cash"))
	}
	// Restore is idempotent.
	if n, _ := b.Restore(context.Background(), "t1"); n != 0 {
		t.Fatalf("second restore applied %d entries, want 0", n)
	}
	// B's next post continues past restored IDs (no collision).
	e, err := b.Post("t1", "c", "r", []Posting{
		{AccountID: "custody-cash", Debit: money.NGN(50)},
		{AccountID: "member-rsa:m1", Credit: money.NGN(50)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if e.ID != "le-4" {
		t.Fatalf("post-restore ID = %s, want le-4", e.ID)
	}
	// A refreshes and sees B's posting.
	if n, _ := a.Restore(context.Background(), "t1"); n != 1 {
		t.Fatalf("refresh applied %d entries, want 1", n)
	}
	if a.Balance("custody-cash") != b.Balance("custody-cash") {
		t.Fatal("engines diverged after refresh")
	}
}

func TestPostRetriesOnDurableIDCollision(t *testing.T) {
	l := setup(t)
	fr := newFakeRepo()
	fr.collide["le-1"] = true // another engine already owns le-1 durably
	l.AttachRepo(fr)
	e, err := l.Post("t1", "c", "r", []Posting{
		{AccountID: "custody-cash", Debit: money.NGN(100)},
		{AccountID: "member-rsa:m1", Credit: money.NGN(100)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if e.ID != "le-2" {
		t.Fatalf("collision retry minted %s, want le-2", e.ID)
	}
	if _, ok := fr.entries["t1/le-2"]; !ok {
		t.Fatal("retried entry was not persisted")
	}
	if l.Balance("custody-cash") != money.NGN(100) {
		t.Fatal("balance wrong after collision retry")
	}
}

func TestWriteThroughFailureKeepsHotPath(t *testing.T) {
	l := setup(t)
	fr := newFakeRepo()
	fr.fail = errors.New("db down")
	l.AttachRepo(fr)
	var reported error
	prev := OnError
	OnError = func(err error) { reported = err }
	defer func() { OnError = prev }()
	e, err := l.Post("t1", "c", "r", []Posting{
		{AccountID: "custody-cash", Debit: money.NGN(100)},
		{AccountID: "member-rsa:m1", Credit: money.NGN(100)},
	})
	if err != nil {
		t.Fatalf("hot path must survive persistence failure: %v", err)
	}
	if reported == nil {
		t.Fatal("persistence failure was silent")
	}
	if l.Balance("custody-cash") != money.NGN(100) {
		t.Fatal("in-memory balance wrong after persistence failure")
	}
	_ = e
}

func TestRestoreWithoutRepoIsNoop(t *testing.T) {
	l := setup(t)
	n, err := l.Restore(context.Background(), "t1")
	if err != nil || n != 0 {
		t.Fatalf("restore without repo = %d, %v; want 0, nil", n, err)
	}
	l.AttachRepo(nil) // detach is safe
	if n, err := l.Restore(context.Background(), "t1"); err != nil || n != 0 {
		t.Fatalf("restore after detach = %d, %v; want 0, nil", n, err)
	}
}
