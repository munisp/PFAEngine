// Edge identity enforcement (auth-hardening wave): the gateway is the ONLY
// trusted ingress. It strips every client-supplied identity header
// (X-Tenant-ID, X-Actor, X-Actor-Role, X-Approver-1/2) from inbound
// requests and re-derives them exclusively from a verified authn bearer
// token. Requests without a valid token are forwarded with NO identity
// headers, so downstream services fail closed (401 from RequireAuth).
//
// In AUTH_DEV_MODE the legacy header-trust behaviour is restored end to end
// so local dev and the header-based e2e harnesses keep working.
package main

import (
	"net/http"
	"strings"

	"github.com/munisp/pfaengine/internal/authn"
)

// identityHeaders are stripped from every inbound request at the edge.
var identityHeaders = []string{
	"X-Tenant-ID",
	"X-Actor",
	"X-Actor-Role",
	"X-Approver-1",
	"X-Approver-2",
}

// gatewayPublicPaths are the method+path pairs forwarded without any
// identity derivation: inbound vendor webhooks and public callbacks (see
// deploy/k8s/ingress.yaml — the same paths are the only ones vendors can
// reach from outside). They still get their identity headers stripped — a
// public route must never receive client-supplied identity.
var gatewayPublicPaths = map[string]bool{
	"POST /v1/webhooks":                   true, // inbound vendor webhook registration/delivery path
	"POST /api/v1/ussd/callback":          true, // Africa's Talking USSD session callback (INT-08)
	"POST /api/v1/webhooks/instant-rails": true, // vendor instant-rail settlement webhooks (HMAC-verified service-side)
	"GET /webhooks/whatsapp":              true, // Meta Cloud API subscription challenge
	"POST /webhooks/whatsapp":             true, // Meta Cloud API inbound deliveries
	"POST /api/v1/signup":                 true, // member self sign-up (rate-limited, NIN-verified, member-only sign-in; tenant fixed service-side)
}

func isGatewayPublic(r *http.Request) bool {
	return gatewayPublicPaths[r.Method+" "+r.URL.Path]
}

// edgeAuth strips client-supplied identity headers and rewrites them from
// verified token claims only. devMode=true restores header trust.
func edgeAuth(v authn.Verifier, devMode bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if devMode {
				next.ServeHTTP(w, r)
				return
			}
			// Capture the dual-control second approver before stripping: it
			// is forwarded (unchanged, still a token) only when it verifies
			// — the second approver presents their own session token and the
			// downstream service re-verifies it. A plaintext approver name
			// can never cross the edge.
			approver2 := strings.TrimSpace(r.Header.Get("X-Approver-2"))
			for _, h := range identityHeaders {
				r.Header.Del(h)
			}
			if isGatewayPublic(r) {
				next.ServeHTTP(w, r)
				return
			}
			if token, ok := bearerToken(r); ok {
				if claims, err := v.VerifyClaims(token); err == nil {
					if claims.TenantID != "" {
						r.Header.Set("X-Tenant-ID", claims.TenantID)
					}
					if claims.Actor != "" {
						r.Header.Set("X-Actor", claims.Actor)
						r.Header.Set("X-Approver-1", claims.Actor)
					}
					if len(claims.Roles) > 0 {
						r.Header.Set("X-Actor-Role", joinRoles(claims.Roles))
					}
				}
				// Invalid/absent token: forward WITHOUT identity headers;
				// the downstream RequireAuth fails closed with 401.
			}
			if approver2 != "" {
				if _, err := v.VerifyClaims(approver2); err == nil {
					r.Header.Set("X-Approver-2", approver2)
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func bearerToken(r *http.Request) (string, bool) {
	token, ok := strings.CutPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
	token = strings.TrimSpace(token)
	return token, ok && token != ""
}

func joinRoles(roles []authn.Role) string {
	ss := make([]string, len(roles))
	for i, r := range roles {
		ss[i] = string(r)
	}
	return strings.Join(ss, ",")
}
