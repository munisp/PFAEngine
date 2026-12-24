package ledger

// Wave 5 (0017): AccountRecorder write-through tests. The Postgres
// implementation (store.LedgerAccountRepo) is covered by DB-gated tests
// in internal/store.

import (
	"context"
	"errors"
	"sync"
	"testing"
)

type fakeRecorder struct {
	mu    sync.Mutex
	accts map[string]Account
	fail  error
}

func newFakeRecorder() *fakeRecorder { return &fakeRecorder{accts: map[string]Account{}} }

func (f *fakeRecorder) UpsertAccount(_ context.Context, tenantID string, a Account) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.accts[tenantID+"/"+a.ID] = a
	return nil
}

func TestOpenAccountWritesThroughToRecorder(t *testing.T) {
	l := New()
	fr := newFakeRecorder()
	l.AttachAccountRecorder(fr)
	a := Account{ID: "custody-cash", TenantID: "t1", Name: "Custody Cash", Type: Asset, Currency: "NGN"}
	if err := l.OpenAccount(a); err != nil {
		t.Fatal(err)
	}
	if got, ok := fr.accts["t1/custody-cash"]; !ok || got.Type != Asset {
		t.Fatalf("recorder missing account: %+v", fr.accts)
	}
	// Re-opening an existing account errors and does not touch the recorder.
	if err := l.OpenAccount(a); !errors.Is(err, ErrAccountExist) {
		t.Fatalf("re-open = %v, want ErrAccountExist", err)
	}
	// Detach: subsequent opens stay in-memory only.
	l.AttachAccountRecorder(nil)
	if err := l.OpenAccount(Account{ID: "rsa", TenantID: "t1", Type: Liability}); err != nil {
		t.Fatal(err)
	}
	if _, ok := fr.accts["t1/rsa"]; ok {
		t.Fatal("recorder saw account after detach")
	}
}

func TestOpenAccountRecorderFailureKeepsHotPath(t *testing.T) {
	l := New()
	fr := newFakeRecorder()
	fr.fail = errors.New("db down")
	l.AttachAccountRecorder(fr)
	var reported error
	prev := OnError
	OnError = func(err error) { reported = err }
	defer func() { OnError = prev }()
	if err := l.OpenAccount(Account{ID: "cash", TenantID: "t1", Type: Asset}); err != nil {
		t.Fatalf("hot path must survive recorder failure: %v", err)
	}
	if reported == nil {
		t.Fatal("recorder failure was silent")
	}
	if _, ok := l.accounts["cash"]; !ok {
		t.Fatal("account not registered after recorder failure")
	}
}

func TestAccountsSortedAndCopied(t *testing.T) {
	l := New()
	for _, id := range []string{"z-acct", "a-acct", "m-acct"} {
		if err := l.OpenAccount(Account{ID: id, TenantID: "t1", Type: Asset}); err != nil {
			t.Fatal(err)
		}
	}
	got := l.Accounts()
	if len(got) != 3 || got[0].ID != "a-acct" || got[1].ID != "m-acct" || got[2].ID != "z-acct" {
		t.Fatalf("Accounts not sorted: %+v", got)
	}
	got[0].Name = "mutated"
	if l.accounts["a-acct"].Name == "mutated" {
		t.Fatal("Accounts exposes internal account state")
	}
}
