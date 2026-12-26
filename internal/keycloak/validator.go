// OIDC bearer-token validator: RS256 signature verification against the
// realm JWKS plus exp/nbf/iss/aud claim checks, mapped onto the
// platform's identity vocabulary (authn.Claims).
package keycloak

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/authn"
)

// Validation failures — every one of them denies (fail closed).
var (
	ErrNotJWT       = errors.New("keycloak: not a 3-segment JWT")
	ErrBadSignature = errors.New("keycloak: signature verification failed")
	ErrBadAlg       = errors.New("keycloak: unsupported signing algorithm (RS256 required)")
	ErrExpired      = errors.New("keycloak: token expired")
	ErrNotYetValid  = errors.New("keycloak: token not yet valid (nbf)")
	ErrBadIssuer    = errors.New("keycloak: issuer mismatch")
	ErrBadAudience  = errors.New("keycloak: audience mismatch")
	ErrNoIdentity   = errors.New("keycloak: no usable identity claim (sub/preferred_username)")
	ErrNoStaffRole  = errors.New("keycloak: token grants no platform staff role")
	ErrMalformed    = errors.New("keycloak: malformed token")
)

// IsJWT reports whether token has the 3-segment JWT shape. Used by the
// fallback verifier to route HMAC-rejected tokens: in-house authn tokens
// are 2-segment and never reach the Keycloak validator.
func IsJWT(token string) bool { return len(strings.Split(token, ".")) == 3 }

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

// oidcClaims are the OIDC claims consumed by the validator. aud may be
// a string or an array (both are legal OIDC).
type oidcClaims struct {
	Sub               string `json:"sub"`
	PreferredUsername string `json:"preferred_username"`
	Iss               string `json:"iss"`
	Exp               int64  `json:"exp"`
	Nbf               int64  `json:"nbf"`
	Iat               int64  `json:"iat"`
	TenantID          string `json:"tenant_id"`
	RealmAccess       struct {
		Roles []string `json:"roles"`
	} `json:"realm_access"`
	Aud any `json:"aud"`
}

func (c oidcClaims) hasAudience(want string) bool {
	if want == "" {
		return true
	}
	switch aud := c.Aud.(type) {
	case string:
		return aud == want
	case []any:
		for _, a := range aud {
			if s, ok := a.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

// Validator verifies Keycloak-issued RS256 bearer tokens against the
// realm JWKS. It implements authn.Verifier.
type Validator struct {
	cfg  Config
	jwks *jwksClient
	now  func() time.Time
}

// NewValidator returns a Validator for cfg. The caller MUST check
// cfg.Enabled() first (NewVerifierFromEnv handles this).
func NewValidator(cfg Config) *Validator {
	v := &Validator{cfg: cfg, jwks: newJWKSClient(cfg), now: time.Now}
	return v
}

// VerifyClaims validates a Keycloak bearer token and maps it onto the
// platform Claims contract:
//
//	Actor   = preferred_username (staff email), falling back to sub —
//	          this is the identity Permify/audit/maker-checker see.
//	Subject = sub (Keycloak user UUID).
//	Roles   = realm_roles via the explicit mapping table; a token with
//	          no mappable staff role is DENIED (fail closed).
//	TenantID= optional tenant_id claim (empty when the realm does not
//	          issue it; tenant resolution stays with TenantMiddleware).
//	RSAIDs  = always empty: Keycloak staff tokens carry no member
//	          self-service scope (fail closed downstream).
func (v *Validator) VerifyClaims(token string) (*authn.Claims, error) {
	return v.VerifyClaimsContext(context.Background(), token)
}

// VerifyClaimsContext is VerifyClaims with caller context (JWKS fetch).
func (v *Validator) VerifyClaimsContext(ctx context.Context, token string) (*authn.Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, ErrNotJWT
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, ErrMalformed
	}
	var hdr jwtHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return nil, ErrMalformed
	}
	if hdr.Alg != "RS256" {
		return nil, ErrBadAlg
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrMalformed
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) == 0 {
		return nil, ErrMalformed
	}
	key, err := v.jwks.keyFor(ctx, hdr.Kid)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig); err != nil {
		return nil, ErrBadSignature
	}
	var c oidcClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, ErrMalformed
	}
	now := v.now().Unix()
	if c.Exp == 0 || now > c.Exp {
		return nil, ErrExpired
	}
	if c.Nbf != 0 && now < c.Nbf {
		return nil, ErrNotYetValid
	}
	if c.Iss != strings.TrimRight(v.cfg.Issuer, "/") {
		return nil, ErrBadIssuer
	}
	if !c.hasAudience(v.cfg.Audience) {
		return nil, ErrBadAudience
	}
	actor := strings.TrimSpace(c.PreferredUsername)
	if actor == "" {
		actor = strings.TrimSpace(c.Sub)
	}
	if actor == "" {
		return nil, ErrNoIdentity
	}
	roles := MapRealmRoles(c.RealmAccess.Roles)
	if len(roles) == 0 {
		return nil, fmt.Errorf("%w (realm roles %v)", ErrNoStaffRole, c.RealmAccess.Roles)
	}
	return &authn.Claims{
		Subject:  c.Sub,
		TenantID: c.TenantID,
		Roles:    roles,
		Actor:    actor,
		Exp:      c.Exp,
	}, nil
}

// fallbackVerifier tries the in-house HMAC verifier first (primary
// issuer); only when that fails AND the token is JWT-shaped does it
// consult the Keycloak validator. In-house tokens are never sent to
// Keycloak.
type fallbackVerifier struct {
	primary authn.Verifier
	kc      *Validator
}

func (f fallbackVerifier) VerifyClaims(token string) (*authn.Claims, error) {
	claims, err := f.primary.VerifyClaims(token)
	if err == nil {
		return claims, nil
	}
	if IsJWT(token) {
		if kcClaims, kcErr := f.kc.VerifyClaims(token); kcErr == nil {
			return kcClaims, nil
		}
	}
	// Deny with the PRIMARY error: an invalid in-house token and a
	// non-JWT token report the same failure as without Keycloak wired.
	return nil, err
}

// NewVerifier composes the in-house HMAC verifier (primary) with the
// Keycloak alternative issuer. A disabled config returns the primary
// verifier UNCHANGED (pass-through — zero behaviour change when
// KEYCLOAK_ISSUER is unset).
func NewVerifier(primary authn.Verifier, cfg Config) authn.Verifier {
	if !cfg.Enabled() {
		return primary
	}
	return fallbackVerifier{primary: primary, kc: NewValidator(cfg)}
}

// NewVerifierFromEnv is NewVerifier with ConfigFromEnv (KEYCLOAK_ISSUER
// / KEYCLOAK_AUDIENCE).
func NewVerifierFromEnv(primary authn.Verifier) authn.Verifier {
	return NewVerifier(primary, ConfigFromEnv())
}
