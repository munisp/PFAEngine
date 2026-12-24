// Verified-claims authentication middleware (auth-hardening wave).
//
// RequireAuth is the fail-closed successor of OptionalAuth: every
// non-public route requires a valid authn-issued bearer token; the
// verified Claims are placed on the request context (authn.ClaimsOf) and
// are the ONLY source of identity for downstream authorisation. Raw
// X-Actor / X-Actor-Role / X-Approver-* headers are never trusted here —
// they are reified into claims only when AUTH_DEV_MODE=true (the dev-mode
// bridge that keeps local dev and the header-based e2e harnesses working).
package httpsrv

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/munisp/pfaengine/internal/authn"
)

// DevModeEnabled reports whether the AUTH_DEV_MODE escape hatch is on.
// Default (unset or any other value) is STRICT mode.
func DevModeEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("AUTH_DEV_MODE")), "true")
}

// SecretFromEnv resolves a signing/hashing secret. In strict mode a missing
// secret is an error (callers log.Fatalf — boot must fail closed); in dev
// mode the development default is returned so local flows keep working.
func SecretFromEnv(name, devDefault string, devMode bool) (string, error) {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v, nil
	}
	if !devMode {
		return "", fmt.Errorf("%s must be set (fail-closed; or set AUTH_DEV_MODE=true for local dev)", name)
	}
	return devDefault, nil
}

// RequireAuth returns middleware enforcing verified-claims identity.
//
//	isPublic(r) marks routes that stay anonymous (vendor callbacks, health
//	probes of sub-engines, public verification endpoints). Public routes
//	pass without a token; a presented token is still verified and its
//	claims attached when valid (a malformed token is a 401 even there).
//
// Strict mode (devMode=false): any non-public request without a valid
// bearer token gets 401 UNAUTHORIZED. Dev mode: requests without a token
// pass with claims reified from the legacy identity headers.
func RequireAuth(v authn.Verifier, devMode bool, isPublic func(*http.Request) bool) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			public := isPublic != nil && isPublic(r)
			h := strings.TrimSpace(r.Header.Get("Authorization"))
			if h != "" {
				token, ok := strings.CutPrefix(h, "Bearer ")
				if !ok || strings.TrimSpace(token) == "" {
					WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED",
						errors.New("malformed Authorization header"))
					return
				}
				claims, err := v.VerifyClaims(strings.TrimSpace(token))
				if err != nil {
					WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED", err)
					return
				}
				next.ServeHTTP(w, r.WithContext(authn.WithClaims(r.Context(), claims)))
				return
			}
			if public {
				next.ServeHTTP(w, r)
				return
			}
			if devMode {
				next.ServeHTTP(w, r.WithContext(
					authn.WithClaims(r.Context(), authn.DevClaimsFromHeaders(r))))
				return
			}
			WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED",
				errors.New("bearer token required"))
		})
	}
}
