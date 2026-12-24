// Package authn implements the identity-service core: accounts, RBAC,
// TOTP MFA (RFC 6238, pure Go), and HMAC-signed session tokens.
package authn

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	ErrBadCredentials  = errors.New("authn: invalid credentials")
	ErrMFARequired     = errors.New("authn: MFA code required")
	ErrBadMFA          = errors.New("authn: invalid TOTP code")
	ErrForbidden       = errors.New("authn: insufficient role")
	ErrBadToken        = errors.New("authn: invalid token")
	ErrAccountDisabled = errors.New("authn: account disabled pending onboarding approval")
)

type Role string

const (
	RoleTenantAdmin Role = "TENANT_ADMIN"
	RoleOps         Role = "OPS"
	RoleCompliance  Role = "COMPLIANCE"
	RoleMember      Role = "MEMBER"
	RoleEmployer    Role = "EMPLOYER"
	RoleAuditor     Role = "AUDITOR"
)

type Account struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenant_id"`
	Email       string `json:"email"`
	PassHash    string `json:"-"`
	Roles       []Role `json:"roles"`
	TOTPSecret  string `json:"-"`
	MFAEnrolled bool   `json:"mfa_enrolled"`
	// Disabled gates login until the staff onboarding case (FR-520) is
	// approved; existing flows create enabled accounts (zero value).
	Disabled  bool      `json:"disabled"`
	CreatedAt time.Time `json:"created_at"`
}

// RSAResolver resolves the member RSA IDs a login account is entitled to
// self-service against (account→member→RSA linkage, Wave 6). Resolution
// runs at token issuance so downstream services stay stateless; a nil or
// failing resolver yields no RSAIDs (fail closed — never widen access).
type RSAResolver interface {
	RSAIDsForAccount(tenantID, email string) ([]string, error)
}

// RSAResolverFunc adapts a plain function to RSAResolver (tests, in-memory
// dev wiring).
type RSAResolverFunc func(tenantID, email string) ([]string, error)

// RSAIDsForAccount implements RSAResolver.
func (f RSAResolverFunc) RSAIDsForAccount(tenantID, email string) ([]string, error) {
	return f(tenantID, email)
}

// Service issues and verifies session tokens and manages accounts via an
// AccountStore (in-memory by default; Postgres when DATABASE_URL is set).
type Service struct {
	mu          sync.Mutex // guards seq
	store       AccountStore
	secret      []byte
	rsaResolver RSAResolver // nil = no member self-service scope (fail closed)
	seq         int
}

// SetRSAResolver attaches the account→RSA linkage resolver consulted at
// login; nil disables resolution (tokens carry no rsa_ids).
func (s *Service) SetRSAResolver(r RSAResolver) { s.rsaResolver = r }

// NewService returns a Service backed by the in-memory store (tests, dev).
func NewService(signingSecret string) *Service {
	return NewServiceWithStore(signingSecret, NewMemStore())
}

// NewServiceWithStore returns a Service backed by a durable store.
func NewServiceWithStore(signingSecret string, store AccountStore) *Service {
	return &Service{store: store, secret: []byte(signingSecret)}
}

func hashPassword(pw, salt string) string {
	h := sha256.Sum256([]byte(salt + ":" + pw))
	return base64.StdEncoding.EncodeToString(h[:])
}

func (s *Service) CreateAccount(tenantID, email, password string, roles ...Role) (*Account, error) {
	a := &Account{
		ID: newAccountID(), TenantID: tenantID, Email: email,
		PassHash: hashPassword(password, s.IDSalt()), Roles: roles, CreatedAt: time.Now().UTC(),
	}
	if err := s.store.CreateAccount(a); err != nil {
		return nil, err
	}
	return a, nil
}

// newAccountID mints a unique account ID (random — survives restarts and
// store switches, unlike a process-local counter).
func newAccountID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("acct-%d", time.Now().UnixNano())
	}
	return "acct-" + hex.EncodeToString(b[:])
}

// EnsureBootstrapAdmin creates the bootstrap back-office admin on first run
// (BOOTSTRAP_ADMIN_USERNAME/PASSWORD); it is a no-op when the account
// already exists. Returns true when the account was created.
func (s *Service) EnsureBootstrapAdmin(tenantID, email, password string, roles ...Role) (bool, error) {
	_, err := s.CreateAccount(tenantID, email, password, roles...)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, ErrAccountExists):
		return false, nil
	default:
		return false, err
	}
}

func (s *Service) IDSalt() string { return string(s.secret)[:min(16, len(s.secret))] }

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// dedupeStrings returns the input with duplicates and blanks removed,
// preserving first-seen order (deterministic token bodies).
func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// EnrollMFA generates a TOTP secret (base32, RFC 6238).
func (s *Service) EnrollMFA(email string) (string, error) {
	a, err := s.store.Account(email)
	if err != nil {
		return "", ErrBadCredentials
	}
	raw := make([]byte, 20)
	_, _ = rand.Read(raw)
	a.TOTPSecret = base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)
	a.MFAEnrolled = true
	if err := s.store.UpdateAccount(a); err != nil {
		return "", err
	}
	return a.TOTPSecret, nil
}

// SetDisabled toggles the login gate (FR-520 staff onboarding: the account
// is created disabled and activated when the onboarding case is approved).
func (s *Service) SetDisabled(email string, disabled bool) error {
	a, err := s.store.Account(email)
	if err != nil {
		return ErrBadCredentials
	}
	a.Disabled = disabled
	return s.store.UpdateAccount(a)
}

// TOTP computes the 6-digit code for a secret at a time (RFC 6238, SHA-1, 30s).
func TOTP(secretB32 string, at time.Time) (string, error) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secretB32))
	if err != nil {
		return "", err
	}
	counter := uint64(at.Unix() / 30)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)
	h := hmac.New(sha1.New, key)
	h.Write(buf[:])
	sum := h.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[off])&0x7f)<<24 | uint32(sum[off+1])<<16 | uint32(sum[off+2])<<8 | uint32(sum[off+3])
	return fmt.Sprintf("%06d", code%1000000), nil
}

// Login verifies credentials + TOTP, and issues a signed session token.
func (s *Service) Login(email, password, totpCode string, now time.Time) (string, error) {
	a, err := s.store.Account(email)
	if err != nil || a.PassHash != hashPassword(password, s.IDSalt()) {
		return "", ErrBadCredentials
	}
	if a.Disabled {
		return "", ErrAccountDisabled
	}
	if a.MFAEnrolled {
		if totpCode == "" {
			return "", ErrMFARequired
		}
		want, err := TOTP(a.TOTPSecret, now)
		if err != nil || totpCode != want {
			return "", ErrBadMFA
		}
	}
	return s.issueToken(a)
}

func (s *Service) issueToken(a *Account) (string, error) {
	c := Claims{
		Subject: a.ID, TenantID: a.TenantID, Roles: a.Roles, Actor: a.Email,
		Exp: time.Now().Add(8 * time.Hour).Unix(),
	}
	// Member self-service scope (Wave 6): resolve the account's RSA IDs at
	// issuance. Resolution errors fail CLOSED (empty RSAIDs) — a member
	// with a broken/unknown linkage simply cannot self-serve until the
	// linkage is repaired; access is never widened on failure.
	if s.rsaResolver != nil {
		if ids, err := s.rsaResolver.RSAIDsForAccount(a.TenantID, a.Email); err == nil {
			c.RSAIDs = dedupeStrings(ids)
		}
	}
	body, _ := json.Marshal(c)
	sig := hmac.New(sha256.New, s.secret)
	sig.Write(body)
	return base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(sig.Sum(nil)), nil
}

// verifyWithSecret validates signature + expiry and returns full claims.
func verifyWithSecret(secret []byte, token string) (*Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return nil, ErrBadToken
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, ErrBadToken
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrBadToken
	}
	want := hmac.New(sha256.New, secret)
	want.Write(body)
	if !hmac.Equal(sig, want.Sum(nil)) {
		return nil, ErrBadToken
	}
	var c Claims
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, ErrBadToken
	}
	if time.Now().Unix() > c.Exp {
		return nil, ErrBadToken
	}
	return &c, nil
}

// VerifyClaims validates signature + expiry and returns the token claims.
func (s *Service) VerifyClaims(token string) (*Claims, error) {
	return verifyWithSecret(s.secret, token)
}

// VerifyToken validates signature + expiry.
func (s *Service) VerifyToken(token string) (tenantID string, roles []Role, err error) {
	c, err := s.VerifyClaims(token)
	if err != nil {
		return "", nil, err
	}
	return c.TenantID, c.Roles, nil
}

// RequireRole enforces RBAC.
func RequireRole(have []Role, need Role) error {
	for _, r := range have {
		if r == need || r == RoleTenantAdmin {
			return nil
		}
	}
	return ErrForbidden
}
