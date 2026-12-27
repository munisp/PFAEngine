package ledger

// Wave 31 perf pass: the incremental net-balance + reference projections
// must be EXACTLY equivalent to a full journal replay under every
// mutation path (Post, Reverse, Restore merge), and HasReference must
// match the reference set a linear scan would find.

import (
	"context"
	"fmt"
	"testing"

	"github.com/munisp/pfaengine/internal/money"
)

// bruteReplay recomputes balances by scanning the journal — the pre-Wave-31
// Balance semantics — used as the equivalence oracle.
func bruteReplay(l *Ledger, accountID string) money.Kobo {
	a, ok := l.accounts[accountID]
	if !ok {
		return 0
	}
	var bal int64
	for _, e := range l.Entries() {
		for _, p := range e.Postings {
			if p.AccountID != accountID {
				continue
			}
			if a.Type.NormalDebit() {
				bal += int64(p.Debit) - int64(p.Credit)
			} else {
				bal += int64(p.Credit) - int64(p.Debit)
			}
		}
	}
	return money.Kobo(bal)
}

func TestBalanceProjectionMatchesReplay(t *testing.T) {
	l := New()
	accts := []Account{
		{ID: "cash", TenantID: "t1", Name: "Cash", Type: Asset, Currency: "NGN"},
		{ID: "rsa", TenantID: "t1", Name: "RSA", Type: Liability, Currency: "NGN"},
		{ID: "fee", TenantID: "t1", Name: "Fees", Type: Income, Currency: "NGN"},
		{ID: "ops", TenantID: "t1", Name: "Ops", Type: Expense, Currency: "NGN"},
	}
	for _, a := range accts {
		if err := l.OpenAccount(a); err != nil {
			t.Fatal(err)
		}
	}
	// Mixed posts: plain, multi-credit split, reversal.
	var firstID string
	for i := 0; i < 50; i++ {
		amt := money.Kobo(1000 + int64(i)*7)
		fee := money.Kobo(10 + int64(i%5))
		e, err := l.Post("t1", "contrib", fmt.Sprintf("R-%d", i), []Posting{
			{AccountID: "cash", Debit: amt},
			{AccountID: "rsa", Credit: amt - fee},
			{AccountID: "fee", Credit: fee},
		})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstID = e.ID
		}
	}
	if _, err := l.Post("t1", "ops spend", "OPS-1", []Posting{
		{AccountID: "ops", Debit: 5000},
		{AccountID: "cash", Credit: 5000},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reverse(firstID, "correction"); err != nil {
		t.Fatal(err)
	}

	// Balance == brute-force replay for every account (and zero for an
	// unknown account), TrialBalance == per-account replay.
	for _, a := range accts {
		if got, want := l.Balance(a.ID), bruteReplay(l, a.ID); got != want {
			t.Fatalf("Balance(%s) = %d, replay says %d", a.ID, got, want)
		}
	}
	if got := l.Balance("nope"); got != 0 {
		t.Fatalf("Balance(unknown) = %d, want 0", got)
	}
	tb := l.TrialBalance()
	if len(tb) != len(accts) {
		t.Fatalf("TrialBalance size = %d, want %d", len(tb), len(accts))
	}
	for _, a := range accts {
		if tb[a.ID] != bruteReplay(l, a.ID) {
			t.Fatalf("TrialBalance[%s] = %d, replay says %d", a.ID, tb[a.ID], bruteReplay(l, a.ID))
		}
	}
	// Zero-unexplained-difference: total debit-normal == credit-normal.
	var debNorm, credNorm int64
	for _, a := range accts {
		if a.Type.NormalDebit() {
			debNorm += int64(tb[a.ID])
		} else {
			credNorm += int64(tb[a.ID])
		}
	}
	if debNorm != credNorm {
		t.Fatalf("trial imbalance: debit-normal %d != credit-normal %d", debNorm, credNorm)
	}
}

func TestRestoreKeepsProjectionsCurrent(t *testing.T) {
	// Engine A posts and write-throughs; engine B restores the durable
	// journal — B's Balance/TrialBalance/reference index must reflect the
	// merged entries exactly (the ref index matters: shadow-mirror
	// dedupe relies on restored refs being visible to HasReference).
	repo := newFakeRepo()
	a := New()
	b := New()
	for _, eng := range []*Ledger{a, b} {
		eng.AttachRepo(repo)
		for _, acct := range []Account{
			{ID: "cash", TenantID: "t1", Name: "Cash", Type: Asset, Currency: "NGN"},
			{ID: "rsa", TenantID: "t1", Name: "RSA", Type: Liability, Currency: "NGN"},
		} {
			if err := eng.OpenAccount(acct); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := a.Post("t1", "c", "SHARED-1", []Posting{
		{AccountID: "cash", Debit: 42000},
		{AccountID: "rsa", Credit: 42000},
	}); err != nil {
		t.Fatal(err)
	}
	applied, err := b.Restore(context.Background(), "t1")
	if err != nil || applied != 1 {
		t.Fatalf("Restore = %d, %v; want 1, nil", applied, err)
	}
	if got := b.Balance("cash"); got != 42000 {
		t.Fatalf("restored Balance = %d, want 42000", got)
	}
	if !b.HasReference("SHARED-1") {
		t.Fatal("HasReference missed a restored reference — shadow dedupe would double-post")
	}
	// Idempotent re-restore changes nothing.
	if applied, err = b.Restore(context.Background(), "t1"); err != nil || applied != 0 {
		t.Fatalf("re-Restore = %d, %v; want 0, nil", applied, err)
	}
	if got := b.Balance("cash"); got != 42000 {
		t.Fatalf("Balance after re-Restore = %d, want 42000", got)
	}
}

func TestHasReference(t *testing.T) {
	l := setup(t)
	if l.HasReference("R-X") {
		t.Fatal("HasReference true before any post")
	}
	if l.HasReference("") {
		t.Fatal("empty reference must never match")
	}
	if _, err := l.Post("t1", "m", "R-X", []Posting{
		{AccountID: "custody-cash", Debit: 100},
		{AccountID: "member-rsa:m1", Credit: 100},
	}); err != nil {
		t.Fatal(err)
	}
	if !l.HasReference("R-X") {
		t.Fatal("HasReference false after post")
	}
	// A post with an empty reference must not poison the index.
	if _, err := l.Post("t1", "m", "", []Posting{
		{AccountID: "custody-cash", Debit: 100},
		{AccountID: "member-rsa:m1", Credit: 100},
	}); err != nil {
		t.Fatal(err)
	}
	if l.HasReference("") {
		t.Fatal("empty reference indexed")
	}
}
