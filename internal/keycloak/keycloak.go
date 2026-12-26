// Package keycloak is an OPTIONAL alternative token issuer for staff
// authentication (docs/KEYCLOAK.md). The in-house HMAC authn service
// (internal/authn) remains the primary issuer; Keycloak is an additive
// source of OIDC RS256 bearer tokens verified against the realm JWKS
// endpoint and mapped onto the platform's identity vocabulary
// (authn.Claims) so RequireAuth, dual-control and the Permify subject
// mapping (claims.Actor) work unchanged.
//
// Fail-closed policy: every validation failure denies. When Keycloak is
// enabled (KEYCLOAK_ISSUER set) but its JWKS endpoint is unreachable,
// Keycloak-issued tokens are denied too (with a short negative cache so
// a down Keycloak is not hot-looped); in-house HMAC tokens are
// unaffected — the primary path never touches Keycloak.
package keycloak

import (
	"os"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/authn"
)

// DefaultJWKSRefresh bounds how long a fetched JWKS document is trusted
// before it is re-fetched (unknown kids additionally trigger a
// single-flight refresh for key rotation).
const DefaultJWKSRefresh = 5 * time.Minute

// DefaultNegativeCache bounds how long a JWKS fetch failure suppresses
// further fetch attempts (fail-closed deny without hot-looping a down
// Keycloak).
const DefaultNegativeCache = 10 * time.Second

// Config is the Keycloak OIDC validator configuration.
type Config struct {
	// Issuer is the realm issuer URL, e.g.
	// "http://keycloak:8080/realms/staff". Empty disables the validator.
	Issuer string
	// Audience is the accepted aud (the pfaengine-staff client ID).
	Audience string
	// JWKSRefresh overrides DefaultJWKSRefresh (tests).
	JWKSRefresh time.Duration
	// NegativeCache overrides DefaultNegativeCache (tests).
	NegativeCache time.Duration
}

// Enabled reports whether the validator is configured.
func (c Config) Enabled() bool { return strings.TrimSpace(c.Issuer) != "" }

func (c Config) jwksURL() string {
	return strings.TrimRight(c.Issuer, "/") + "/protocol/openid-connect/certs"
}

func (c Config) refreshTTL() time.Duration {
	if c.JWKSRefresh > 0 {
		return c.JWKSRefresh
	}
	return DefaultJWKSRefresh
}

func (c Config) negativeTTL() time.Duration {
	if c.NegativeCache > 0 {
		return c.NegativeCache
	}
	return DefaultNegativeCache
}

// ConfigFromEnv builds the validator config from the environment:
//
//	KEYCLOAK_ISSUER   — realm issuer URL; UNSET disables the validator
//	                    (in-house HMAC authn stays the only issuer)
//	KEYCLOAK_AUDIENCE — accepted aud claim (pfaengine-staff client);
//	                    empty accepts any audience (dev convenience only)
func ConfigFromEnv() Config {
	return Config{
		Issuer:   strings.TrimSpace(os.Getenv("KEYCLOAK_ISSUER")),
		Audience: strings.TrimSpace(os.Getenv("KEYCLOAK_AUDIENCE")),
	}
}

// realmRoleMap is the EXPLICIT Keycloak realm-role → platform staff-role
// mapping (docs/KEYCLOAK.md §Role mapping). Only roles in this table are
// granted; unknown realm roles are silently dropped (fail closed — a
// misspelled or foreign realm role never widens access).
var realmRoleMap = map[string]authn.Role{
	"TENANT_ADMIN": authn.RoleTenantAdmin,
	"ADMIN":        authn.Role("ADMIN"),
	"OPS":          authn.RoleOps,
	"COMPLIANCE":   authn.RoleCompliance,
	"STAFF":        authn.Role("STAFF"),
	"AUDITOR":      authn.RoleAuditor,
}

// MapRealmRoles maps Keycloak realm roles onto platform staff roles via
// the explicit mapping table; unknown roles are dropped, duplicates
// removed (stable first-seen order).
func MapRealmRoles(realmRoles []string) []authn.Role {
	seen := make(map[authn.Role]bool, len(realmRoles))
	out := make([]authn.Role, 0, len(realmRoles))
	for _, r := range realmRoles {
		role, ok := realmRoleMap[strings.ToUpper(strings.TrimSpace(r))]
		if !ok || seen[role] {
			continue
		}
		seen[role] = true
		out = append(out, role)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
