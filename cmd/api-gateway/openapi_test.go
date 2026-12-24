package main

import (
	"os"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/httpsrv"
)

// gatewayWhitelist documents the known contract exceptions for the BFF:
// routes the gateway serves that are intentionally absent from the public
// OpenAPI document (internal service surface routed for completeness, ops
// debug endpoints, and vendor callbacks documented in ingress.yaml).
var gatewayWhitelist = map[string]string{
	"GET /v1/webhooks/deliveries":   "ops debug endpoint, not public API",
	"POST /v1/events":               "dev event ingress (production: Kafka consumers)",
	"PROXY /api/v1/members/{id}":    "cmd/member member profile read (undocumented internal surface)",
	"PROXY /api/v1/rsa":             "cmd/member RSA registry (undocumented internal surface)",
	"PROXY /api/v1/rsas":            "cmd/member RSA registry list (undocumented internal surface)",
	"PROXY /api/v1/rsas/{id}/value": "cmd/fund-pricing RSA valuation (undocumented internal surface)",
	"PROXY /api/v1/ledger":          "cmd/ledger double-entry surface (internal service-to-service)",
	"PROXY /api/v1/reconciliation":  "cmd/reconciliation engine surface (undocumented internal surface)",
	"PROXY /api/v1/notifications":   "cmd/notification send/audit surface (undocumented internal surface)",
	"PROXY /api/v1/login":           "cmd/identity token issuance (public; auth enforced service-side)",
	"PROXY /api/v1/tenants":         "cmd/identity tenant provisioning (undocumented internal surface)",
	"PROXY /api/v1/staff":           "cmd/identity staff provisioning (undocumented internal surface)",
	"PROXY /api/v1/accounts":        "cmd/identity account/MFA surface (undocumented internal surface)",
	"PROXY /api/v1/jobs/runs":       "cmd/scheduler job-run introspection (undocumented ops surface)",
	"PROXY /webhooks/whatsapp":      "Meta Cloud API callback documented in deploy/k8s/ingress.yaml",
}

// coverageWhitelist documents the OpenAPI operations intentionally NOT
// proxied to a backend: each is either gateway-local or a documented alias
// of another operation.
var coverageWhitelist = map[string]string{
	"POST /v1/webhooks":          "gateway-local BFF route (tenant webhook registration)",
	"POST /v1/retirees/liveness": "implemented as POST /v1/kyc/liveness (IAM_ALIVE kind) on cmd/kyc",
}

// TestGatewayContract asserts every concrete gateway route is documented or
// whitelisted, and every reverse-proxy mount has at least one documented
// path beneath it (or an explicit whitelist justification).
func TestGatewayContract(t *testing.T) {
	spec, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	documented, err := httpsrv.OpenAPIRoutes(spec)
	if err != nil {
		t.Fatal(err)
	}

	docPaths := map[string]bool{}
	docRoutes := map[string]bool{}
	for _, d := range documented {
		docRoutes[d] = true
		parts := strings.SplitN(d, " ", 2)
		docPaths[parts[1]] = true
	}

	for _, route := range Routes() {
		if strings.HasPrefix(route, "PROXY ") {
			prefix := httpsrv.NormalizeRoute("GET " + strings.TrimPrefix(route, "PROXY "))[4:]
			if _, wl := gatewayWhitelist[route]; wl {
				continue
			}
			found := false
			for p := range docPaths {
				if p == prefix || strings.HasPrefix(p, prefix+"/") {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("proxy prefix %s has no documented path beneath it", route)
			}
			continue
		}
		if _, wl := gatewayWhitelist[route]; wl {
			continue
		}
		if !docRoutes[httpsrv.NormalizeRoute(route)] {
			t.Errorf("gateway route %s not documented in api/openapi.yaml (whitelist if intentional)", route)
		}
	}
}

// TestRouteCoverage asserts the reverse direction: every documented
// OpenAPI operation transits the gateway — each path must sit beneath a
// proxied backend mount or be explicitly whitelisted as
// public/gateway-local. This is the guard against new API surface
// silently bypassing the edge (header stripping, RequireAuth, rate
// limits).
func TestRouteCoverage(t *testing.T) {
	spec, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	documented, err := httpsrv.OpenAPIRoutes(spec)
	if err != nil {
		t.Fatal(err)
	}
	bs := backends()
	for _, d := range documented {
		if _, wl := coverageWhitelist[d]; wl {
			continue
		}
		path := strings.SplitN(d, " ", 2)[1]
		if !coveredByGateway("/api"+path, bs) {
			t.Errorf("documented route %s is not proxied by any gateway backend (whitelist if intentional)", d)
		}
	}
}

// coveredByGateway reports whether the gateway path candidate (the
// documented path with the public /api prefix) matches any backend mount.
func coveredByGateway(candidate string, bs []backend) bool {
	for _, b := range bs {
		if patternCovers(b.routePath(), b.subtree, candidate) {
			return true
		}
	}
	return false
}

// patternCovers reports whether a mux pattern covers a concrete path:
// exact patterns match segment-for-segment ({wildcards} match anything),
// subtree patterns match as a segment prefix.
func patternCovers(pattern string, subtree bool, path string) bool {
	psegs := splitPath(pattern)
	csegs := splitPath(path)
	if subtree {
		if len(csegs) < len(psegs) {
			return false
		}
	} else if len(csegs) != len(psegs) {
		return false
	}
	for i := range psegs {
		if strings.HasPrefix(psegs[i], "{") && strings.HasSuffix(psegs[i], "}") {
			continue
		}
		if psegs[i] != csegs[i] {
			return false
		}
	}
	return true
}

func splitPath(p string) []string {
	return strings.Split(strings.Trim(p, "/"), "/")
}
