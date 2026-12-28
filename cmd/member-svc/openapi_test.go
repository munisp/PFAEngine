package main

import (
	"os"
	"testing"

	"github.com/munisp/pfaengine/internal/httpsrv"
)

// documentedElsewhere lists OpenAPI operations served by the other dedicated
// services (appx-layer binaries or the api-gateway), not by member-svc.
// Each entry must name the owning binary.
var documentedElsewhere = map[string]string{
	"POST /v1/kyc/nin/verify":              "cmd/kyc",
	"POST /v1/kyc/bvn/verify":              "cmd/kyc",
	"POST /v1/kyc/liveness":                "cmd/kyc",
	"GET /v1/kyc/liveness/{id}":            "cmd/kyc",
	"POST /v1/retirees/liveness":           "cmd/kyc (IAM_ALIVE kind)",
	"POST /v1/members/{id}/rsa":            "cmd/member",
	"POST /v1/consents":                    "cmd/member",
	"GET /v1/consents":                     "cmd/member",
	"POST /v1/employers":                   "cmd/employer-portal",
	"GET /v1/employers":                    "cmd/employer-portal",
	"GET /v1/claims":                       "cmd/benefit",
	"GET /v1/employers/{id}/onboarding":    "cmd/employer-portal",
	"POST /v1/employers/{id}/approve":      "cmd/employer-portal",
	"POST /v1/employers/{id}/steps/{step}": "cmd/employer-portal",
	"POST /v1/signup":                      "cmd/member-svc signup.go (public, mounted outside the auth chain)",
	"GET /v1/analytics/overview":           "cmd/analytics-svc",
	"GET /v1/analytics/timeseries":         "cmd/analytics-svc",
	"GET /v1/analytics/employers/health":   "cmd/analytics-svc",
	"GET /v1/analytics/funds/aum":          "cmd/analytics-svc",
	"POST /v1/employers/{id}/schedules":    "cmd/employer-portal",
	// Wave 12 (Track B): PRA s.4(5) group-life register routes.
	"POST /v1/employers/{id}/group-life":                   "cmd/employer-portal",
	"GET /v1/employers/{id}/group-life":                    "cmd/employer-portal",
	"POST /v1/employers/{id}/group-life/{policyId}/verify": "cmd/employer-portal",
	"GET /v1/employers/{id}/group-life/coverage":           "cmd/employer-portal",
	// Wave 12 (Track A): PenCom PCC evidence-pack lifecycle routes.
	"POST /v1/employers/{id}/pcc/applications":                 "cmd/employer-portal",
	"GET /v1/employers/{id}/pcc/applications":                  "cmd/employer-portal",
	"POST /v1/employers/{id}/pcc/applications/{appId}/refresh": "cmd/employer-portal",
	"POST /v1/employers/{id}/pcc/applications/{appId}/submit":  "cmd/employer-portal",
	"POST /v1/employers/{id}/pcc/applications/{appId}/review":  "cmd/employer-portal",
	// Wave 13 (Track G): PCC pack.pdf download + PRA s.11 penalty settlement.
	"GET /v1/employers/{id}/pcc/applications/{appId}/pack.pdf": "cmd/employer-portal",
	"POST /v1/employers/{id}/penalties/settle":                 "cmd/employer-portal",
	"GET /v1/employers/{id}/penalties/settlements":             "cmd/employer-portal",
	"POST /v1/contributions":                                   "cmd/contribution (schedule posting)",
	"GET /v1/members/{id}/contributions":                       "cmd/contribution",
	"GET /v1/members/{id}/statement.pdf":                       "cmd/statement (PDF rendering)",
	"POST /v1/statements/schedules":                            "cmd/statement",
	"GET /v1/reports/{return_code}":                            "cmd/reporting",
	"POST /v1/claims":                                          "cmd/benefit",
	"POST /v1/claims/{id}/decision":                            "cmd/benefit",
	"POST /v1/claims/{id}/instruct-payment":                    "cmd/benefit",
	"POST /v1/claims/{id}/confirm-paid":                        "cmd/benefit",
	"POST /v1/death-claims":                                    "cmd/benefit",
	"GET /v1/death-claims":                                     "cmd/benefit",
	"GET /v1/death-claims/{id}":                                "cmd/benefit",
	"POST /v1/death-claims/{id}/verify-docs":                   "cmd/benefit",
	"POST /v1/death-claims/{id}/approve":                       "cmd/benefit",
	"POST /v1/death-claims/{id}/pencom-submit":                 "cmd/benefit",
	"POST /v1/death-claims/{id}/pencom-decision":               "cmd/benefit",
	"POST /v1/claims/{id}/pencom-decision":                     "cmd/benefit",
	// Wave 20 pairing rollout: benefit-svc action-bound liveness for the
	// claim payout gates (top-level /v1/liveness stays on member-svc).
	"POST /v1/claims/liveness/challenges": "cmd/benefit",
	"POST /v1/claims/liveness/verify":     "cmd/benefit",
	"POST /v1/transfers":                  "cmd/transfer",
	// Wave 24 pairing rollout: transfer-svc action-bound liveness gates
	// the approval (submit-cycle) and settlement mutations.
	"POST /v1/transfers/{id}/submit-cycle":   "cmd/transfer",
	"POST /v1/transfers/{id}/settle":         "cmd/transfer",
	"POST /v1/transfers/liveness/challenges": "cmd/transfer",
	"POST /v1/transfers/liveness/verify":     "cmd/transfer",
	"GET /v1/funds/{id}/nav":                 "cmd/fund-pricing",
	"POST /v1/funds/{id}/nav":                "cmd/fund-pricing",
	"POST /v1/webhooks":                      "cmd/api-gateway (BFF route)",
	// Wave 26: OpenSearch repair path (durable-chain reindex) lives on
	// the audit service; the gateway mounts it via the /api/v1/audit
	// subtree.
	"POST /v1/audit/reindex": "cmd/audit",
}

// TestOpenAPIContract asserts the member-svc route table and
// api/openapi.yaml cannot drift: every member-svc route must be documented
// and every documented route must be implemented here or whitelisted above.
func TestOpenAPIContract(t *testing.T) {
	spec, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	documented, err := httpsrv.OpenAPIRoutes(spec)
	if err != nil {
		t.Fatal(err)
	}
	missing, extra := httpsrv.ContractDiff(documented, Routes(), documentedElsewhere)
	for _, m := range missing {
		t.Errorf("documented but not implemented by member-svc (whitelist with owner if served elsewhere): %s", m)
	}
	for _, e := range extra {
		t.Errorf("implemented by member-svc but not documented in api/openapi.yaml: %s", e)
	}
}
