package authn

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// TestServiceOverMemStore exercises the Service against the in-memory
// AccountStore (the default for tests/dev).
func TestServiceOverMemStore(t *testing.T) {
	s := NewServiceWithStore("0123456789abcdef-signing", NewMemStore())
	a, err := s.CreateAccount("t1", "ada@pfa.ng", "s3cret", RoleOps)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == "" {
		t.Fatal("account ID must be assigned")
	}
	if _, err := s.CreateAccount("t1", "ada@pfa.ng", "s3cret", RoleOps); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("duplicate create = %v, want ErrAccountExists", err)
	}
	// Disable -> login blocked; enable -> login works.
	if err := s.SetDisabled("ada@pfa.ng", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Login("ada@pfa.ng", "s3cret", "", time.Now()); !errors.Is(err, ErrAccountDisabled) {
		t.Fatalf("disabled login = %v", err)
	}
	if err := s.SetDisabled("ada@pfa.ng", false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Login("ada@pfa.ng", "s3cret", "", time.Now()); err != nil {
		t.Fatalf("enabled login = %v", err)
	}
	// MFA enrollment persists and gates subsequent logins.
	secret, err := s.EnrollMFA("ada@pfa.ng")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Login("ada@pfa.ng", "s3cret", "", time.Now()); !errors.Is(err, ErrMFARequired) {
		t.Fatalf("post-enroll login = %v, want ErrMFARequired", err)
	}
	code, _ := TOTP(secret, time.Now())
	tok, err := s.Login("ada@pfa.ng", "s3cret", code, time.Now())
	if err != nil {
		t.Fatalf("totp login = %v", err)
	}
	cl, err := s.VerifyClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	if cl.Actor != "ada@pfa.ng" || cl.TenantID != "t1" || !cl.HasStaffRole() {
		t.Fatalf("claims = %+v", cl)
	}
}

// TestPGStoreRoundTrip runs the full account lifecycle against Postgres.
// Skipped unless DATABASE_URL points at a database with migration
// 0012_auth.sql applied (CI services / local docker-compose).
func TestPGStoreRoundTrip(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL unset — skipping Postgres round-trip")
	}
	ctx := context.Background()
	pg, err := OpenPGStore(ctx, dsn)
	if err != nil {
		t.Skipf("no Postgres reachable: %v", err)
	}
	defer pg.Close()
	if _, err := pg.db.Exec(`CREATE TABLE IF NOT EXISTS auth_account (
		tenant_id TEXT NOT NULL, username TEXT NOT NULL, pass_hash TEXT NOT NULL,
		totp_secret TEXT, role TEXT NOT NULL DEFAULT '', disabled BOOLEAN NOT NULL DEFAULT FALSE,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (tenant_id, username))`); err != nil {
		t.Skipf("auth_account unavailable: %v", err)
	}
	email := "pg-roundtrip@pfa.ng"
	_, _ = pg.db.Exec(`DELETE FROM auth_account WHERE username=$1`, email)
	t.Cleanup(func() { _, _ = pg.db.Exec(`DELETE FROM auth_account WHERE username=$1`, email) })

	s := NewServiceWithStore("0123456789abcdef-signing", pg)
	if _, err := s.CreateAccount("t1", email, "s3cret", RoleCompliance); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateAccount("t1", email, "s3cret", RoleCompliance); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("duplicate create = %v, want ErrAccountExists", err)
	}
	secret, err := s.EnrollMFA(email)
	if err != nil {
		t.Fatal(err)
	}
	// Reload from the DB: MFA enrolment and role must have persisted.
	a, err := pg.Account(email)
	if err != nil {
		t.Fatal(err)
	}
	if !a.MFAEnrolled || a.TOTPSecret != secret || len(a.Roles) != 1 || a.Roles[0] != RoleCompliance {
		t.Fatalf("persisted account = %+v", a)
	}
	code, _ := TOTP(secret, time.Now())
	tok, err := s.Login(email, "s3cret", code, time.Now())
	if err != nil {
		t.Fatalf("pg totp login = %v", err)
	}
	if cl, err := s.VerifyClaims(tok); err != nil || cl.Actor != email {
		t.Fatalf("claims = %+v, %v", cl, err)
	}
	if err := s.SetDisabled(email, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Login(email, "s3cret", code, time.Now()); !errors.Is(err, ErrAccountDisabled) {
		t.Fatalf("disabled login = %v", err)
	}
}
