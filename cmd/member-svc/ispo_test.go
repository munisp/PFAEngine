package main

// # --- Wave 15 Track C: ISPO ---
// Route + job coverage for the ISPO surface: the staff instrument
// register (one-ACTIVE supersede), suspend/revoke, ledger-posted
// execution with idempotent ref, the dual-controlled waiver (waver !=
// registrar), the compliance report, and the daily generation job
// (idempotent re-run). The engine is unit-tested exhaustively in
// internal/ispo — these tests pin the HTTP wiring.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ispo"
	"github.com/munisp/pfaengine/internal/money"
)

// doISPO issues one JSON request against the member-svc handler with dev
// identity headers (devMode=true in newTestDeps reifies them).
func doISPO(t *testing.T, h http.Handler, method, path, body, actor string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	req.Header.Set("X-Actor-Role", "STAFF")
	if actor != "" {
		req.Header.Set("X-Actor", actor)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func ispoTestDeps(t *testing.T) (*deps, http.Handler) {
	t.Helper()
	d := newTestDeps()
	d.ispo = ispo.NewEngine()
	return d, d.handler()
}

func registerISPO(t *testing.T, h http.Handler, actor string, amount int64) ispo.Instrument {
	t.Helper()
	rr := doISPO(t, h, http.MethodPost, "/api/v1/ispo/instruments",
		`{"employer_id":"ondo-state","issuer_ref":"SO-ONDO-2026","kind":"FIXED_AMOUNT","amount_kobo":`+
			ispoJSONNumber(amount)+`,"signed_on":"2026-01-05","effective_from":"2026-01-31"}`, actor)
	if rr.Code != http.StatusCreated {
		t.Fatalf("register = %d: %s", rr.Code, rr.Body.String())
	}
	var out struct {
		Instrument ispo.Instrument `json:"instrument"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Instrument
}

func ispoJSONNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestISPORegisterSupersedeSuspendRevoke(t *testing.T) {
	d := newTestDeps()
	d.ispo = ispo.NewEngine()
	h := d.handler()

	// Staff-gated.
	if rr := doISPOAnon(t, h, http.MethodPost, "/api/v1/ispo/instruments", `{}`); rr.Code != http.StatusForbidden {
		t.Fatalf("unstaffed register = %d, want 403", rr.Code)
	}

	first := registerISPO(t, h, "reg@pfa", 100_000_00)
	if first.Status != ispo.Active || first.RegisteredBy != "reg@pfa" {
		t.Fatalf("first = %+v", first)
	}
	second := registerISPO(t, h, "reg@pfa", 200_000_00)
	if second.ID == first.ID {
		t.Fatal("id collision")
	}
	// One ACTIVE per employer: the first was revoked by the second.
	if got, _ := d.ispo.Instrument("t1", first.ID); got.Status != ispo.Revoked || got.RevokedOn == nil {
		t.Fatalf("superseded first = %+v", got)
	}

	// List.
	rr := doISPO(t, h, http.MethodGet, "/api/v1/ispo/instruments?employer_id=ondo-state", "", "ops@pfa")
	if rr.Code != http.StatusOK {
		t.Fatalf("list = %d", rr.Code)
	}
	var list struct {
		Instruments []ispo.Instrument `json:"instruments"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list.Instruments) != 2 {
		t.Fatalf("list = %+v, %v", list, err)
	}

	// Suspend stops generation; revoke is terminal.
	rr = doISPO(t, h, http.MethodPost, "/api/v1/ispo/instruments/"+second.ID+"/suspend", "", "ops@pfa")
	if rr.Code != http.StatusOK {
		t.Fatalf("suspend = %d: %s", rr.Code, rr.Body.String())
	}
	rr = doISPO(t, h, http.MethodPost, "/api/v1/ispo/instruments/"+second.ID+"/suspend", "", "ops@pfa")
	if rr.Code != http.StatusConflict {
		t.Fatalf("re-suspend = %d, want 409", rr.Code)
	}
	rr = doISPO(t, h, http.MethodPost, "/api/v1/ispo/instruments/"+second.ID+"/revoke", "", "ops@pfa")
	if rr.Code != http.StatusOK {
		t.Fatalf("revoke = %d", rr.Code)
	}
	// Unknown instrument 404s.
	rr = doISPO(t, h, http.MethodPost, "/api/v1/ispo/instruments/ispo-999/revoke", "", "ops@pfa")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown revoke = %d, want 404", rr.Code)
	}
}

func doISPOAnon(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestISPOExecuteAndWaiveDualControl(t *testing.T) {
	d, h := ispoTestDeps(t)
	inst := registerISPO(t, h, "reg@pfa", 100_000_00)
	period := time.Now().UTC().Format("2006-01")
	if _, err := d.ispo.GeneratePeriod(nil, "t1", period); err != nil {
		t.Fatal(err)
	}

	// Partial execution posts Dr faac-clearing / Cr contribution-suspense
	// with the idempotent ref.
	rr := doISPO(t, h, http.MethodPost,
		"/api/v1/ispo/deductions/"+inst.ID+"/"+period+"/execute", `{"amount_kobo":4000000}`, "ops@pfa")
	if rr.Code != http.StatusOK {
		t.Fatalf("execute = %d: %s", rr.Code, rr.Body.String())
	}
	var execOut struct {
		Deduction ispo.Deduction `json:"deduction"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &execOut); err != nil {
		t.Fatal(err)
	}
	wantRef := "ispo:ondo-state|" + period + "|" + inst.ID
	if execOut.Deduction.Status != ispo.Partial || execOut.Deduction.LedgerRef != wantRef {
		t.Fatalf("executed = %+v, want ref %s", execOut.Deduction, wantRef)
	}
	entries := d.ledger.Entries()
	if len(entries) != 1 || entries[0].Reference != wantRef {
		t.Fatalf("ledger entries = %+v", entries)
	}

	// Dual control: the registrar cannot waive.
	rr = doISPO(t, h, http.MethodPost,
		"/api/v1/ispo/deductions/"+inst.ID+"/"+period+"/waive", `{"reason":"self"}`, "reg@pfa")
	if rr.Code != http.StatusConflict {
		t.Fatalf("self-waive = %d, want 409", rr.Code)
	}
	// A different staff member waives; reason required.
	rr = doISPO(t, h, http.MethodPost,
		"/api/v1/ispo/deductions/"+inst.ID+"/"+period+"/waive", `{"reason":" "}`, "ops@pfa")
	if rr.Code == http.StatusOK {
		t.Fatal("blank reason waived")
	}
	rr = doISPO(t, h, http.MethodPost,
		"/api/v1/ispo/deductions/"+inst.ID+"/"+period+"/waive",
		`{"reason":"FAAC allocation delayed by federation account"}`, "ops@pfa")
	if rr.Code != http.StatusOK {
		t.Fatalf("waive = %d: %s", rr.Code, rr.Body.String())
	}
	var waiveOut struct {
		Deduction ispo.Deduction `json:"deduction"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &waiveOut); err != nil {
		t.Fatal(err)
	}
	if waiveOut.Deduction.Status != ispo.Waived || waiveOut.Deduction.WaivedBy != "ops@pfa" {
		t.Fatalf("waived = %+v", waiveOut.Deduction)
	}
	// Audit mirror recorded.
	found := false
	for _, e := range d.audit.Events() {
		if e.Action == "ispo.deduction_waived" {
			found = true
		}
	}
	if !found {
		t.Fatal("ispo.deduction_waived audit record missing")
	}

	// Compliance report: one waived period (excused) → vacuous 1000.
	rr = doISPO(t, h, http.MethodGet,
		"/api/v1/ispo/compliance?employer_id=ondo-state&from="+period+"&to="+period, "", "ops@pfa")
	if rr.Code != http.StatusOK {
		t.Fatalf("compliance = %d: %s", rr.Code, rr.Body.String())
	}
	var repOut struct {
		Report ispo.ComplianceReport `json:"report"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &repOut); err != nil {
		t.Fatal(err)
	}
	if repOut.Report.Periods != 1 || repOut.Report.Waived != 1 || repOut.Report.ComplianceMille != 1000 {
		t.Fatalf("report = %+v", repOut.Report)
	}
}

func TestJobISPOGenerateRoute(t *testing.T) {
	d := newTestDeps()
	d.ispo = ispo.NewEngine()
	if _, _, err := d.ispo.RegisterInstrument("t1", ispo.RegisterInstrumentInput{
		EmployerID: "ondo-state", IssuerRef: "SO-1", Kind: ispo.FixedAmount,
		AmountKobo:    koboPtrISPO(100_000_00),
		SignedOn:      time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EffectiveFrom: time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC),
		RegisteredBy:  "reg@pfa",
	}); err != nil {
		t.Fatal(err)
	}
	// A SCHEDULE_LINKED instrument with an UNWIRED payroll source fails
	// closed: the row lands EXPECTED with expected=0 + data_gap.
	if _, _, err := d.ispo.RegisterInstrument("t1", ispo.RegisterInstrumentInput{
		EmployerID: "lagos-state", IssuerRef: "SO-2", Kind: ispo.ScheduleLinked,
		PayrollScheduleRef: "sch-lagos",
		SignedOn:           time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EffectiveFrom:      time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	h := d.handler()

	// Staff-gated.
	if rr := doJob(t, h, "/api/v1/jobs/ispo-generate", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("unstaffed ispo-generate = %d, want 403", rr.Code)
	}
	// Bad period.
	if rr := doJob(t, h, "/api/v1/jobs/ispo-generate?period=2026-13", "STAFF"); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad period = %d, want 400", rr.Code)
	}

	rr := doJob(t, h, "/api/v1/jobs/ispo-generate?period=2026-06", "STAFF")
	env := decodeJob(t, rr)
	var sum struct {
		Instruments     int `json:"instruments"`
		Generated       int `json:"generated"`
		SkippedExisting int `json:"skipped_existing"`
		DataGaps        int `json:"data_gaps"`
	}
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Instruments != 2 || sum.Generated != 2 || sum.SkippedExisting != 0 || sum.DataGaps != 1 {
		t.Fatalf("summary = %+v", sum)
	}

	// Idempotent re-run: nothing regenerates.
	rr = doJob(t, h, "/api/v1/jobs/ispo-generate?period=2026-06", "STAFF")
	env = decodeJob(t, rr)
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Generated != 0 || sum.SkippedExisting != 2 {
		t.Fatalf("replay summary = %+v", sum)
	}
	// Job run mirrored into the audit chain.
	found := false
	for _, e := range d.audit.Events() {
		if e.Action == "job.ispo-generate" {
			found = true
		}
	}
	if !found {
		t.Fatal("job.ispo-generate audit record missing")
	}
}

func koboPtrISPO(n int64) *money.Kobo {
	k := money.Kobo(n)
	return &k
}

// --- end Wave 15 Track C: ISPO ---
