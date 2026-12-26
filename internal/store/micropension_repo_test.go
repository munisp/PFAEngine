package store

// Wave 13 (Track B): PPP contingent-withdrawal 24h payout SLA durability
// — micropension_withdrawal (db/migrations/0027_child_rsa.sql)
// round-trips SaveWithdrawal/LoadWithdrawals, and the settle transition
// is guarded so a paid row can never flip back to unpaid. Live-DB
// coverage is gated on TEST_DATABASE_URL with migrations applied.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func openMicropensionRepo(t *testing.T) (*MicropensionRepo, string) {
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
	tenant := "micro-repo-" + time.Now().Format("20060102150405.000000000")
	// person.id is a GLOBAL primary key while the test mints a
	// deterministic person row for the FK: wipe prior test rows scoped to
	// the micro-repo- test-tenant prefix, never real data.
	for _, q := range []string{
		`DELETE FROM micropension_withdrawal WHERE tenant_id LIKE 'micro-repo-%'`,
		`DELETE FROM person WHERE tenant_id LIKE 'micro-repo-%'`,
	} {
		if _, err := db.sql.ExecContext(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.sql.ExecContext(context.Background(), `
		INSERT INTO person (id, tenant_id, full_name, dob) VALUES ('micro-repo-person', $1, 'PPP Saver', '1990-01-01')
		ON CONFLICT (id) DO NOTHING`, tenant); err != nil {
		t.Fatal(err)
	}
	return NewMicropensionRepo(db), tenant
}

func TestMicropensionRepoNilSafe(t *testing.T) {
	var repo *MicropensionRepo
	ctx := context.Background()
	if err := repo.SaveWithdrawal(ctx, MicropensionWithdrawal{ID: "w1", TenantID: "t"}); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.LoadWithdrawals(ctx, "t")
	if err != nil || rows != nil {
		t.Fatalf("nil LoadWithdrawals = %v, %v", rows, err)
	}
}

func TestMicropensionRepoSLARoundTrip(t *testing.T) {
	repo, tenant := openMicropensionRepo(t)
	ctx := context.Background()
	req := time.Now().UTC().Truncate(time.Millisecond).Add(-25 * time.Hour)

	open := MicropensionWithdrawal{
		ID: "micro-repo-person-cw-1", TenantID: tenant, PersonID: "micro-repo-person",
		Amount: money.NGN(1500), RequestedAt: req, DueAt: req.Add(24 * time.Hour),
	}
	if err := repo.SaveWithdrawal(ctx, open); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.LoadWithdrawals(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].PaidAt != nil || rows[0].Breach {
		t.Fatalf("open withdrawal: %+v", rows)
	}
	if !rows[0].DueAt.Equal(rows[0].RequestedAt.Add(24 * time.Hour)) {
		t.Fatalf("SLA clock not preserved: %+v", rows[0])
	}

	// Settle LATE (25h): the breach latches and paid_at persists.
	late := req.Add(25 * time.Hour)
	open.PaidAt = &late
	open.Breach = true
	if err := repo.SaveWithdrawal(ctx, open); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.LoadWithdrawals(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].PaidAt == nil || !rows[0].PaidAt.Equal(late) || !rows[0].Breach {
		t.Fatalf("settled withdrawal: %+v", rows)
	}

	// The settle guard: re-saving an "unpaid" state must NOT flip the
	// settled row back (payout evidence never rewrites).
	stale := open
	stale.PaidAt = nil
	stale.Breach = false
	if err := repo.SaveWithdrawal(ctx, stale); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.LoadWithdrawals(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].PaidAt == nil || !rows[0].Breach {
		t.Fatalf("settled row flipped back: %+v", rows[0])
	}

	// Tenant isolation.
	other, err := repo.LoadWithdrawals(ctx, tenant+"-x")
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("cross-tenant leak: %+v", other)
	}
}

func TestMicropensionRepoDeviceCapture(t *testing.T) {
	repo, tenant := openMicropensionRepo(t)
	ctx := context.Background()

	// Withdrawal request WITH the optional client device id (Wave 26,
	// 0042) — the withdrawal leg is where A5 strikes.
	req := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	w := MicropensionWithdrawal{
		ID: "micro-repo-person-cw-1", TenantID: tenant, PersonID: "micro-repo-person",
		Amount: money.NGN(500), RequestedAt: req, DueAt: req.Add(24 * time.Hour),
		DeviceID: "dev-client-9",
	}
	if err := repo.SaveWithdrawal(ctx, w); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.LoadWithdrawals(ctx, tenant)
	if err != nil || len(rows) != 1 || rows[0].DeviceID != "dev-client-9" {
		t.Fatalf("captured device = %v, %v", rows, err)
	}

	// The settle re-save carries no device id and only advances
	// paid_at/breach — the request-time capture survives.
	paid := req.Add(time.Hour)
	w.PaidAt = &paid
	w.DeviceID = ""
	if err := repo.SaveWithdrawal(ctx, w); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.LoadWithdrawals(ctx, tenant)
	if err != nil || len(rows) != 1 {
		t.Fatalf("post-settle load = %v, %v", rows, err)
	}
	if rows[0].DeviceID != "dev-client-9" || rows[0].PaidAt == nil {
		t.Fatalf("settle clobbered capture = %+v", rows[0])
	}

	// Backfill-compat: a device-less request reads back ''.
	w2 := w
	w2.ID = "micro-repo-person-cw-2"
	w2.PaidAt = nil
	w2.DeviceID = ""
	if err := repo.SaveWithdrawal(ctx, w2); err != nil {
		t.Fatal(err)
	}
	rows, err = repo.LoadWithdrawals(ctx, tenant)
	if err != nil || len(rows) != 2 || rows[1].DeviceID != "" {
		t.Fatalf("device-less row = %v, %v", rows, err)
	}
}
