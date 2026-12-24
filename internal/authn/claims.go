// Verified-claims identity plumbing (auth-hardening wave): a bearer token
// is verified ONCE at the edge/middleware and the resulting Claims are
// carried in the request context. Downstream authorisation (staff gates,
// maker-checker identities, dual-control approvers) reads ClaimsOf(r) and
// NEVER raw X-Actor*/X-Approver* headers — those headers are only reified
// into claims by the middleware, and only from a verified token (strict
// mode) or as the dev-mode bridge (AUTH_DEV_MODE=true).
package authn

import (
	"context"
	"net/http"
	"strings"
)

// Claims is the verified identity extracted from an authn-issued token
// (or, in AUTH_DEV_MODE, from the legacy identity headers).
type Claims struct {
	Subject  string `json:"sub"`
	TenantID string `json:"tid"`
	Roles    []Role `json:"roles"`
	// Actor is the human/service identity used for maker-checker and audit
	// attribution (staff email / account email).
	Actor string `json:"act,omitempty"`
	// Approver1/Approver2 carry the dual-control approver identities. They
	// are populated only by the dev-mode header bridge; in strict mode
	// approver 1 is the caller (Actor) and approver 2 must present their
	// own verifiable token.
	Approver1 string `json:"-"`
	Approver2 string `json:"-"`
	Exp       int64  `json:"exp"`
}

// Verifier verifies a bearer token and returns its claims. *Service
// implements it; NewVerifier builds a secret-only verifier for services
// (e.g. the api-gateway) that validate tokens without an account store.
type Verifier interface {
	VerifyClaims(token string) (*Claims, error)
}

type verifier struct{ secret []byte }

// NewVerifier returns a secret-only token Verifier.
func NewVerifier(signingSecret string) Verifier { return verifier{secret: []byte(signingSecret)} }

func (v verifier) VerifyClaims(token string) (*Claims, error) {
	return verifyWithSecret(v.secret, token)
}

type claimsCtxKey struct{}

// WithClaims stores verified claims on the request context.
func WithClaims(ctx context.Context, c *Claims) context.Context {
	return context.WithValue(ctx, claimsCtxKey{}, c)
}

// ClaimsOf returns the verified claims placed by the auth middleware, or
// nil when the request is unauthenticated (public route).
func ClaimsOf(r *http.Request) *Claims {
	c, _ := r.Context().Value(claimsCtxKey{}).(*Claims)
	return c
}

// ActorOf is a convenience accessor: the verified actor identity, or "".
func ActorOf(r *http.Request) string {
	if c := ClaimsOf(r); c != nil {
		return c.Actor
	}
	return ""
}

// Legacy staff role aliases accepted alongside the RBAC roles: the
// pre-hardening header convention used STAFF/ADMIN.
var staffRoleNames = map[Role]bool{
	RoleTenantAdmin: true,
	RoleOps:         true,
	RoleCompliance:  true,
	RoleAuditor:     true,
	Role("STAFF"):   true,
	Role("ADMIN"):   true,
}

// HasStaffRole reports whether the claims carry any back-office role
// (tenant admin, ops, compliance, auditor — plus the legacy STAFF/ADMIN
// header aliases the dev bridge still mints).
func (c *Claims) HasStaffRole() bool {
	if c == nil {
		return false
	}
	for _, r := range c.Roles {
		if staffRoleNames[r] {
			return true
		}
	}
	return false
}

// DevClaimsFromHeaders reifies the legacy identity headers into Claims.
// This is the AUTH_DEV_MODE bridge ONLY: in strict mode headers are never
// trusted (the api-gateway strips them and rewrites them from verified
// claims before proxying).
func DevClaimsFromHeaders(r *http.Request) *Claims {
	c := &Claims{
		Actor:     strings.TrimSpace(r.Header.Get("X-Actor")),
		TenantID:  strings.TrimSpace(r.Header.Get("X-Tenant-ID")),
		Approver1: strings.TrimSpace(r.Header.Get("X-Approver-1")),
		Approver2: strings.TrimSpace(r.Header.Get("X-Approver-2")),
	}
	if role := strings.ToUpper(strings.TrimSpace(r.Header.Get("X-Actor-Role"))); role != "" {
		c.Roles = []Role{Role(role)}
	}
	if c.Actor != "" {
		c.Subject = c.Actor
	}
	return c
}
