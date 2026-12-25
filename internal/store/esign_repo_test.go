package store

// Wave 13 (Track A) e-sign persistence: Postgres round-trip for ESignRepo
// (session upsert + terminal-state guard, freeze chain with seq/prev_hash
// assignment under the tenant advisory lock, dual-sign conflict, loads).
// Live-DB coverage is gated on TEST_DATABASE_URL with db/migrations
// applied through 0026_esign.sql; unique tenants keep the tests robust
// against shared-DB cross-track runs.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/esign"
)

func openESignRepo(t *testing.T) (*ESignRepo, string) {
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
	tenant := "esign-repo-" + time.Now().Format("20060102150405.000000000")
	return NewESignRepo(db), tenant
}

func esignTestSession(tenant, id string, at time.Time) esign.Session {
	return esign.Session{
		TenantID: tenant, ID: id, SubjectType: esign.SubjectMember,
		SubjectID: "rsa-1", DocumentID: "doc-" + id,
		AgreementHash: fmt.Sprintf("%064x", len(id)),
		Status:        esign.StatusPending, CreatedAt: at, UpdatedAt: at,
	}
}

func esignTestFreeze(tenant, docID string, at time.Time) esign.Freeze {
	return esign.Freeze{
		TenantID: tenant, DocumentID: docID,
		FrozenHash:   esign.ExecutedHash(fmt.Sprintf("%064x", 1), "rsa-1", at),
		FreezeReason: "AGREEMENT_EXECUTED", ESignSessionID: "esn-000001",
		FrozenBy: "rsa-1", FrozenAt: at,
	}
}

func TestESignRepoNilSafe(t *testing.T) {
	var repo *ESignRepo // nil receiver: in-memory mode no-ops
	ctx := context.Background()
	if err := repo.SaveSession(ctx, esignTestSession("t", "esn-1", time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.LoadSessions(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Freeze(ctx, esignTestFreeze("t", "doc-1", time.Now())); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.LoadFreezes(ctx, "t"); err != nil {
		t.Fatal(err)
	}
}

func TestESignRepoSessionRoundTripAndTerminalGuard(t *testing.T) {
	repo, tenant := openESignRepo(t)
	ctx := context.Background()
	at := time.Date(2026, 6, 2, 9, 30, 0, 0, time.UTC)

	// Insert (OTP issuance state).
	s := esignTestSession(tenant, "esn-000001", at)
	s.OTPRef = "ref-1"
	s.OTPCodeHash = fmt.Sprintf("%064x", 7)
	expires := at.Add(10 * time.Minute)
	s.OTPExpiresAt = &expires
	if err := repo.SaveSession(ctx, s); err != nil {
		t.Fatalf("insert: %v", err)
	}
	// PENDING -> SIGNED transition with the full signing context.
	s.Status = esign.StatusSigned
	s.SignedBy = "rsa-1"
	s.SignedAt = &at
	s.SignerIP = "197.210.10.5"
	s.SignerDeviceID = "dev-abc-123"
	s.SignerUserAgent = "PFAApp/2.1"
	s.UpdatedAt = at.Add(time.Minute)
	if err := repo.SaveSession(ctx, s); err != nil {
		t.Fatalf("sign transition: %v", err)
	}
	rows, err := repo.LoadSessions(ctx, tenant)
	if err != nil || len(rows) != 1 {
		t.Fatalf("LoadSessions = %v, %v", rows, err)
	}
	got := rows[0]
	if got.Status != esign.StatusSigned || got.SignedBy != "rsa-1" ||
		got.SignerIP != "197.210.10.5" || got.SignerDeviceID != "dev-abc-123" ||
		got.SignerUserAgent != "PFAApp/2.1" || got.OTPRef != "ref-1" ||
		got.OTPCodeHash == "" || got.OTPExpiresAt == nil || got.SignedAt == nil {
		t.Fatalf("round-trip session = %+v", got)
	}
	// Terminal-state guard: a stored SIGNED row rejects a rewrite back to
	// PENDING (the engine lifecycle mirrored at the DB level).
	regress := got
	regress.Status = esign.StatusPending
	if err := repo.SaveSession(ctx, regress); err == nil {
		t.Fatal("terminal session accepted a rewrite to PENDING")
	}
	// Idempotent replay of the SAME terminal state is a no-op (boot
	// Restore re-save), not an error.
	if err := repo.SaveSession(ctx, got); err != nil {
		t.Fatalf("idempotent terminal replay: %v", err)
	}
}

func TestESignRepoFreezeChainAndDualSignConflict(t *testing.T) {
	repo, tenant := openESignRepo(t)
	ctx := context.Background()
	at := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)

	// First execution: seq assigned, root prev_hash.
	fr1, err := repo.Freeze(ctx, esignTestFreeze(tenant, "doc-1", at))
	if err != nil {
		t.Fatalf("freeze doc-1: %v", err)
	}
	if fr1.Seq == 0 || fr1.PrevHash != "" {
		t.Fatalf("first freeze = %+v, want seq>0 and root prev_hash", fr1)
	}
	// Second execution (different document): prev_hash = derived tip hash.
	fr2, err := repo.Freeze(ctx, esignTestFreeze(tenant, "doc-2", at.Add(time.Minute)))
	if err != nil {
		t.Fatalf("freeze doc-2: %v", err)
	}
	if fr2.Seq <= fr1.Seq {
		t.Fatalf("seq not monotonic: %d then %d", fr1.Seq, fr2.Seq)
	}
	if want := esign.FreezeHash(fr1.PrevHash, &fr1); fr2.PrevHash != want {
		t.Fatalf("fr2.prev_hash = %s, want derived tip %s", fr2.PrevHash, want)
	}
	// Dual sign of the SAME document conflicts fail-closed.
	if _, err := repo.Freeze(ctx, esignTestFreeze(tenant, "doc-1", at.Add(2*time.Minute))); !errors.Is(err, esign.ErrDocumentFrozen) {
		t.Fatalf("dual sign = %v, want ErrDocumentFrozen", err)
	}
	// The chain round-trips and re-verifies link by link.
	chain, err := repo.LoadFreezes(ctx, tenant)
	if err != nil || len(chain) != 2 {
		t.Fatalf("LoadFreezes = %v, %v", chain, err)
	}
	prev := ""
	for i := range chain {
		if chain[i].PrevHash != prev {
			t.Fatalf("chain broken at seq %d", chain[i].Seq)
		}
		prev = esign.FreezeHash(prev, &chain[i])
	}
	// Timestamp fidelity: frozen_at round-trips at microsecond precision
	// so the derived hash is stable across the DB round trip.
	if !chain[0].FrozenAt.Equal(fr1.FrozenAt) {
		t.Fatalf("frozen_at round trip: %s vs %s", chain[0].FrozenAt, fr1.FrozenAt)
	}
}

func TestESignRepoFreezeChainForkSafety(t *testing.T) {
	repo, tenant := openESignRepo(t)
	ctx := context.Background()
	at := time.Date(2026, 6, 2, 11, 0, 0, 0, time.UTC)

	// Concurrent executions in ONE tenant (different documents) must
	// serialize through the advisory lock: no forked prev_hash links.
	const n = 8
	errs := make(chan error, n)
	out := make(chan esign.Freeze, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			fr, err := repo.Freeze(ctx, esignTestFreeze(tenant, fmt.Sprintf("doc-%d", i), at))
			if err != nil {
				errs <- err
				return
			}
			out <- fr
		}(i)
	}
	for i := 0; i < n; i++ {
		select {
		case err := <-errs:
			t.Fatalf("concurrent freeze: %v", err)
		case <-out:
		}
	}
	chain, err := repo.LoadFreezes(ctx, tenant)
	if err != nil || len(chain) != n {
		t.Fatalf("LoadFreezes = %d rows, %v", len(chain), err)
	}
	prev := ""
	for i := range chain {
		if chain[i].PrevHash != prev {
			t.Fatalf("chain forked at seq %d (prev_hash %s, want %s)",
				chain[i].Seq, chain[i].PrevHash, prev)
		}
		prev = esign.FreezeHash(prev, &chain[i])
	}
}
