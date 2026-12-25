package main

// Wave 13 (Track C): light route tests for the NDPA + VAPT compliance
// surface (routes_dataprotection.go), the R3 PenCas delegated-function
// routes (routes_pencas.go) and the annual reminder job (jobs.go).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/pencomrails"
)

// doDP calls a route in dev mode with an explicit actor role and body.
func doDP(t *testing.T, h http.Handler, method, path, role, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	if role != "" {
		req.Header.Set("X-Actor-Role", role)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func decodeJSON[T any](t *testing.T, rr *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rr.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %s: %v", rr.Body.String(), err)
	}
	return v
}

func TestDPComplianceWorkflow(t *testing.T) {
	h := newTestDeps().handler()

	// DPO: appoint, supersede, list.
	rr := doDP(t, h, "POST", "/api/v1/compliance/dpo", "STAFF",
		`{"name":"Ada Obi","email":"ada@pfa.ng","phone":"+2348012345678"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("appoint DPO: %d %s", rr.Code, rr.Body.String())
	}
	first := decodeJSON[struct {
		ID string `json:"id"`
	}](t, rr)
	rr = doDP(t, h, "POST", "/api/v1/compliance/dpo", "STAFF", `{"name":"Bala Yusuf","email":"bala@pfa.ng"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("reappoint DPO: %d %s", rr.Code, rr.Body.String())
	}
	rr = doDP(t, h, "GET", "/api/v1/compliance/dpo", "STAFF", "")
	dpoView := decodeJSON[struct {
		DPO struct {
			ID     string `json:"id"`
			Active bool   `json:"active"`
		} `json:"dpo"`
		History []struct {
			ID     string `json:"id"`
			Active bool   `json:"active"`
		} `json:"history"`
	}](t, rr)
	if dpoView.DPO.ID == first.ID || len(dpoView.History) != 2 {
		t.Fatalf("dpo view = %+v", dpoView)
	}
	actives := 0
	for _, d := range dpoView.History {
		if d.Active {
			actives++
		}
	}
	if actives != 1 {
		t.Fatalf("active DPOs = %d, want 1", actives)
	}

	// DPIA: register DRAFT, HIGH without mitigations cannot approve,
	// approve with mitigations.
	rr = doDP(t, h, "POST", "/api/v1/compliance/dpia", "STAFF",
		`{"title":"Biometric matching","purpose":"liveness","risk":"HIGH","review_due":"2028-01-31"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("register DPIA: %d %s", rr.Code, rr.Body.String())
	}
	dpia := decodeJSON[struct {
		ID string `json:"id"`
	}](t, rr)
	rr = doDP(t, h, "POST", "/api/v1/compliance/dpia/"+dpia.ID+"/approve", "STAFF", "")
	if rr.Code != http.StatusConflict {
		t.Fatalf("HIGH/no-mitigations approve: %d %s, want 409", rr.Code, rr.Body.String())
	}
	rr = doDP(t, h, "POST", "/api/v1/compliance/dpia", "STAFF",
		`{"title":"Cloud hosting","purpose":"infra","risk":"HIGH","mitigations":"encryption","review_due":"2028-01-31"}`)
	dpia2 := decodeJSON[struct {
		ID string `json:"id"`
	}](t, rr)
	rr = doDP(t, h, "POST", "/api/v1/compliance/dpia/"+dpia2.ID+"/approve", "STAFF", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("approve DPIA: %d %s", rr.Code, rr.Body.String())
	}

	// Processor.
	rr = doDP(t, h, "POST", "/api/v1/compliance/processors", "STAFF",
		`{"vendor":"Termii","purpose":"SMS dispatch","signed_on":"2026-01-01","expires_on":"2027-01-01"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("register processor: %d %s", rr.Code, rr.Body.String())
	}

	// Audit return: open, submit (ref required), list shows flags.
	rr = doDP(t, h, "POST", "/api/v1/compliance/audit-returns", "STAFF", `{"year":2026}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("open return: %d %s", rr.Code, rr.Body.String())
	}
	rr = doDP(t, h, "POST", "/api/v1/compliance/audit-returns/2026/submit", "STAFF", `{}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("submit without ref: %d, want 400", rr.Code)
	}
	rr = doDP(t, h, "POST", "/api/v1/compliance/audit-returns/2026/submit", "STAFF", `{"ref":"NDPC-AR-2027-0042"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("submit return: %d %s", rr.Code, rr.Body.String())
	}
	rr = doDP(t, h, "GET", "/api/v1/compliance/audit-returns", "STAFF", "")
	returns := decodeJSON[struct {
		Returns []struct {
			Year      int  `json:"year"`
			Submitted bool `json:"submitted"`
		} `json:"returns"`
	}](t, rr)
	if len(returns.Returns) != 1 || !returns.Returns[0].Submitted {
		t.Fatalf("returns = %+v", returns)
	}

	// Breach: HIGH requires NDPC + subjects before close.
	rr = doDP(t, h, "POST", "/api/v1/compliance/breaches", "STAFF",
		`{"description":"member CSV emailed to wrong vendor","affected_count":412,"severity":"HIGH"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("open breach: %d %s", rr.Code, rr.Body.String())
	}
	breach := decodeJSON[struct {
		ID string `json:"id"`
	}](t, rr)
	rr = doDP(t, h, "POST", "/api/v1/compliance/breaches/"+breach.ID+"/close", "STAFF", "")
	if rr.Code != http.StatusConflict {
		t.Fatalf("close before notifications: %d, want 409", rr.Code)
	}
	rr = doDP(t, h, "POST", "/api/v1/compliance/breaches/"+breach.ID+"/notify-ndpc", "STAFF", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("notify NDPC: %d %s", rr.Code, rr.Body.String())
	}
	rr = doDP(t, h, "POST", "/api/v1/compliance/breaches/"+breach.ID+"/close", "STAFF", "")
	if rr.Code != http.StatusConflict {
		t.Fatalf("HIGH close without subjects: %d, want 409", rr.Code)
	}
	doDP(t, h, "POST", "/api/v1/compliance/breaches/"+breach.ID+"/notify-subjects", "STAFF", "")
	rr = doDP(t, h, "POST", "/api/v1/compliance/breaches/"+breach.ID+"/close", "STAFF", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("close breach: %d %s", rr.Code, rr.Body.String())
	}

	// VAPT: register completed, report PenCom; uncompleted cannot report.
	rr = doDP(t, h, "POST", "/api/v1/compliance/vapt", "STAFF",
		`{"vendor":"CyberSec Ltd","scope":"internet-facing estate","started_on":"2026-02-01","completed_on":"2026-02-20","findings_critical":1,"findings_high":2,"report_ref":"VAPT-2026-001"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("register VAPT: %d %s", rr.Code, rr.Body.String())
	}
	vapt := decodeJSON[struct {
		ID string `json:"id"`
	}](t, rr)
	rr = doDP(t, h, "POST", "/api/v1/compliance/vapt/"+vapt.ID+"/report-pencom", "STAFF", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("report PenCom: %d %s", rr.Code, rr.Body.String())
	}
	rr = doDP(t, h, "POST", "/api/v1/compliance/vapt", "STAFF",
		`{"vendor":"CyberSec Ltd","scope":"2027 retest","started_on":"2027-02-25"}`)
	openV := decodeJSON[struct {
		ID string `json:"id"`
	}](t, rr)
	rr = doDP(t, h, "POST", "/api/v1/compliance/vapt/"+openV.ID+"/report-pencom", "STAFF", "")
	if rr.Code != http.StatusConflict {
		t.Fatalf("report uncompleted: %d, want 409", rr.Code)
	}

	// Pack: the consolidated board/PenCom surface.
	rr = doDP(t, h, "GET", "/api/v1/compliance/pack", "STAFF", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("pack: %d %s", rr.Code, rr.Body.String())
	}
	pack := decodeJSON[map[string]any](t, rr)
	if pack["dpia_count"].(float64) != 2 || pack["dpia_approved"].(float64) != 1 {
		t.Fatalf("pack DPIA = %v", pack)
	}
	if pack["processors_total"].(float64) != 1 {
		t.Fatalf("pack processors = %v", pack)
	}
	ar := pack["audit_return"].(map[string]any)
	if ar["year"].(float64) == 0 || ar["due_date"] == nil {
		t.Fatalf("pack audit_return = %v", ar)
	}
	vs := pack["vapt"].(map[string]any)
	if vs["pencom_reported"] != true || vs["open_engagements"].(float64) != 1 {
		t.Fatalf("pack vapt = %v", vs)
	}
	if pack["open_breaches"].(float64) != 0 {
		t.Fatalf("pack breaches = %v", pack)
	}
}

func TestDPStaffGating(t *testing.T) {
	h := newTestDeps().handler()
	for _, tc := range []struct{ method, path string }{
		{"POST", "/api/v1/compliance/dpo"},
		{"GET", "/api/v1/compliance/dpo"},
		{"POST", "/api/v1/compliance/dpia"},
		{"GET", "/api/v1/compliance/breaches"},
		{"POST", "/api/v1/compliance/vapt"},
		{"GET", "/api/v1/compliance/pack"},
		{"POST", "/api/v1/pencom/pencas/employer-code"},
		{"POST", "/api/v1/pencom/pencas/resolve-multiple-pin"},
		{"POST", "/api/v1/pencom/pencas/resolve-manual-nin"},
	} {
		// MEMBER role is not staff.
		rr := doDP(t, h, tc.method, tc.path, "MEMBER", `{}`)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("%s %s with MEMBER: %d, want 403", tc.method, tc.path, rr.Code)
		}
	}
}

func TestPenCasDelegatedRoutesFailClosed(t *testing.T) {
	h := newTestDeps().handler() // no PENCAS_URL/PENCAS_KEY -> nil client
	for _, path := range []string{
		"/api/v1/pencom/pencas/employer-code",
		"/api/v1/pencom/pencas/resolve-multiple-pin",
		"/api/v1/pencom/pencas/resolve-manual-nin",
	} {
		rr := doDP(t, h, "POST", path, "STAFF", `{}`)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: %d %s, want 503", path, rr.Code, rr.Body.String())
		}
		if !strings.Contains(rr.Body.String(), "RAIL_UNCONFIGURED") {
			t.Fatalf("%s: body=%s, want RAIL_UNCONFIGURED", path, rr.Body.String())
		}
	}
}

// penCasStub echoes a well-formed receipt for any envelope POST.
func penCasStub(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env struct {
			Header   string `json:"header"`
			Ref      string `json:"ref"`
			SHA256   string `json:"sha256"`
			RecCount int    `json:"record_count"`
		}
		if err := json.NewDecoder(r.Body).Decode(&env); err != nil {
			http.Error(w, `{"error":"bad envelope"}`, http.StatusBadRequest)
			return
		}
		op := strings.TrimPrefix(strings.Split(env.Header, "|")[1], "PENCAS-")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"receipt_id": "PC-2026-000900", "operation": op, "ref": env.Ref,
			"status": "ACCEPTED", "record_count": env.RecCount,
			"envelope_sha256": env.SHA256, "received_at": time.Now().UTC(),
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPenCasDelegatedRoutesWithStubRail(t *testing.T) {
	d := newTestDeps()
	d.pencas = &pencomrails.PenCasClient{BaseURL: penCasStub(t).URL, APIKey: "k1", PFACode: "PFA001"}
	h := d.handler()

	rr := doDP(t, h, "POST", "/api/v1/pencom/pencas/employer-code", "STAFF",
		`{"employer_id":"emp-001","name":"Dangote Cement Plc","rc_number":"RC12345"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("employer-code: %d %s", rr.Code, rr.Body.String())
	}
	rec := decodeJSON[pencomrails.PenCasReceipt](t, rr)
	if rec.ReceiptID != "PC-2026-000900" || rec.Operation != pencomrails.PenCasOpEmployerCodeGen {
		t.Fatalf("receipt = %+v", rec)
	}

	rr = doDP(t, h, "POST", "/api/v1/pencom/pencas/resolve-multiple-pin", "STAFF",
		`{"ref":"mpin-1","person_ref":"person-77","pins":["PEN123456789012","PEN210987654321"]}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("resolve-multiple-pin: %d %s", rr.Code, rr.Body.String())
	}
	rec = decodeJSON[pencomrails.PenCasReceipt](t, rr)
	if rec.Operation != pencomrails.PenCasOpResolveMultiplePIN {
		t.Fatalf("receipt = %+v", rec)
	}

	rr = doDP(t, h, "POST", "/api/v1/pencom/pencas/resolve-manual-nin", "STAFF",
		`{"ref":"mnin-1","nin":"12345678901","evidence_refs":["doc-birth-cert-1"]}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("resolve-manual-nin: %d %s", rr.Code, rr.Body.String())
	}
	rec = decodeJSON[pencomrails.PenCasReceipt](t, rr)
	if rec.Operation != pencomrails.PenCasOpResolveManualNIN {
		t.Fatalf("receipt = %+v", rec)
	}

	// Client-side validation never reaches the rail.
	rr = doDP(t, h, "POST", "/api/v1/pencom/pencas/resolve-manual-nin", "STAFF",
		`{"ref":"mnin-2","nin":"12345","evidence_refs":["doc-1"]}`)
	if rr.Code != http.StatusBadGateway {
		t.Fatalf("bad NIN: %d, want 502", rr.Code)
	}
}

func TestJobDPAnnualReminder(t *testing.T) {
	d := newTestDeps()
	d.notify = notify.NewService(&notify.MockSender{})
	h := d.handler()
	now := time.Now().UTC()

	// Seed: an old unsubmitted audit return (overdue past its 31 March
	// deadline). The VAPT side is covered by the never-completed flag.
	eng := d.dpEngine()
	if _, err := eng.EnsureAuditReturn("t1", "ops", now.Year()-2); err != nil {
		t.Fatal(err)
	}

	rr := doJob(t, h, "/api/v1/jobs/dp-annual-reminder", "STAFF")
	env := decodeJob(t, rr)
	if env.Job != "dp-annual-reminder" {
		t.Fatalf("envelope = %+v", env)
	}
	var sum struct {
		FilingYear      int  `json:"filing_year"`
		ReturnsDueCount int  `json:"returns_due_count"`
		VAPTOverdue     bool `json:"vapt_overdue"`
		VAPTNever       bool `json:"vapt_never_completed"`
		AuditMirrors    int  `json:"audit_mirrors"`
		Notified        int  `json:"notified"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if !sum.VAPTOverdue || !sum.VAPTNever {
		t.Fatalf("summary = %+v (no VAPT seeded -> never completed)", sum)
	}
	if sum.ReturnsDueCount < 1 {
		t.Fatalf("summary = %+v, want at least the auto-opened filing-year return flagged", sum)
	}
	if sum.AuditMirrors != sum.ReturnsDueCount+1 {
		t.Fatalf("summary = %+v", sum)
	}
	if sum.Notified < 1 {
		t.Fatalf("summary = %+v, want ops notifications", sum)
	}
	// Staff gating.
	if rr := doJob(t, h, "/api/v1/jobs/dp-annual-reminder", "MEMBER"); rr.Code != http.StatusForbidden {
		t.Fatalf("MEMBER: %d, want 403", rr.Code)
	}
}
