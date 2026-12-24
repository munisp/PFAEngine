package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
)

// Integration tests — run only when TEST_DATABASE_URL is set
// (docker compose up postgres; db/migrations applied except 0010_postgis).

func openAuditTestDB(t *testing.T) *DB {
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
	return db
}

func auditTenant() string {
	return fmt.Sprintf("audit-it-%d", time.Now().UnixNano())
}

func TestAuditRepoRoundTrip(t *testing.T) {
	db := openAuditTestDB(t)
	repo := NewAuditRepo(db)
	ctx := context.Background()
	tenant, other := auditTenant(), auditTenant()

	// Nested payload exercises the JSONB round trip: the hash must
	// re-verify from rows loaded back out of the database.
	e1, err := repo.Append(ctx, audit.Event{
		TenantID: tenant, Actor: "member-svc", Action: "member.onboarded",
		EntityType: "person", EntityID: "PEN001",
		After: json.RawMessage(`{"name":"Amara","contribs":[100,200],"meta":{"kyc":"ok"}}`),
		At:    time.Now().UTC().Truncate(time.Microsecond),
	})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := repo.Append(ctx, audit.Event{
		TenantID: tenant, Actor: "benefit", Action: "claim.submitted",
		EntityType: "claim", EntityID: "c1",
		Before: json.RawMessage(`{"status":"draft"}`),
		After:  json.RawMessage(`{"status":"submitted"}`),
		At:     time.Now().UTC().Truncate(time.Microsecond),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Chain links are per tenant and assigned by the repo.
	if e1.Seq == 0 || e2.Seq <= e1.Seq {
		t.Fatalf("bad durable seqs: %d, %d", e1.Seq, e2.Seq)
	}
	if e1.PrevHash != "" || e2.PrevHash != e1.Hash {
		t.Fatalf("bad chain links: %+v / %+v", e1, e2)
	}

	// A different tenant gets its own root.
	oe, err := repo.Append(ctx, audit.Event{
		TenantID: other, Actor: "kyc", Action: "kyc.nin.verified",
		EntityType: "kyc", EntityID: "PEN001",
		At: time.Now().UTC().Truncate(time.Microsecond),
	})
	if err != nil {
		t.Fatal(err)
	}
	if oe.PrevHash != "" {
		t.Fatalf("other tenant chain must be rooted independently: %+v", oe)
	}

	// Rows loaded back re-verify byte-for-byte (JSONB + timestamptz round trip).
	chain, err := repo.LoadChain(ctx, tenant)
	if err != nil || len(chain) != 2 {
		t.Fatalf("LoadChain: %v (%d events)", err, len(chain))
	}
	prev := ""
	for i := range chain {
		e := &chain[i]
		if e.PrevHash != prev || e.Hash != audit.ComputeHash(prev, e) {
			t.Fatalf("durable row %d does not re-verify: %+v", i, e)
		}
		prev = e.Hash
	}
	if got := string(chain[0].After); !strings.Contains(got, `"Amara"`) {
		t.Fatalf("payload lost in round trip: %s", got)
	}

	// LoadEventsAfter is the incremental projection refresh.
	after, err := repo.LoadEventsAfter(ctx, tenant, e1.Seq)
	if err != nil || len(after) != 1 || after[0].Seq != e2.Seq {
		t.Fatalf("LoadEventsAfter: %v %+v", err, after)
	}

	// Tenants lists both chains.
	tenants, err := repo.Tenants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, tn := range tenants {
		seen[tn] = true
	}
	if !seen[tenant] || !seen[other] {
		t.Fatalf("Tenants missing chains: %v", tenants)
	}
}

func TestAuditRepoConcurrentNoFork(t *testing.T) {
	db := openAuditTestDB(t)
	ctx := context.Background()
	tenant := auditTenant()

	// Two independent pools simulate two services (e.g. member-svc +
	// benefit) appending to the SAME tenant chain concurrently.
	db2, err := Open(ctx, os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	repos := []*AuditRepo{NewAuditRepo(db), NewAuditRepo(db2)}

	const n = 40
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = repos[i%2].Append(ctx, audit.Event{
				TenantID: tenant, Actor: fmt.Sprintf("svc-%d", i%2),
				Action: "tick", EntityType: "x", EntityID: fmt.Sprint(i),
				After: json.RawMessage(fmt.Sprintf(`{"i":%d}`, i)),
				At:    time.Now().UTC().Truncate(time.Microsecond),
			})
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	// The durable chain must be fork-free: n events, links intact.
	chain, err := repos[0].LoadChain(ctx, tenant)
	if err != nil || len(chain) != n {
		t.Fatalf("LoadChain: %v (%d events, want %d)", err, len(chain), n)
	}
	prev := ""
	for i := range chain {
		e := &chain[i]
		if e.PrevHash != prev || e.Hash != audit.ComputeHash(prev, e) {
			t.Fatalf("chain fork at index %d: %+v", i, e)
		}
		prev = e.Hash
	}
}

func TestAuditRepoWORMBlocksUpdateDelete(t *testing.T) {
	db := openAuditTestDB(t)
	repo := NewAuditRepo(db)
	ctx := context.Background()
	tenant := auditTenant()

	e, err := repo.Append(ctx, audit.Event{
		TenantID: tenant, Actor: "svc", Action: "a", EntityType: "x", EntityID: "1",
		At: time.Now().UTC().Truncate(time.Microsecond),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx,
		`UPDATE audit_event SET actor='mallory' WHERE seq=$1`, e.Seq); err == nil ||
		!strings.Contains(err.Error(), "append-only") {
		t.Fatalf("UPDATE must be rejected by the WORM trigger, got %v", err)
	}
	if _, err := db.sql.ExecContext(ctx,
		`DELETE FROM audit_event WHERE seq=$1`, e.Seq); err == nil ||
		!strings.Contains(err.Error(), "append-only") {
		t.Fatalf("DELETE must be rejected by the WORM trigger, got %v", err)
	}
}

// TestAuditRepoTamperDetection proves VerifyDB catches a superuser
// mutation via session_replication_role='replica' — the sanctioned
// maintenance path (migration 0017 docs / docs/RUNBOOK-DB.md) that
// suppresses the WORM row triggers.
func TestAuditRepoTamperDetection(t *testing.T) {
	db := openAuditTestDB(t)
	repo := NewAuditRepo(db)
	ctx := context.Background()
	tenant := auditTenant()

	var events []audit.Event
	for i := 0; i < 3; i++ {
		e, err := repo.Append(ctx, audit.Event{
			TenantID: tenant, Actor: "svc", Action: "a", EntityType: "x",
			EntityID: fmt.Sprint(i),
			After:    json.RawMessage(fmt.Sprintf(`{"i":%d}`, i)),
			At:       time.Now().UTC().Truncate(time.Microsecond),
		})
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, e)
	}

	aud := audit.NewStore()
	aud.AttachRepo(repo)
	if tenant, seq, err := aud.VerifyDB(ctx); err != nil {
		t.Fatalf("pre-tamper VerifyDB: %v (tenant=%s seq=%d)", err, tenant, seq)
	}

	// session_replication_role is session-scoped: pin one connection.
	conn, err := db.sql.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SET session_replication_role = 'replica'`); err != nil {
		t.Fatal(err)
	}
	target := events[1] // tamper with the MIDDLE row
	if _, err := conn.ExecContext(ctx,
		`UPDATE audit_event SET after='{"tampered":true}' WHERE seq=$1`, target.Seq); err != nil {
		t.Fatalf("replica-role maintenance path must allow the UPDATE: %v", err)
	}

	// VerifyDB must flag the tampered row with its tenant + seq.
	badTenant, badSeq, err := aud.VerifyDB(ctx)
	if err == nil {
		t.Fatal("tampered durable row was NOT detected")
	}
	if badTenant != tenant || badSeq != target.Seq {
		t.Fatalf("tamper coordinates: got tenant=%s seq=%d, want %s/%d",
			badTenant, badSeq, tenant, target.Seq)
	}
	t.Logf("tamper detected: %v (tenant=%s seq=%d)", err, badTenant, badSeq)

	// Restore the row (still on the maintenance path) and reset the role so
	// repeat runs of the suite start clean, then prove the chain verifies.
	if _, err := conn.ExecContext(ctx,
		`UPDATE audit_event SET after=$1 WHERE seq=$2`, target.After, target.Seq); err != nil {
		t.Fatalf("restore tampered row: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `SET session_replication_role = 'origin'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := aud.VerifyDB(ctx); err != nil {
		t.Fatalf("post-restore VerifyDB must pass: %v", err)
	}
}

var _ = sql.ErrNoRows // keep the database/sql import if helpers evolve
