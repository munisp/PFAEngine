package main

// # --- Wave 13 Track E: migration + benefits SLA ---
//
// Route tests (light): staff gating, the batch lifecycle with
// dual-controlled apply, the dual-running mapping lookup, the
// dual-controlled merge decision flow with its ledger instruction, and
// the read-computed benefits-SLA report. Engine math and the Postgres
// repo live in internal/migration, internal/benefit and internal/store
// tests.

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/member"
	"github.com/munisp/pfaengine/internal/migration"
	"github.com/munisp/pfaengine/internal/money"
)

var (
	staffAliceHdr = map[string]string{"X-Actor-Role": "STAFF", "X-Actor": "alice"}
	staffBobHdr   = map[string]string{"X-Actor-Role": "STAFF", "X-Actor": "bob"}
)

// createMigBatch opens a batch as alice and returns its id.
func createMigBatch(t *testing.T, h http.Handler) string {
	t.Helper()
	rr := doHdr(t, h, http.MethodPost, "/api/v1/migration/batches", "t1",
		`{"source_system":"TRUSTFUND-LEGACY","label":"Q3 book"}`, staffAliceHdr)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create batch code = %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		Batch struct {
			ID string `json:"id"`
		} `json:"batch"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Batch.ID
}

func TestMigrationBatchRouteFlow(t *testing.T) {
	h := newTestDeps().handler()

	// Members are gated out: staff only.
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/migration/batches", "t1",
		`{"source_system":"X"}`, map[string]string{"X-Actor": "m-1"}); rr.Code != http.StatusForbidden {
		t.Fatalf("member code = %d, want 403", rr.Code)
	}

	batchID := createMigBatch(t, h)

	// Stage rows; an invalid row rejects the whole submission (422).
	rr := doHdr(t, h, http.MethodPost, "/api/v1/migration/batches/"+batchID+"/rows", "t1",
		`{"rows":[{"source_ref":"TF-1","member_id":"m-1"},{"source_ref":"TF-2"}]}`, staffAliceHdr)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid rows code = %d (%s)", rr.Code, rr.Body.String())
	}
	// Valid block stages; replay of a ref is an idempotent duplicate.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/batches/"+batchID+"/rows", "t1",
		`{"rows":[{"source_ref":"TF-1","member_id":"m-1","rsa_pin":"PEN100"},{"source_ref":"TF-2","member_id":"m-2"}]}`, staffAliceHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("rows code = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/batches/"+batchID+"/rows", "t1",
		`{"rows":[{"source_ref":"TF-1","member_id":"m-1"}]}`, staffAliceHdr)
	var addOut struct {
		Added      int `json:"added"`
		Duplicates int `json:"duplicates"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &addOut); err != nil {
		t.Fatal(err)
	}
	if addOut.Added != 0 || addOut.Duplicates != 1 {
		t.Fatalf("replay = %+v", addOut)
	}

	// Mapping is invisible before apply (dual-running: APPLIED only).
	rr = doHdr(t, h, http.MethodGet, "/api/v1/migration/map?source_ref=TF-1", "t1", "", staffAliceHdr)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("pre-apply lookup code = %d, want 404", rr.Code)
	}

	// Dual control: the creator cannot apply their own batch.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/batches/"+batchID+"/apply", "t1", `{}`, staffAliceHdr)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("creator apply code = %d (%s), want 403", rr.Code, rr.Body.String())
	}
	// A different staff actor applies.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/batches/"+batchID+"/apply", "t1", `{}`, staffBobHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("apply code = %d (%s)", rr.Code, rr.Body.String())
	}

	// The dual-running lookup now resolves source_ref -> member/RSA.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/migration/map?source_ref=TF-1", "t1", "", staffAliceHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("lookup code = %d (%s)", rr.Code, rr.Body.String())
	}
	var mapOut struct {
		Mapping struct {
			MemberID string `json:"member_id"`
			RSAPIN   string `json:"rsa_pin"`
			Status   string `json:"row_status"`
		} `json:"mapping"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &mapOut); err != nil {
		t.Fatal(err)
	}
	if mapOut.Mapping.MemberID != "m-1" || mapOut.Mapping.RSAPIN != "PEN100" || mapOut.Mapping.Status != "APPLIED" {
		t.Fatalf("mapping = %+v", mapOut.Mapping)
	}
}

// setupMergeRSAs registers one contributor holding two ACTIVE, PIN-issued
// RSAs (PEN100 primary, PEN100-DUP duplicate) and funds the duplicate's
// ledger account with 250,000 kobo. Returns the duplicate's RSA id.
func setupMergeRSAs(t *testing.T, d *deps) (primaryID, dupID string) {
	t.Helper()
	p := d.members.CreatePerson("t1", "Adaeze Okafor", "1980-04-12", "+234801", "ada@example.com")
	primary, err := d.members.OpenRSA("t1", p.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	dup, err := d.members.OpenRSA("t1", p.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.members.AckPIN(primary.ID, "PEN100"); err != nil {
		t.Fatal(err)
	}
	if err := d.members.AckPIN(dup.ID, "PEN100-DUP"); err != nil {
		t.Fatal(err)
	}
	for _, a := range []ledger.Account{
		{ID: "custody-cash", TenantID: "t1", Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"},
		{ID: rsaAccount("PEN100-DUP"), TenantID: "t1", Name: "RSA PEN100-DUP", Type: ledger.Liability, Currency: "NGN"},
	} {
		if err := d.ledger.OpenAccount(a); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.ledger.Post("t1", "fund duplicate", "fund-dup", []ledger.Posting{
		{AccountID: "custody-cash", Debit: money.Kobo(250000)},
		{AccountID: rsaAccount("PEN100-DUP"), Credit: money.Kobo(250000)},
	}); err != nil {
		t.Fatal(err)
	}
	return primary.ID, dup.ID
}

func TestMigrationMergeRouteFlow(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	primaryID, dupID := setupMergeRSAs(t, d)

	rr := doHdr(t, h, http.MethodPost, "/api/v1/migration/merges", "t1",
		`{"primary_rsa":"PEN100","duplicate_rsa":"PEN100-DUP"}`, staffAliceHdr)
	if rr.Code != http.StatusCreated {
		t.Fatalf("propose code = %d (%s)", rr.Code, rr.Body.String())
	}
	var propOut struct {
		Merge struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"merge"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &propOut); err != nil {
		t.Fatal(err)
	}
	mergeID := propOut.Merge.ID
	if propOut.Merge.Status != "PROPOSED" {
		t.Fatalf("merge = %+v", propOut.Merge)
	}

	// One active merge per duplicate RSA.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/merges", "t1",
		`{"primary_rsa":"PEN200","duplicate_rsa":"PEN100-DUP"}`, staffBobHdr)
	if rr.Code != http.StatusConflict {
		t.Fatalf("second active merge code = %d, want 409", rr.Code)
	}
	// Dual control: proposer cannot approve.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/merges/"+mergeID+"/approve", "t1", `{}`, staffAliceHdr)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("self-approve code = %d, want 403", rr.Code)
	}
	// Execute before approve is a conflict.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/merges/"+mergeID+"/execute", "t1", `{}`, staffBobHdr)
	if rr.Code != http.StatusConflict {
		t.Fatalf("pre-approve execute code = %d, want 409", rr.Code)
	}
	// Approve then execute: Wave 14 — the REAL merge runs (ledger move +
	// member-engine merge) before EXECUTED comes back.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/merges/"+mergeID+"/approve", "t1", `{}`, staffBobHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("approve code = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/merges/"+mergeID+"/execute", "t1", `{}`, staffBobHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("execute code = %d (%s)", rr.Code, rr.Body.String())
	}
	var execOut struct {
		Merge struct {
			Status    string `json:"status"`
			LedgerRef string `json:"ledger_ref"`
		} `json:"merge"`
		Instruction struct {
			Ref          string `json:"ref"`
			PrimaryRSA   string `json:"primary_rsa"`
			DuplicateRSA string `json:"duplicate_rsa"`
		} `json:"instruction"`
		Execution struct {
			LedgerRef    string `json:"ledger_ref"`
			BalanceMove  string `json:"balance_move"`
			MemberEngine string `json:"member_engine"`
		} `json:"execution"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &execOut); err != nil {
		t.Fatal(err)
	}
	wantRef := "RSAMERGE:t1:" + mergeID
	if execOut.Merge.Status != "EXECUTED" || execOut.Merge.LedgerRef != wantRef ||
		execOut.Instruction.Ref != wantRef ||
		execOut.Instruction.PrimaryRSA != "PEN100" ||
		execOut.Instruction.DuplicateRSA != "PEN100-DUP" ||
		execOut.Execution.LedgerRef != wantRef || execOut.Execution.BalanceMove == "" ||
		execOut.Execution.MemberEngine != "MERGED" {
		t.Fatalf("execute = %+v", execOut)
	}
	// The money actually moved: duplicate drained, primary credited.
	if bal := d.ledger.Balance(rsaAccount("PEN100-DUP")); bal != 0 {
		t.Fatalf("duplicate balance = %d, want 0", bal)
	}
	if bal := d.ledger.Balance(rsaAccount("PEN100")); bal != money.Kobo(250000) {
		t.Fatalf("primary balance = %d, want 250000", bal)
	}
	// The member engine merged: terminal duplicate, excluded from lookups.
	dup, _ := d.members.GetRSA(dupID)
	if dup.Status != member.StatusMerged || dup.PINStatus != member.PINMerged {
		t.Fatalf("duplicate = %+v", dup)
	}
	if _, ok := d.members.RSAByPIN("PEN100-DUP"); ok {
		t.Fatal("merged duplicate must not resolve by PIN")
	}
	if got, ok := d.members.RSAByPIN("PEN100"); !ok || got.ID != primaryID {
		t.Fatal("primary must still resolve by PIN")
	}
	// Idempotent re-execute: 200 replay, no double posting.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/merges/"+mergeID+"/execute", "t1", `{}`, staffBobHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("re-execute code = %d (%s)", rr.Code, rr.Body.String())
	}
	var reOut struct {
		Merge struct {
			Status    string `json:"status"`
			LedgerRef string `json:"ledger_ref"`
		} `json:"merge"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &reOut); err != nil {
		t.Fatal(err)
	}
	if reOut.Merge.Status != "EXECUTED" || reOut.Merge.LedgerRef != wantRef {
		t.Fatalf("re-execute = %+v", reOut)
	}
	if bal := d.ledger.Balance(rsaAccount("PEN100")); bal != money.Kobo(250000) {
		t.Fatalf("re-execute double-posted: primary balance = %d", bal)
	}
	if n := len(ledgerReferences(d.ledger, "RSAMERGE:")); n != 1 {
		t.Fatalf("RSAMERGE ledger entries = %d, want 1", n)
	}
	// List reflects the decision.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/migration/merges", "t1", "", staffAliceHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("list code = %d", rr.Code)
	}
}

// TestMigrationMergeExecuteUnwired: a migration engine without the
// Wave-14 seams fails closed — 503 MERGE_ENGINE_UNWIRED and the merge
// stays APPROVED (no half-state).
func TestMigrationMergeExecuteUnwired(t *testing.T) {
	d := newTestDeps()
	d.mig = migration.NewEngine() // no SetExecutionSeams: unwired
	h := d.handler()

	rr := doHdr(t, h, http.MethodPost, "/api/v1/migration/merges", "t1",
		`{"primary_rsa":"PEN100","duplicate_rsa":"PEN100-DUP"}`, staffAliceHdr)
	if rr.Code != http.StatusCreated {
		t.Fatalf("propose code = %d (%s)", rr.Code, rr.Body.String())
	}
	var propOut struct {
		Merge struct {
			ID string `json:"id"`
		} `json:"merge"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &propOut); err != nil {
		t.Fatal(err)
	}
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/merges/"+propOut.Merge.ID+"/approve", "t1", `{}`, staffBobHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("approve code = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/merges/"+propOut.Merge.ID+"/execute", "t1", `{}`, staffBobHdr)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("unwired execute code = %d (%s), want 503", rr.Code, rr.Body.String())
	}
	var errOut struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &errOut); err != nil {
		t.Fatal(err)
	}
	if errOut.Code != "MERGE_ENGINE_UNWIRED" {
		t.Fatalf("unwired error = %+v", errOut)
	}
	m, ok := d.mig.GetMerge("t1", propOut.Merge.ID)
	if !ok || m.Status != migration.MergeApproved || m.LedgerRef != "" {
		t.Fatalf("half-state after unwired execute: %+v", m)
	}
}

// TestMigrationMergeExecuteUnknownRSA: with seams wired, executing a
// merge whose RSAs do not exist in the member engine fails with 422
// MERGE_EXECUTION_FAILED and the merge stays APPROVED (retryable).
func TestMigrationMergeExecuteUnknownRSA(t *testing.T) {
	d := newTestDeps()
	h := d.handler()

	rr := doHdr(t, h, http.MethodPost, "/api/v1/migration/merges", "t1",
		`{"primary_rsa":"PEN100","duplicate_rsa":"PEN100-DUP"}`, staffAliceHdr)
	if rr.Code != http.StatusCreated {
		t.Fatalf("propose code = %d (%s)", rr.Code, rr.Body.String())
	}
	var propOut struct {
		Merge struct {
			ID string `json:"id"`
		} `json:"merge"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &propOut); err != nil {
		t.Fatal(err)
	}
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/merges/"+propOut.Merge.ID+"/approve", "t1", `{}`, staffBobHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("approve code = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = doHdr(t, h, http.MethodPost, "/api/v1/migration/merges/"+propOut.Merge.ID+"/execute", "t1", `{}`, staffBobHdr)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown-RSA execute code = %d (%s), want 422", rr.Code, rr.Body.String())
	}
	var errOut struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &errOut); err != nil {
		t.Fatal(err)
	}
	if errOut.Code != "MERGE_EXECUTION_FAILED" {
		t.Fatalf("error = %+v", errOut)
	}
	m, _ := d.migEngine().GetMerge("t1", propOut.Merge.ID)
	if m.Status != migration.MergeApproved || m.LedgerRef != "" {
		t.Fatalf("half-state after failed execute: %+v", m)
	}
}

func TestBenefitsSLAReportRoute(t *testing.T) {
	h := newTestDeps().handler()

	// Members are gated out: staff only.
	if rr := doHdr(t, h, http.MethodGet, "/api/v1/reports/benefits-sla", "t1", "",
		map[string]string{"X-Actor": "m-1"}); rr.Code != http.StatusForbidden {
		t.Fatalf("member code = %d, want 403", rr.Code)
	}
	// Empty register: zero report (no snapshot store in tests).
	rr := doHdr(t, h, http.MethodGet, "/api/v1/reports/benefits-sla?period=2026-11", "t1", "", staffAliceHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("report code = %d (%s)", rr.Code, rr.Body.String())
	}
	var rep struct {
		Period        string  `json:"period"`
		SLAHours      int     `json:"sla_hours"`
		ClaimsDecided int     `json:"claims_decided"`
		WithinSLA     int     `json:"within_48h"`
		Pct           float64 `json:"pct"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Period != "2026-11" || rep.SLAHours != 48 || rep.ClaimsDecided != 0 || rep.WithinSLA != 0 {
		t.Fatalf("report = %+v", rep)
	}
	// Bad period shape → 400.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/reports/benefits-sla?period=2026-13", "t1", "", staffAliceHdr)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("bad period code = %d, want 400", rr.Code)
	}
	// Default period (current month, UTC) is accepted.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/reports/benefits-sla", "t1", "", staffAliceHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("default period code = %d", rr.Code)
	}
}

// # --- end Wave 13 Track E ---
