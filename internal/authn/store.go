// Account persistence (auth-hardening wave): accounts used to live only in
// an in-memory map wiped on every restart. Service now works against an
// AccountStore: MemStore keeps the old behaviour for tests and dev, while
// PGStore persists accounts to Postgres (table auth_account, migration
// db/migrations/0012_auth.sql) whenever DATABASE_URL is configured.
package authn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
)

// ErrAccountExists is returned when creating a duplicate account.
var ErrAccountExists = errors.New("authn: account exists")

// AccountStore is the account persistence contract behind Service.
type AccountStore interface {
	// CreateAccount persists a new account; ErrAccountExists on conflict.
	CreateAccount(a *Account) error
	// Account loads by email (username); ErrBadCredentials when absent.
	Account(email string) (*Account, error)
	// UpdateAccount persists mutable fields (MFA enrollment, disabled).
	UpdateAccount(a *Account) error
}

// ---- in-memory store (tests, dev without DATABASE_URL) ----

// MemStore is the original in-memory account map.
type MemStore struct {
	mu       sync.Mutex
	accounts map[string]*Account // email -> account
}

// NewMemStore returns an empty in-memory store.
func NewMemStore() *MemStore { return &MemStore{accounts: map[string]*Account{}} }

func (m *MemStore) CreateAccount(a *Account) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.accounts[a.Email]; ok {
		return ErrAccountExists
	}
	cp := *a
	m.accounts[a.Email] = &cp
	return nil
}

func (m *MemStore) Account(email string) (*Account, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.accounts[email]
	if !ok {
		return nil, ErrBadCredentials
	}
	cp := *a
	return &cp, nil
}

func (m *MemStore) UpdateAccount(a *Account) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.accounts[a.Email]; !ok {
		return ErrBadCredentials
	}
	cp := *a
	m.accounts[a.Email] = &cp
	return nil
}

// ---- Postgres store (DATABASE_URL) ----

// PGStore persists accounts in the auth_account table.
type PGStore struct {
	db *sql.DB
}

// OpenPGStore connects to Postgres and verifies the auth_account table is
// reachable. The schema lives in db/migrations/0012_auth.sql.
func OpenPGStore(ctx context.Context, dsn string) (*PGStore, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("authn: ping: %w", err)
	}
	return &PGStore{db: db}, nil
}

// Close releases the pool.
func (s *PGStore) Close() error { return s.db.Close() }

// RSAIDsForAccount implements RSAResolver over the canonical data model:
// the login email (auth_account.username, migration 0012) matches
// person.email (migration 0001), and rsa_account links the person to
// their RSAs. Only ACTIVE RSAs are returned (SUSPENDED/CLOSED carry no
// self-service rights). Rows are tenant-scoped and deduplicated. This is
// the only schema linkage that exists today — an explicit
// auth_account.person_id column is the planned hardening (see the Wave-6
// report / docs/SECURITY.md); until the member registry persists persons,
// unresolved accounts simply yield an empty list (fail closed).
func (s *PGStore) RSAIDsForAccount(tenantID, email string) ([]string, error) {
	rows, err := s.db.Query(`SELECT DISTINCT r.id
		FROM rsa_account r JOIN person p ON p.id = r.person_id
		WHERE r.tenant_id = $1 AND p.tenant_id = $1
		  AND lower(p.email) = lower($2) AND r.status = 'ACTIVE'
		ORDER BY r.id`, tenantID, email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func joinRoles(roles []Role) string {
	ss := make([]string, len(roles))
	for i, r := range roles {
		ss[i] = string(r)
	}
	return strings.Join(ss, ",")
}

func splitRoles(s string) []Role {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]Role, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, Role(p))
		}
	}
	return out
}

func (s *PGStore) CreateAccount(a *Account) error {
	_, err := s.db.Exec(`INSERT INTO auth_account
		(tenant_id, username, pass_hash, totp_secret, role, disabled, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		a.TenantID, a.Email, a.PassHash, a.TOTPSecret, joinRoles(a.Roles),
		a.Disabled, a.CreatedAt, time.Now().UTC())
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		return ErrAccountExists
	}
	return err
}

func (s *PGStore) Account(email string) (*Account, error) {
	var (
		a      Account
		secret sql.NullString
		roles  string
	)
	err := s.db.QueryRow(`SELECT tenant_id, username, pass_hash, totp_secret, role, disabled, created_at
		FROM auth_account WHERE username=$1 ORDER BY tenant_id LIMIT 1`, email).
		Scan(&a.TenantID, &a.Email, &a.PassHash, &secret, &roles, &a.Disabled, &a.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBadCredentials
	}
	if err != nil {
		return nil, err
	}
	a.ID = "acct-pg-" + a.Email
	a.TOTPSecret = secret.String
	a.MFAEnrolled = secret.Valid && secret.String != ""
	a.Roles = splitRoles(roles)
	return &a, nil
}

func (s *PGStore) UpdateAccount(a *Account) error {
	var secret any
	if a.TOTPSecret != "" {
		secret = a.TOTPSecret
	}
	res, err := s.db.Exec(`UPDATE auth_account
		SET pass_hash=$3, totp_secret=$4, role=$5, disabled=$6, updated_at=now()
		WHERE tenant_id=$1 AND username=$2`,
		a.TenantID, a.Email, a.PassHash, secret, joinRoles(a.Roles), a.Disabled)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrBadCredentials
	}
	return nil
}
