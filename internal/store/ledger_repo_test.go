package store

// Wave 2 (money integrity): LedgerRepo tests. Nil-safety is exercised
// without a database; the round-trip is gated on TEST_DATABASE_URL
// (apply db/migrations/0001_init.sql — no later migration is required).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

func TestLedgerRepoNilSafe(t *testing.T) {
	ctx := context.Background()
	e := ledger.Entry{ID: "le-1", TenantID: "t1", Postings: []ledger.Posting{
		{AccountID: "cash", Debit: money.NGN(100)},
		{AccountID: "rsa", Credit: money.NGN(100)},
	}}
	for _, r := range []*LedgerRepo{nil, NewLedgerRepo(nil)} {
		if err := r.SaveEntry(ctx, "t1", e); err != nil {
			t.Fatalf("nil repo SaveEntry: %v", err)
		}
		if err := r.SavePosting(ctx, "t1", "le-1", e.Postings[0]); err != nil {
			t.Fatalf("nil repo SavePosting: %v", err)
		}
		ps, err := r.LoadPostings(ctx, "t1", "cash")
		if err != nil || ps != nil {
			t.Fatalf("nil repo LoadPostings = %v, %v", ps, err)
		}
		bal, err := r.ComputeBalance(ctx, "t1", "cash")
		if err != nil || bal != 0 {
			t.Fatalf("nil repo ComputeBalance = %d, %v", bal, err)
		}
		es, err := r.LoadAll(ctx, "t1")
		if err != nil || es != nil {
			t.Fatalf("nil repo LoadAll = %v, %v", es, err)
		}
	}
}

// TestLedgerRepoCrossEngineVisibility proves the audit fix: a posting made
// by one engine ("service A") is visible to a fresh engine ("service B")
// through Postgres — no shared memory, surviving restarts by construction.
func TestLedgerRepoCrossEngineVisibility(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := NewLedgerRepo(db)

	run := fmt.Sprintf("%d", time.Now().UnixNano())
	tenant := "t-ledgertest-" + run
	cashID := "cash-" + run
	rsaID := "rsa-" + run

	// Test-run cleanup keeps the integration test idempotent across
	// repeated runs against a persistent database (ledger_entry.id is a
	// global PK, so prior runs' "le-N" rows would collide). Once
	// 0013_worm_ledger.sql is applied the WORM triggers reject DELETE by
	// design; in that case prior runs' rows stay and the engine's
	// collision-retry (le-N advancing) absorbs them — bounded here so the
	// test fails loudly instead of silently degrading.
	worm := false
	if err := db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM ledger_posting WHERE entry_id IN
				(SELECT id FROM ledger_entry WHERE tenant_id LIKE 't-ledgertest-%')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`DELETE FROM ledger_entry WHERE tenant_id LIKE 't-ledgertest-%'`)
		return err
	}); err != nil {
		if !strings.Contains(err.Error(), "append-only") && !strings.Contains(err.Error(), "permission denied") {
			t.Fatal(err)
		}
		worm = true // WORM triggers active: journal is immutable, as intended
	}
	if worm {
		var maxSeq int
		if err := db.sql.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(CAST(substring(id FROM 4) AS int)),0)
			 FROM ledger_entry WHERE id ~ '^le-[0-9]+$'`).Scan(&maxSeq); err != nil {
			t.Fatal(err)
		}
		if maxSeq > 48 {
			t.Skipf("WORM ledger holds %d le-N rows from earlier runs; rerun against a fresh database", maxSeq)
		}
	}

	open := func(l *ledger.Ledger) {
		for _, a := range []ledger.Account{
			{ID: cashID, TenantID: tenant, Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"},
			{ID: rsaID, TenantID: tenant, Name: "RSA", Type: ledger.Liability, Currency: "NGN"},
		} {
			if err := l.OpenAccount(a); err != nil {
				t.Fatal(err)
			}
		}
	}

	// ---- "service A": post two entries + one reversal, write-through ----
	a := ledger.New()
	a.AttachRepo(repo)
	open(a)
	post := func(l *ledger.Ledger, k money.Kobo) ledger.Entry {
		e, err := l.Post(tenant, "contribution", "sched-"+run, []ledger.Posting{
			{AccountID: cashID, Debit: k},
			{AccountID: rsaID, Credit: k},
		})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e1 := post(a, money.NGN(1000))
	post(a, money.NGN(500))
	rev, err := a.Reverse(e1.ID, "correction")
	if err != nil {
		t.Fatal(err)
	}
	if rev.ReversalOf != e1.ID {
		t.Fatalf("reversal link lost: %q", rev.ReversalOf)
	}

	// Repo-level reads: raw debits-minus-credits and ordered postings.
	raw, err := repo.ComputeBalance(ctx, tenant, cashID)
	if err != nil {
		t.Fatal(err)
	}
	if raw != int64(money.NGN(500)) { // 1000 + 500 - 1000 reversal
		t.Fatalf("ComputeBalance = %d, want %d", raw, money.NGN(500))
	}
	ps, err := repo.LoadPostings(ctx, tenant, cashID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 3 { // debit 1000, debit 500, reversal credit 1000
		t.Fatalf("LoadPostings = %d postings, want 3", len(ps))
	}

	// ---- "service B": fresh engine rehydrates from Postgres only ----
	b := ledger.New()
	b.AttachRepo(repo)
	open(b)
	n, err := b.Restore(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("restore applied %d entries, want 3", n)
	}
	if got, want := b.Balance(cashID), a.Balance(cashID); got != want {
		t.Fatalf("cross-engine balance mismatch: B=%s A=%s", got.Naira(), want.Naira())
	}
	if got := b.Balance(rsaID); got != money.NGN(500) {
		t.Fatalf("B rsa balance = %s, want 500.00", got.Naira())
	}
	// Reversal-only corrections survive the round trip.
	var foundRev bool
	for _, e := range b.Entries() {
		if e.ID == rev.ID && e.ReversalOf == e1.ID {
			foundRev = true
		}
	}
	if !foundRev {
		t.Fatal("reversal entry with ReversalOf not visible after restore")
	}
	// Restore is idempotent.
	if n, _ := b.Restore(ctx, tenant); n != 0 {
		t.Fatalf("second restore applied %d entries, want 0", n)
	}

	// ---- B posts; A refreshes and sees it (cross-service visibility) ----
	post(b, money.NGN(250))
	if n, _ := a.Restore(ctx, tenant); n != 1 {
		t.Fatalf("A refresh applied %d entries, want 1", n)
	}
	if got, want := a.Balance(cashID), b.Balance(cashID); got != want {
		t.Fatalf("engines diverged after refresh: A=%s B=%s", got.Naira(), want.Naira())
	}

	// ---- idempotency + collision guard ----
	if err := repo.SaveEntry(ctx, tenant, e1); err != nil {
		t.Fatalf("idempotent re-save: %v", err)
	}
	tampered := e1
	tampered.Memo = "tampered"
	if err := repo.SaveEntry(ctx, tenant, tampered); !errors.Is(err, ledger.ErrIDCollision) {
		t.Fatalf("conflicting re-save = %v, want ErrIDCollision", err)
	}
	// SavePosting: idempotent on (entry_id, account_id); refuses orphans.
	if err := repo.SavePosting(ctx, tenant, e1.ID, e1.Postings[0]); err != nil {
		t.Fatalf("idempotent SavePosting: %v", err)
	}
	if err := repo.SavePosting(ctx, tenant, "no-such-entry", ledger.Posting{
		AccountID: cashID, Debit: money.NGN(1),
	}); err != nil {
		t.Fatalf("orphan SavePosting should be a no-op: %v", err)
	}
	raw2, err := repo.ComputeBalance(ctx, tenant, cashID)
	if err != nil {
		t.Fatal(err)
	}
	if raw2 != raw+int64(money.NGN(250)) {
		t.Fatalf("SavePosting mutated the journal: %d -> %d", raw, raw2)
	}

	// ---- tenant isolation through the join ----
	other, err := repo.ComputeBalance(ctx, tenant+"-other", cashID)
	if err != nil {
		t.Fatal(err)
	}
	if other != 0 {
		t.Fatalf("tenant leak: other tenant balance = %d", other)
	}
}
