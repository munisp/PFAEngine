package fcy

import (
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
)

// fakeSink captures SaveSnapshot calls for persistence assertions.
type fakeSink struct {
	saved map[string]persist.Snapshot
}

func newFakeSink() *fakeSink { return &fakeSink{saved: map[string]persist.Snapshot{}} }

func (f *fakeSink) SaveSnapshot(kind, tenantID, entityID string, payload []byte) error {
	f.saved[kind+"|"+tenantID+"|"+entityID] = persist.Snapshot{
		Kind: kind, TenantID: tenantID, EntityID: entityID, Payload: append([]byte{}, payload...),
	}
	return nil
}

func (f *fakeSink) DeleteSnapshot(kind, tenantID, entityID string) error {
	delete(f.saved, kind+"|"+tenantID+"|"+entityID)
	return nil
}

func (f *fakeSink) snapshots() []persist.Snapshot {
	out := make([]persist.Snapshot, 0, len(f.saved))
	for _, v := range f.saved {
		out = append(out, v)
	}
	return out
}

func TestEngineOpenIdempotent(t *testing.T) {
	e := NewEngine()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a, created := e.Open("t1", "mem-1", at)
	if !created || a.Retirement != 0 || a.Contingent != 0 {
		t.Fatalf("first open: %+v created=%v", a, created)
	}
	a2, created2 := e.Open("t1", "mem-1", at.AddDate(1, 0, 0))
	if created2 {
		t.Fatal("re-open must be idempotent (created=false)")
	}
	if !a2.OpenedAt.Equal(at) {
		t.Fatalf("re-open reset OpenedAt: %v", a2.OpenedAt)
	}
	// Tenant scoping: same member ID under another tenant is distinct.
	if _, created := e.Open("t2", "mem-1", at); !created {
		t.Fatal("tenant scoping lost")
	}
}

func TestEngineContributeAtomicPost(t *testing.T) {
	e := NewEngine()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e.Open("t1", "mem-1", at)

	postErr := errors.New("ledger down")
	if _, err := e.Contribute("t1", "mem-1", 10000, at, func() error { return postErr }); !errors.Is(err, postErr) {
		t.Fatalf("expected post error, got %v", err)
	}
	a, _ := e.Account("t1", "mem-1")
	if a.Retirement != 0 || a.Contingent != 0 {
		t.Fatalf("failed post must leave account untouched: %+v", a)
	}
	if _, err := e.Contribute("t1", "mem-1", 10000, at, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	a, _ = e.Account("t1", "mem-1")
	if a.Retirement != 6000 || a.Contingent != 4000 {
		t.Fatalf("split: %+v", a)
	}
	if _, err := e.Contribute("t1", "ghost", 100, at, nil); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("missing account: %v", err)
	}
	if _, err := e.Contribute("t1", "mem-1", 0, at, nil); !errors.Is(err, ErrNonPositive) {
		t.Fatalf("non-positive: %v", err)
	}
}

func TestEngineWithdrawAtomicRules(t *testing.T) {
	e := NewEngine()
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e.Open("t1", "mem-1", opened)
	e.Contribute("t1", "mem-1", 100000, opened, nil)

	// Seasoning violation: no ledger post attempted, account untouched.
	posted := false
	_, err := e.Withdraw("t1", "mem-1", 1000, opened.AddDate(0, 3, 0), func() error { posted = true; return nil })
	if !errors.Is(err, ErrSeasoning) {
		t.Fatalf("expected seasoning, got %v", err)
	}
	if posted {
		t.Fatal("rule violation must never reach the ledger")
	}
	// Ledger failure after validation: withdrawal not committed.
	postErr := errors.New("post failed")
	_, err = e.Withdraw("t1", "mem-1", 1000, opened.AddDate(0, 6, 0), func() error { return postErr })
	if !errors.Is(err, postErr) {
		t.Fatalf("expected post error, got %v", err)
	}
	a, _ := e.Account("t1", "mem-1")
	if a.Contingent != 40000 || a.TotalWithdrawals != 0 {
		t.Fatalf("failed post committed withdrawal: %+v", a)
	}
	// Happy path.
	if _, err := e.Withdraw("t1", "mem-1", 1000, opened.AddDate(0, 6, 0), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	a, _ = e.Account("t1", "mem-1")
	if a.Contingent != 39000 || a.TotalWithdrawals != 1 {
		t.Fatalf("withdraw: %+v", a)
	}
}

func TestEngineReturnLifecycle(t *testing.T) {
	e := NewEngine()
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if _, err := e.InitiateReturn("t1", "", 100, at, nil); !errors.Is(err, ErrBadRef) {
		t.Fatalf("empty ref: %v", err)
	}
	if _, err := e.InitiateReturn("t1", "r1", 0, at, nil); !errors.Is(err, ErrNonPositive) {
		t.Fatalf("non-positive: %v", err)
	}
	ret, err := e.InitiateReturn("t1", "r1", 250000, at, func() error { return nil })
	if err != nil || ret.State != ReturnInitiated {
		t.Fatalf("initiate: %+v %v", ret, err)
	}
	if _, err := e.InitiateReturn("t1", "r1", 250000, at, nil); !errors.Is(err, ErrReturnExists) {
		t.Fatalf("duplicate: %v", err)
	}
	// Post failure records nothing.
	if _, err := e.InitiateReturn("t1", "r2", 100, at, func() error { return errors.New("x") }); err == nil {
		t.Fatal("post failure must surface")
	}
	if _, ok := e.Return("t1", "r2"); ok {
		t.Fatal("failed post left a return record")
	}
	done, err := e.MarkReturned("t1", "r1", at.Add(24*time.Hour))
	if err != nil || done.State != ReturnReturned {
		t.Fatalf("mark returned: %+v %v", done, err)
	}
	if _, err := e.MarkReturned("t1", "ghost", at); !errors.Is(err, ErrNoReturn) {
		t.Fatalf("missing return: %v", err)
	}
}

func TestEnginePersistenceRoundTrip(t *testing.T) {
	sink := newFakeSink()
	e := NewEngine()
	e.AttachSink(sink)
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e.Open("t1", "mem-1", opened)
	e.Contribute("t1", "mem-1", 100000, opened, nil)
	e.Withdraw("t1", "mem-1", 1000, opened.AddDate(0, 6, 0), nil)
	e.InitiateReturn("t1", "r1", 500, opened, nil)

	// Rehydrate a fresh engine from the same snapshots.
	e2 := NewEngine()
	if err := e2.Restore(sink.snapshots()); err != nil {
		t.Fatal(err)
	}
	a, ok := e2.Account("t1", "mem-1")
	if !ok || a.Retirement != 60000 || a.Contingent != 39000 || a.TotalWithdrawals != 1 {
		t.Fatalf("restored account: %+v ok=%v", a, ok)
	}
	ret, ok := e2.Return("t1", "r1")
	if !ok || ret.State != ReturnInitiated || ret.AmountCents != 500 {
		t.Fatalf("restored return: %+v ok=%v", ret, ok)
	}
	// Restore tolerates foreign kinds.
	if err := e2.Restore([]persist.Snapshot{{Kind: "other.kind", Payload: []byte(`{}`)}}); err != nil {
		t.Fatal(err)
	}
}
