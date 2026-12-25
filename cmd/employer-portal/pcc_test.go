package main

// Wave 12 Track A handler tests: the PCC evidence-pack routes
// (create / refresh / submit / review under dual control / list) against
// an in-memory engine with stub seams — no DB, mirroring the service's
// in-memory mode (DATABASE_URL unset).

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/pcc"
)

type pccTestArrears struct{ positions []pcc.ArrearsPosition }

func (s pccTestArrears) OutstandingArrears(_ context.Context, _, _ string, _ time.Time) ([]pcc.ArrearsPosition, error) {
	return s.positions, nil
}

type pccTestGroupLife struct{ valid bool }

func (s pccTestGroupLife) GroupLifeValid(_ context.Context, _, _ string, _ time.Time) (bool, string, error) {
	return s.valid, "policy GL-1 valid", nil
}

// pccTestServer resets the package globals and mounts the PCC routes
// behind the tenant middleware, returning the handler.
func pccTestServer(t *testing.T) http.Handler {
	t.Helper()
	mu.Lock()
	employers = map[string]*Employer{}
	caseByEmployer = map[string]string{}
	mu.Unlock()
	e := pcc.NewEngine(nil, nil)
	e.SetEmployerLookup(pcc.EmployerLookupFunc(pccEmployerExists))
	e.SetArrearsSource(pccTestArrears{})
	e.SetGroupLifeChecker(pccTestGroupLife{valid: true})
	pccEngine = e
	mux := http.NewServeMux()
	registerPCCRoutes(mux)
	return appx.TenantMiddleware(mux)
}

func seedEmployer(id, tenant string) {
	mu.Lock()
	defer mu.Unlock()
	employers[id] = &Employer{ID: id, TenantID: tenant, Compliance: "COMPLIANT"}
}

func pccReq(t *testing.T, h http.Handler, method, path, actor, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Tenant-ID", "acme")
	if actor != "" {
		req.Header.Set("X-Actor", actor)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("response not JSON: %v (%s)", err, rec.Body.String())
		}
	}
	return rec, out
}

func appFrom(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	app, ok := body["application"].(map[string]any)
	if !ok {
		t.Fatalf("no application in %v", body)
	}
	return app
}

func TestPCCRoutesLifecycle(t *testing.T) {
	h := pccTestServer(t)
	seedEmployer("emp-1", "acme")

	// Unknown employer -> 404.
	rec, _ := pccReq(t, h, "POST", "/v1/employers/emp-9/pcc/applications", "maker", `{"period_year":2025}`)
	if rec.Code != 404 {
		t.Fatalf("unknown employer = %d", rec.Code)
	}

	// Create.
	rec, body := pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications", "maker", `{"period_year":2025}`)
	if rec.Code != 201 {
		t.Fatalf("create = %d %v", rec.Code, body)
	}
	app := appFrom(t, body)
	if app["status"] != "DRAFT" {
		t.Fatalf("status %v", app["status"])
	}
	appID, _ := app["id"].(string)

	// Duplicate active application -> 409 ACTIVE_EXISTS.
	rec, body = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications", "maker", `{"period_year":2025}`)
	if rec.Code != 409 || body["code"] != "ACTIVE_EXISTS" {
		t.Fatalf("duplicate = %d %v", rec.Code, body)
	}

	// Submit before evidence refresh -> 409 EVIDENCE_REQUIRED.
	rec, body = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/submit", "maker", `{}`)
	if rec.Code != 409 || body["code"] != "EVIDENCE_REQUIRED" {
		t.Fatalf("early submit = %d %v", rec.Code, body)
	}

	// Refresh: generates the evidence pack (stubs wired -> clean pack).
	rec, body = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/refresh", "maker", `{}`)
	if rec.Code != 200 {
		t.Fatalf("refresh = %d %v", rec.Code, body)
	}
	app = appFrom(t, body)
	if app["status"] != "EVIDENCE_READY" || app["contributions_clear"] != true || app["group_life_valid"] != true {
		t.Fatalf("refreshed %v", app)
	}
	ev, ok := app["evidence"].(map[string]any)
	if !ok {
		t.Fatalf("no evidence pack in %v", app)
	}
	if ev["period_year"] != float64(2025) {
		t.Fatalf("pack %v", ev)
	}
	rem, _ := ev["remittance"].(map[string]any)
	if rem["clear"] != true || rem["source"] != "penalty-ledger" {
		t.Fatalf("remittance pack %v", rem)
	}

	// Staff gating: no X-Actor -> 403.
	rec, body = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/submit", "", `{}`)
	if rec.Code != 403 || body["code"] != "STAFF_REQUIRED" {
		t.Fatalf("no actor = %d %v", rec.Code, body)
	}

	// Submit (maker).
	rec, body = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/submit", "maker-ada", `{}`)
	if rec.Code != 200 || appFrom(t, body)["status"] != "SUBMITTED" {
		t.Fatalf("submit = %d %v", rec.Code, body)
	}

	// Dual control: the maker cannot review their own submission.
	rec, body = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/review", "maker-ada", `{"decision":"APPROVE"}`)
	if rec.Code != 403 || body["code"] != "MAKER_CHECKER" {
		t.Fatalf("same-approver = %d %v", rec.Code, body)
	}

	// Bad decision -> 400.
	rec, _ = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/review", "checker-bola", `{"decision":"MAYBE"}`)
	if rec.Code != 400 {
		t.Fatalf("bad decision = %d", rec.Code)
	}

	// A distinct checker approves -> ISSUED with cert ref + 1y validity.
	rec, body = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/review", "checker-bola", `{"decision":"APPROVE"}`)
	if rec.Code != 200 {
		t.Fatalf("approve = %d %v", rec.Code, body)
	}
	app = appFrom(t, body)
	if app["status"] != "ISSUED" {
		t.Fatalf("issued %v", app)
	}
	certRef, _ := app["cert_ref"].(string)
	if !strings.HasPrefix(certRef, "PCC-acme-2025-") {
		t.Fatalf("cert_ref %q", certRef)
	}
	issuedAt, _ := time.Parse(time.RFC3339Nano, app["issued_at"].(string))
	expiresAt, _ := time.Parse(time.RFC3339Nano, app["expires_at"].(string))
	if !expiresAt.Equal(issuedAt.AddDate(1, 0, 0)) {
		t.Fatalf("expires %v != issued+1y %v", expiresAt, issuedAt)
	}

	// ISSUED is immutable: further review -> 409.
	rec, body = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/review", "checker-chidi", `{"decision":"REJECT","reason":"late"}`)
	if rec.Code != 409 {
		t.Fatalf("re-review = %d %v", rec.Code, body)
	}

	// List carries the application incl. the pack.
	rec, body = pccReq(t, h, "GET", "/v1/employers/emp-1/pcc/applications", "", "")
	if rec.Code != 200 {
		t.Fatalf("list = %d", rec.Code)
	}
	apps, _ := body["applications"].([]any)
	if len(apps) != 1 {
		t.Fatalf("list %v", body)
	}
	first, _ := apps[0].(map[string]any)
	if first["id"] != appID || first["status"] != "ISSUED" {
		t.Fatalf("listed %v", first)
	}
}

func TestPCCRoutesReject(t *testing.T) {
	h := pccTestServer(t)
	seedEmployer("emp-1", "acme")

	_, body := pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications", "maker", `{"period_year":2025}`)
	appID := appFrom(t, body)["id"].(string)
	_, _ = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/refresh", "maker", `{}`)
	_, _ = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/submit", "maker", `{}`)

	// Reject without a reason -> 400.
	rec, body := pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/review", "checker", `{"decision":"REJECT"}`)
	if rec.Code != 400 || body["code"] != "BAD_REQUEST" {
		t.Fatalf("reasonless reject = %d %v", rec.Code, body)
	}
	// Reject with a reason -> REJECTED, notes carried.
	rec, body = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/review", "checker", `{"decision":"REJECT","reason":"group life lapsed"}`)
	if rec.Code != 200 {
		t.Fatalf("reject = %d %v", rec.Code, body)
	}
	app := appFrom(t, body)
	if app["status"] != "REJECTED" || app["notes"] != "group life lapsed" {
		t.Fatalf("rejected %v", app)
	}
	// REJECTED frees the employer/year slot.
	rec, _ = pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications", "maker", `{"period_year":2025}`)
	if rec.Code != 201 {
		t.Fatalf("slot not freed = %d", rec.Code)
	}
}

func TestPCCRoutesFailClosedEvidence(t *testing.T) {
	h := pccTestServer(t)
	// Rewire the engine WITHOUT the seams: evidence must fail closed.
	e := pcc.NewEngine(nil, nil)
	e.SetEmployerLookup(pcc.EmployerLookupFunc(pccEmployerExists))
	pccEngine = e
	seedEmployer("emp-1", "acme")

	_, body := pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications", "maker", `{"period_year":2025}`)
	appID := appFrom(t, body)["id"].(string)
	rec, body := pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/refresh", "maker", `{}`)
	if rec.Code != 200 {
		t.Fatalf("refresh = %d %v", rec.Code, body)
	}
	app := appFrom(t, body)
	if app["contributions_clear"] != false || app["group_life_valid"] != false {
		t.Fatalf("unwired seams must fail closed: %v", app)
	}
	ev, _ := app["evidence"].(map[string]any)
	findings, _ := ev["findings"].([]any)
	joined := ""
	for _, f := range findings {
		joined += f.(string) + ";"
	}
	if !strings.Contains(joined, "unverified (checker not wired)") || !strings.Contains(joined, "unverified (arrears source not wired)") {
		t.Fatalf("findings %v", findings)
	}
	if app["penalties_outstanding_kobo"] != float64(0) {
		t.Fatalf("penalties %v", app["penalties_outstanding_kobo"])
	}
}
