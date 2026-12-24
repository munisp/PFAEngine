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

// TestPGStoreRSAResolution (Wave 6) verifies the account→member→RSA
// linkage the identity service resolves at login: person rows (email
// matching auth_account.username) joined to rsa_account rows yield the
// rsa_ids embedded in the member's token. Accounts with no linkage get an
// empty list (fail closed). Skipped without DATABASE_URL (same gating as
// TestPGStoreRoundTrip; the person/rsa_account schema is migration 0001).
func TestPGStoreRSAResolution(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL unset — skipping Postgres RSA resolution")
	}
	ctx := context.Background()
	pg, err := OpenPGStore(ctx, dsn)
	if err != nil {
		t.Skipf("no Postgres reachable: %v", err)
	}
	defer pg.Close()
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS person (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL, full_name TEXT NOT NULL,
			dob DATE NOT NULL, phone TEXT, email TEXT,
			category TEXT NOT NULL DEFAULT 'PROSPECTIVE',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
		`CREATE TABLE IF NOT EXISTS rsa_account (
			id TEXT PRIMARY KEY, tenant_id TEXT NOT NULL,
			person_id TEXT NOT NULL REFERENCES person(id),
			pin TEXT UNIQUE, pin_status TEXT NOT NULL DEFAULT 'REQUESTED',
			fund_id TEXT NOT NULL, scheme_id TEXT, status TEXT NOT NULL DEFAULT 'ACTIVE',
			contrib_rate_pct INT NOT NULL DEFAULT 0,
			opened_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
		`CREATE TABLE IF NOT EXISTS auth_account (
			tenant_id TEXT NOT NULL, username TEXT NOT NULL, pass_hash TEXT NOT NULL,
			totp_secret TEXT, role TEXT NOT NULL DEFAULT '', disabled BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			PRIMARY KEY (tenant_id, username))`,
	}
	for _, q := range stmts {
		if _, err := pg.db.Exec(q); err != nil {
			t.Skipf("schema unavailable: %v", err)
		}
	}
	const (
		tenant  = "t1"
		person  = "prs-rsa-resolve"
		rsaA    = "rsa-resolve-a"
		rsaB    = "rsa-resolve-b"
		rsaC    = "rsa-resolve-closed"
		email   = "pg-rsa-resolve@pfa.ng"
		strange = "pg-rsa-stranger@pfa.ng"
	)
	cleanup := func() {
		_, _ = pg.db.Exec(`DELETE FROM rsa_account WHERE id IN ($1,$2,$3)`, rsaA, rsaB, rsaC)
		_, _ = pg.db.Exec(`DELETE FROM person WHERE id=$1`, person)
		_, _ = pg.db.Exec(`DELETE FROM auth_account WHERE username IN ($1,$2)`, email, strange)
	}
	cleanup()
	t.Cleanup(cleanup)
	if _, err := pg.db.Exec(`INSERT INTO person (id, tenant_id, full_name, dob, email) VALUES ($1,$2,$3,$4,$5)`,
		person, tenant, "Resolve Me", "1980-01-01", email); err != nil {
		t.Fatal(err)
	}
	for _, rsa := range []string{rsaA, rsaB} {
		if _, err := pg.db.Exec(`INSERT INTO rsa_account (id, tenant_id, person_id, fund_id) VALUES ($1,$2,$3,$4)`,
			rsa, tenant, person, "FUND1"); err != nil {
			t.Fatal(err)
		}
	}
	// A CLOSED RSA must NOT be returned (no self-service rights).
	if _, err := pg.db.Exec(`INSERT INTO rsa_account (id, tenant_id, person_id, fund_id, status) VALUES ($1,$2,$3,$4,'CLOSED')`,
		rsaC, tenant, person, "FUND1"); err != nil {
		t.Fatal(err)
	}

	s := NewServiceWithStore("0123456789abcdef-signing", pg)
	s.SetRSAResolver(pg) // PGStore implements RSAResolver (email linkage)
	if _, err := s.CreateAccount(tenant, email, "s3cret", RoleMember); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateAccount(tenant, strange, "s3cret", RoleMember); err != nil {
		t.Fatal(err)
	}

	tok, err := s.Login(email, "s3cret", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cl, err := s.VerifyClaims(tok)
	if err != nil {
		t.Fatal(err)
	}
	if len(cl.RSAIDs) != 2 || cl.RSAIDs[0] != rsaA || cl.RSAIDs[1] != rsaB {
		t.Fatalf("rsa_ids = %v, want [%s %s] (CLOSED excluded, ordered)", cl.RSAIDs, rsaA, rsaB)
	}
	if !cl.OwnsRSA(rsaA) || cl.OwnsRSA(rsaC) {
		t.Fatalf("OwnsRSA mismatch: %+v", cl)
	}

	// No linkage → empty rsa_ids → fail closed.
	tok2, err := s.Login(strange, "s3cret", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cl2, err := s.VerifyClaims(tok2)
	if err != nil {
		t.Fatal(err)
	}
	if len(cl2.RSAIDs) != 0 || cl2.OwnsRSA(rsaA) {
		t.Fatalf("unlinked account must carry no rsa_ids: %+v", cl2)
	}
}
