package ledger_test

// Wave 31 perf pass: end-to-end write-through benchmark against a live
// Postgres (TEST_DATABASE_URL) — Ledger.Post with the durable Repo
// attached, the production money path. It exists to quantify honestly
// where the per-entry ceiling comes from (the engine holds its journal
// mutex across the synchronous PG round-trip).
//
// The durable journal is WORM (0013): reruns against a database that
// already holds le-N rows fail the engine's bounded collision-retry, so
// run this against a freshly migrated database (same convention as
// store/ledger_repo_test.go).

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/store"
)

func BenchmarkPostWriteThroughLive(b *testing.B) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		b.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()

	var persistFailures atomic.Int64
	prevOnError := ledger.OnError
	ledger.OnError = func(error) { persistFailures.Add(1) }
	defer func() { ledger.OnError = prevOnError }()

	l := ledger.New()
	for _, a := range []ledger.Account{
		{ID: "bench-cash", TenantID: "t-bench", Name: "Cash", Type: ledger.Asset, Currency: "NGN"},
		{ID: "bench-rsa", TenantID: "t-bench", Name: "RSA", Type: ledger.Liability, Currency: "NGN"},
	} {
		if err := l.OpenAccount(a); err != nil {
			b.Fatal(err)
		}
	}
	l.AttachRepo(store.NewLedgerRepo(db))

	amt := money.Kobo(12500)
	postings := []ledger.Posting{
		{AccountID: "bench-cash", Debit: amt},
		{AccountID: "bench-rsa", Credit: amt},
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := l.Post("t-bench", "bench", fmt.Sprintf("BENCH-LIVE-%d", i), postings); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if f := persistFailures.Load(); f > 0 {
		b.Fatalf("%d write-through failures — the WORM journal already holds le-N rows from earlier runs; rerun against a fresh database", f)
	}
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "entries/s")
}
