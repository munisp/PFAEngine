// Package svctoken mints short-lived HMAC service-to-service bearer tokens
// that pass the verified-claims chain (internal/httpsrv.RequireAuth +
// authn.NewVerifier) used by the domain services.
//
// The token format is identical to the tokens authn.Service issues at login
// (base64url(JSON claims) + "." + base64url(HMAC-SHA256(JSON, secret))), so
// any service holding the same SIGNING_SECRET verifies them without new
// code. The claims carry RoleOps (a staff role, so HasStaffRole passes on
// staff-gated mutating routes such as benefit-svc's payment instruction)
// plus RoleService so audit trails can tell machine actors from humans.
//
// Fail-closed: the signing secret resolution mirrors
// httpsrv.SecretFromEnv — strict mode (the default, including
// ENV=production) requires SIGNING_SECRET to be set; the dev default is
// only available under AUTH_DEV_MODE=true — the same escape hatch the
// services themselves use. (The logic is duplicated here rather than
// imported so this low-level package does not pull the httpsrv/store
// dependency tree into every service-client binary.)
package svctoken

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/authn"
)

// RoleService marks the caller as a machine (Temporal worker / scheduler).
// It is not itself a staff role; RoleOps is carried alongside so staff
// gates (authn.Claims.HasStaffRole) accept the token.
const RoleService = authn.Role("SERVICE")

// devSigningSecret mirrors the dev default used by benefit-svc /
// member-svc / cmd/identity so a dev stack (AUTH_DEV_MODE=true) works
// end-to-end without extra configuration.
const devSigningSecret = "dev-signing-secret-0123456789"

// Issuer mints service tokens. Construct via IssuerFromEnv.
type Issuer struct {
	secret  []byte
	subject string
	ttl     time.Duration

	now func() time.Time // test hook
}

// IssuerFromEnv builds an Issuer from the environment:
//
//	SIGNING_SECRET            shared HMAC secret (required unless AUTH_DEV_MODE=true)
//	WORKER_SERVICE_ACCOUNT    token subject/actor (default "svc-temporal-worker")
//
// An error is returned (fail-closed) when strict mode has no secret.
func IssuerFromEnv() (*Issuer, error) {
	secret, err := secretFromEnv("SIGNING_SECRET", devSigningSecret)
	if err != nil {
		return nil, err
	}
	subject := os.Getenv("WORKER_SERVICE_ACCOUNT")
	if subject == "" {
		subject = "svc-temporal-worker"
	}
	return &Issuer{secret: []byte(secret), subject: subject, ttl: 5 * time.Minute}, nil
}

// secretFromEnv mirrors httpsrv.SecretFromEnv: a missing secret fails
// closed unless AUTH_DEV_MODE=true, in which case the shared dev default
// is returned so local flows keep working.
func secretFromEnv(name, devDefault string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v, nil
	}
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("AUTH_DEV_MODE")), "true") {
		return "", fmt.Errorf("%s must be set (fail-closed; or set AUTH_DEV_MODE=true for local dev)", name)
	}
	return devDefault, nil
}

// Subject returns the machine identity embedded in minted tokens.
func (i *Issuer) Subject() string { return i.subject }

// Token mints a short-lived bearer token for one tenant. Tokens are cheap
// to mint (one HMAC) so callers request a fresh token per outbound call
// instead of caching them near expiry.
func (i *Issuer) Token(tenantID string) string {
	now := time.Now()
	if i.now != nil {
		now = i.now()
	}
	c := authn.Claims{
		Subject:  i.subject,
		TenantID: tenantID,
		Actor:    i.subject,
		Roles:    []authn.Role{authn.RoleOps, RoleService},
		Exp:      now.Add(i.ttl).Unix(),
	}
	body, _ := json.Marshal(c)
	sig := hmac.New(sha256.New, i.secret)
	sig.Write(body)
	return base64.RawURLEncoding.EncodeToString(body) + "." +
		base64.RawURLEncoding.EncodeToString(sig.Sum(nil))
}
