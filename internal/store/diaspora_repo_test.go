package store

// Wave 33 (Track 4) diaspora rail persistence: Postgres round-trip for
// DiasporaRepo (sponsor register + status transitions, consent links,
// WORM remittance rows incl. the money-column guard trigger and the
// delete block, schedules with the run watermark) — the contract
// diaspora.Rail.Restore consumes. Live-DB coverage is gated on
// TEST_DATABASE_URL with db/migrations applied through 0047_diaspora.sql.

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/diaspora"
	"github.com/munisp/pfaengine/internal/money"
)

func openDiasporaRepo(t *testing.T) (*DiasporaRepo, string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	tenant := "diaspora-repo-" + time.Now().Format("20060102150405.000000000")
	// Wipe residue from prior runs — scoped to the diaspora-repo- test
	// tenant prefix, never real data. (Remittance DELETE is WORM-blocked
	// by design, so cleanup relies on the unique-per-run tenant.)
	for _, q := range []string{
		`DELETE FROM diaspora_schedule WHERE tenant_id LIKE 'diaspora-repo-%'`,
		`DELETE FROM diaspora_link WHERE tenant_id LIKE 'diaspora-repo-%'`,
		`DELETE FROM diaspora_sponsor WHERE tenant_id LIKE 'diaspora-repo-%'`,
	} {
		if _, err := db.sql.ExecContext(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	return NewDiasporaRepo(db), tenant
}

func diasporaTestSponsor(tenant, id string) diaspora.Sponsor {
	return diaspora.Sponsor{
		TenantID: tenant, ID: id, FullName: "Ada Lovelace", Country: "GB",
		Email: "ada@example.uk", IDDocRef: "passport-1",
		Status:    diaspora.SponsorPending,
		CreatedAt: time.Date(2026, 2, 10, 9, 0, 0, 0, time.UTC),
	}
}

func TestDiasporaRepoSponsorRoundTrip(t *testing.T) {
	repo, tenant := openDiasporaRepo(t)
	ctx := context.Background()

	sp := diasporaTestSponsor(tenant, "ds-000001")
	if err := repo.SaveSponsor(ctx, sp); err != nil {
		t.Fatal(err)
	}
	loaded, err := repo.LoadSponsors(ctx, tenant)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("load = %v %d", err, len(loaded))
	}
	if loaded[0].Status != diaspora.SponsorPending || loaded[0].FullName != "Ada Lovelace" {
		t.Fatalf("loaded = %+v", loaded[0])
	}
	// Status transition upsert (the only mutable column).
	sp.Status = diaspora.SponsorActive
	if err := repo.SaveSponsor(ctx, sp); err != nil {
		t.Fatal(err)
	}
	loaded, _ = repo.LoadSponsors(ctx, tenant)
	if loaded[0].Status != diaspora.SponsorActive {
		t.Fatalf("status after activate = %s", loaded[0].Status)
	}
	// Identity payload is frozen by the guard trigger (raw SQL — the
	// trigger is the enforcement against ANY writer, not just the repo).
	mut := sp
	mut.Email = "mallory@evil.example"
	if err := repo.SaveSponsor(ctx, mut); err != nil {
		t.Fatalf("narrow upsert should ignore frozen columns: %v", err)
	}
	err = repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, uerr := tx.ExecContext(ctx,
			`UPDATE diaspora_sponsor SET email = 'mallory@evil.example' WHERE tenant_id = $1 AND id = 'ds-000001'`, tenant)
		return uerr
	})
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("identity rewrite = %v, want guard rejection", err)
	}
}

func TestDiasporaRepoLinkAndConsent(t *testing.T) {
	repo, tenant := openDiasporaRepo(t)
	ctx := context.Background()
	if err := repo.SaveSponsor(ctx, diasporaTestSponsor(tenant, "ds-000001")); err != nil {
		t.Fatal(err)
	}
	l := diaspora.Link{
		TenantID: tenant, ID: "dl-000001", SponsorID: "ds-000001",
		BeneficiaryRSA: "RSA-001", Consent: diaspora.ConsentPending,
		CreatedAt: time.Date(2026, 2, 10, 10, 0, 0, 0, time.UTC),
	}
	if err := repo.SaveLink(ctx, l); err != nil {
		t.Fatal(err)
	}
	// Unique (sponsor, rsa) pair.
	dup := l
	dup.ID = "dl-000002"
	if err := repo.SaveLink(ctx, dup); err == nil {
		t.Fatal("duplicate (sponsor, rsa) link accepted")
	}
	// Grant consent.
	now := time.Date(2026, 2, 10, 11, 0, 0, 0, time.UTC)
	l.Consent = diaspora.ConsentGranted
	l.ConsentAt = &now
	if err := repo.SaveLink(ctx, l); err != nil {
		t.Fatal(err)
	}
	loaded, err := repo.LoadLinks(ctx, tenant)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("load = %v %d", err, len(loaded))
	}
	if loaded[0].Consent != diaspora.ConsentGranted || loaded[0].ConsentAt == nil {
		t.Fatalf("loaded link = %+v", loaded[0])
	}
	// The edge is frozen (raw SQL — the trigger enforces for any writer).
	err = repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, uerr := tx.ExecContext(ctx,
			`UPDATE diaspora_link SET beneficiary_rsa = 'RSA-999' WHERE tenant_id = $1 AND id = 'dl-000001'`, tenant)
		return uerr
	})
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("edge rewrite = %v, want guard rejection", err)
	}
}

func TestDiasporaRepoRemittanceWORM(t *testing.T) {
	repo, tenant := openDiasporaRepo(t)
	ctx := context.Background()
	if err := repo.SaveSponsor(ctx, diasporaTestSponsor(tenant, "ds-000001")); err != nil {
		t.Fatal(err)
	}
	rem := diaspora.Remittance{
		TenantID: tenant, ID: "dr-000001", SponsorID: "ds-000001",
		LinkID: "dl-000001", BeneficiaryRSA: "RSA-001", Currency: "USD",
		AmountCents: 100_00, FXRateMicros: 1_500_000_000,
		NGNKobo: money.Kobo(15_000_000), LedgerRef: "diaspora:in:dr-000001",
		Status:    diaspora.RemitInitiated,
		CreatedAt: time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC),
	}
	if err := repo.SaveRemittance(ctx, rem); err != nil {
		t.Fatal(err)
	}
	// Settle: status + settled_at update.
	settledAt := rem.CreatedAt.Add(time.Hour)
	rem.Status = diaspora.RemitSettled
	rem.SettledAt = &settledAt
	rem.LedgerEntryID = "le-1"
	if err := repo.SaveRemittance(ctx, rem); err != nil {
		t.Fatal(err)
	}
	loaded, err := repo.LoadRemittances(ctx, tenant)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("load = %v %d", err, len(loaded))
	}
	got := loaded[0]
	if got.Status != diaspora.RemitSettled || got.SettledAt == nil ||
		got.NGNKobo != money.Kobo(15_000_000) || got.FXRateMicros != 1_500_000_000 {
		t.Fatalf("loaded remittance = %+v", got)
	}
	// ledger_ref uniqueness: a different row reusing the ref is rejected.
	clash := diaspora.Remittance{
		TenantID: tenant, ID: "dr-000002", SponsorID: "ds-000001",
		LinkID: "dl-000001", BeneficiaryRSA: "RSA-001", Currency: "USD",
		AmountCents: 5_00, FXRateMicros: 1_500_000_000,
		NGNKobo: money.Kobo(750_000), LedgerRef: "diaspora:in:dr-000001",
		Status:    diaspora.RemitInitiated,
		CreatedAt: rem.CreatedAt,
	}
	if err := repo.SaveRemittance(ctx, clash); err == nil {
		t.Fatal("ledger_ref clash accepted")
	}
	// Money columns are frozen by the guard trigger (raw SQL — the
	// trigger is the enforcement against ANY writer, not just the repo).
	err = repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, uerr := tx.ExecContext(ctx,
			`UPDATE diaspora_remittance SET ngn_kobo = 1 WHERE tenant_id = $1 AND id = 'dr-000001'`, tenant)
		return uerr
	})
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("money rewrite = %v, want guard rejection", err)
	}
	// DELETE is blocked (WORM).
	if err := repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, derr := tx.ExecContext(ctx,
			`DELETE FROM diaspora_remittance WHERE tenant_id = $1 AND id = 'dr-000001'`, tenant)
		return derr
	}); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("delete = %v, want WORM rejection", err)
	}
}

func TestDiasporaRepoScheduleRoundTrip(t *testing.T) {
	repo, tenant := openDiasporaRepo(t)
	ctx := context.Background()
	nextRun := time.Date(2026, 2, 17, 0, 0, 0, 0, time.UTC)
	sc := diaspora.Schedule{
		TenantID: tenant, ID: "dsc-000001", SponsorID: "ds-000001",
		LinkID: "dl-000001", BeneficiaryRSA: "RSA-001", Currency: "GBP",
		AmountCents: 200_00, Cadence: "WEEKLY", Active: true, NextRun: nextRun,
		CreatedAt: time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC),
	}
	if err := repo.SaveSchedule(ctx, sc); err != nil {
		t.Fatal(err)
	}
	// Run watermark advance (mutable bookkeeping).
	sc.LastRunDate = &nextRun
	sc.NextRun = nextRun.AddDate(0, 0, 7)
	if err := repo.SaveSchedule(ctx, sc); err != nil {
		t.Fatal(err)
	}
	loaded, err := repo.LoadSchedules(ctx, tenant)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("load = %v %d", err, len(loaded))
	}
	got := loaded[0]
	if !got.NextRun.Equal(nextRun.AddDate(0, 0, 7)) || got.LastRunDate == nil ||
		!got.LastRunDate.Equal(nextRun) || got.AmountCents != 200_00 {
		t.Fatalf("loaded schedule = %+v", got)
	}
	// Funding terms are frozen (raw SQL — the trigger enforces for any
	// writer).
	err = repo.db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, uerr := tx.ExecContext(ctx,
			`UPDATE diaspora_schedule SET amount_cents = 1 WHERE tenant_id = $1 AND id = 'dsc-000001'`, tenant)
		return uerr
	})
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("terms rewrite = %v, want guard rejection", err)
	}
}

func TestDiasporaRepoNilSafe(t *testing.T) {
	var repo *DiasporaRepo // nil receiver
	ctx := context.Background()
	if err := repo.SaveSponsor(ctx, diaspora.Sponsor{}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.LoadSponsors(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveRemittance(ctx, diaspora.Remittance{}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.LoadRemittances(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveLink(ctx, diaspora.Link{}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.LoadLinks(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveSchedule(ctx, diaspora.Schedule{}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.LoadSchedules(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
}
