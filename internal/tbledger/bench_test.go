package tbledger

import (
	"context"
	"fmt"
	"testing"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

// benchEngine returns an Engine over the recording FakeClient with the
// two-account contribution fixture open — the write hot path measured
// hermetically (no cluster needed).
func benchEngine(b *testing.B) *Engine {
	b.Helper()
	e := New(NewFakeClient())
	ctx := context.Background()
	for _, a := range []ledger.Account{
		{ID: "cash", TenantID: "t1", Name: "Custodian Cash", Type: ledger.Asset, Currency: "NGN"},
		{ID: "rsa", TenantID: "t1", Name: "RSA Liability", Type: ledger.Liability, Currency: "NGN"},
	} {
		if err := e.OpenAccount(ctx, a); err != nil {
			b.Fatal(err)
		}
	}
	return e
}

// BenchmarkEnginePost measures the client-side cost of one journal entry:
// validation + deterministic ID hashing + the linked CreateTransfers call
// (Wave 31 perf pass, against the FakeClient's v0.17.0 result codes).
func BenchmarkEnginePost(b *testing.B) {
	e := benchEngine(b)
	ctx := context.Background()
	amt := money.Kobo(14400000)
	postings := []ledger.Posting{
		{AccountID: "cash", Debit: amt},
		{AccountID: "rsa", Credit: amt},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.Post(ctx, "t1", "bench", fmt.Sprintf("BENCH-%d", i), postings); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkEnginePostWide measures a 1-debit : 8-credit entry (9 linked
// transfer legs) — the multi-pair buildTransfers path.
func BenchmarkEnginePostWide(b *testing.B) {
	e := New(NewFakeClient())
	ctx := context.Background()
	if err := e.OpenAccount(ctx, ledger.Account{ID: "cash", TenantID: "t1", Name: "Cash", Type: ledger.Asset, Currency: "NGN"}); err != nil {
		b.Fatal(err)
	}
	postings := []ledger.Posting{{AccountID: "cash", Debit: money.Kobo(8000)}}
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("rsa-%d", i)
		if err := e.OpenAccount(ctx, ledger.Account{ID: id, TenantID: "t1", Name: id, Type: ledger.Liability, Currency: "NGN"}); err != nil {
			b.Fatal(err)
		}
		postings = append(postings, ledger.Posting{AccountID: id, Credit: money.Kobo(1000)})
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.Post(ctx, "t1", "bench", fmt.Sprintf("WIDE-%d", i), postings); err != nil {
			b.Fatal(err)
		}
	}
}
