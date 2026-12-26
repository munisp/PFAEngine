package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/benefit"
	"github.com/munisp/pfaengine/internal/death"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/pencomrails"
)

// testSigningSecret backs the dev-mode fixture verifier; header-driven
// requests never hit it (the dev bridge reifies claims from headers).
const testSigningSecret = "test-signing-secret-0123456789"

type payoutFixture struct {
	t   *testing.T
	srv *httptest.Server
	lg  *ledger.Ledger
	cas *pencomrails.PenCasClient // fake PenCas channel (receipt echo)
}

// fakePenCas stands up an httptest PenCas rail that validates the Bearer
// credential and echoes a well-formed receipt (matching envelope hash) for
// the submitted s.8(2) application.
func fakePenCas(t *testing.T) *pencomrails.PenCasClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-pencas-key" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var env struct {
			SHA256      string `json:"sha256"`
			Ref         string `json:"ref"`
			RecordCount int    `json:"record_count"`
		}
		_ = json.NewDecoder(r.Body).Decode(&env)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"receipt_id":"PC-TEST-1","operation":"DEATH_BENEFIT_APPROVAL","ref":%q,`+
			`"status":"ACCEPTED","record_count":%d,"envelope_sha256":%q,"received_at":%q}`,
			env.Ref, env.RecordCount, env.SHA256, time.Now().UTC().Format(time.RFC3339))
	}))
	t.Cleanup(srv.Close)
	return &pencomrails.PenCasClient{BaseURL: srv.URL, APIKey: "test-pencas-key"}
}

func newPayoutFixture(t *testing.T) *payoutFixture {
	t.Helper()
	lg := ledger.New()
	// Mirror member-svc openMemberAccounts + a contribution posting so the
	// member RSA carries a balance the payout can debit.
	_ = lg.OpenAccount(ledger.Account{ID: "custody-cash", TenantID: "t1", Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"})
	_ = lg.OpenAccount(ledger.Account{ID: benefit.RSAAccount("rsa-1"), TenantID: "t1", Name: "RSA rsa-1", Type: ledger.Liability, Currency: "NGN"})
	if _, err := lg.Post("t1", "contribution 2024-01", "seed", []ledger.Posting{
		{AccountID: "custody-cash", Debit: money.NGN(500000)},
		{AccountID: benefit.RSAAccount("rsa-1"), Credit: money.NGN(500000)},
	}); err != nil {
		t.Fatal(err)
	}
	svc := benefit.NewService()
	svc.AttachLedger(lg)
	// The mux shares the service ledger, mirroring production (single ledger
	// authority; DATABASE_URL attaches the Postgres repo in main()). The
	// full production chain is mounted: tenant resolution OUTSIDE
	// verified-claims auth, dev-mode header bridge on (AUTH_DEV_MODE). The
	// Wave-8 PenCom stage is exercised against a fake PenCas rail.
	cas := fakePenCas(t)
	srv := httptest.NewServer(secure(authn.NewVerifier(testSigningSecret), true, newMux(svc, audit.NewStore(), lg, death.NewEngine(), cas, nil)))
	t.Cleanup(srv.Close)
	return &payoutFixture{t: t, srv: srv, lg: lg, cas: cas}
}

// do issues a request with optional legacy identity headers (dev bridge).
func (f *payoutFixture) do(method, path, actor, role, body string) (int, map[string]any) {
	f.t.Helper()
	var rdr *bytes.Buffer
	if body != "" {
		rdr = bytes.NewBufferString(body)
	} else {
		rdr = &bytes.Buffer{}
	}
	req, err := http.NewRequest(method, f.srv.URL+path, rdr)
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", "t1")
	if actor != "" {
		req.Header.Set("X-Actor", actor)
	}
	if role != "" {
		req.Header.Set("X-Actor-Role", role)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// reqActor is req plus a verified (dev-bridge) STAFF identity: the legacy
// X-Actor header with an OPS role, reified into claims by the middleware.
func (f *payoutFixture) reqActor(method, path, actor, body string) (int, map[string]any) {
	return f.do(method, path, actor, "OPS", body)
}

// TestDeathClaimPayoutLifecycle drives FR-512/BR-20 over HTTP with the
// Wave-8 PenCom stage (G4, PRA 2014 s.8(2)): submit -> docs+NOK KYC verify
// -> internal maker-checker approve (payout BLOCKED) -> PenCom submission
// via the PenCas channel -> staff-recorded PenCom decision (dual control)
// -> only then the deceased member's RSA is debited via the standard
// payout clearing path.
func TestDeathClaimPayoutLifecycle(t *testing.T) {
	f := newPayoutFixture(t)

	// Staff gate: no identity at all (empty dev claims, no role).
	if code, _ := f.reqActor("POST", "/v1/death-claims", "", `{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"WILL_PROBATE"}`); code != 403 {
		t.Fatalf("ungated submit = %d, want 403", code)
	}
	// Staff gate: a MEMBER role is not staff.
	if code, _ := f.do("POST", "/v1/death-claims", "member-1", "MEMBER", `{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"WILL_PROBATE"}`); code != 403 {
		t.Fatalf("member submit = %d, want 403", code)
	}
	code, body := f.reqActor("POST", "/v1/death-claims", "maker1",
		`{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"WILL_PROBATE","nok_id":"nok-1","amount_kobo":20000000}`)
	if code != 201 {
		t.Fatalf("submit = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("no claim id: %v", body)
	}
	if got, _ := body["submitted_by"].(string); got != "maker1" {
		t.Fatalf("submitted_by = %q, want the verified claims identity maker1", got)
	}
	// Post-delegation claims require PenCom approval.
	if pr, _ := body["pencom_required"].(bool); !pr {
		t.Fatalf("pencom_required must be true for new claims: %v", body)
	}
	// Approval before docs verification is blocked.
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker1", `{}`); code != 422 {
		t.Fatalf("approve before docs = %d, want 422", code)
	}
	// PenCom stage rejected before internal approval (409 state machine).
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-submit", "ops1", `{}`); code != 409 {
		t.Fatalf("pencom-submit before internal approval = %d, want 409", code)
	}
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-decision", "ops1",
		`{"pencom_ref":"PENCOM-2026-0001","approved":true}`); code != 409 {
		t.Fatalf("pencom-decision before submission = %d, want 409", code)
	}
	// Verify docs + NOK KYC.
	code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/verify-docs", "ops1", `{"nok_kyc_passed":true}`)
	if code != 200 {
		t.Fatalf("verify-docs = %d %v", code, body)
	}
	// Double verification rejected.
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/verify-docs", "ops1", `{"nok_kyc_passed":true}`); code != 409 {
		t.Fatalf("re-verify = %d, want 409", code)
	}
	// Maker-checker: submitter cannot approve (claims identity, not header).
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "maker1", `{}`); code != 403 {
		t.Fatalf("self-approve = %d, want 403", code)
	}
	// Internal approval: payout is now BLOCKED pending PenCom (G4) — no
	// ledger movement, claim APPROVED with pencom_required.
	code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker1", `{"custodian_ref":"PFC-D1"}`)
	if code != 200 {
		t.Fatalf("approve = %d %v", code, body)
	}
	claim, _ := body["claim"].(map[string]any)
	if got, _ := claim["status"].(string); got != "APPROVED" {
		t.Fatalf("claim after internal approval: %v", body)
	}
	payout, _ := body["payout"].(map[string]any)
	if got, _ := payout["status"].(string); got != "PENCOM_APPROVAL_REQUIRED" {
		t.Fatalf("payout must be blocked pending PenCom: %v", body)
	}
	if got := f.lg.Balance(benefit.RSAAccount("rsa-1")); got != money.NGN(500000) {
		t.Fatalf("no ledger movement allowed before PenCom approval, balance = %s", got.Naira())
	}
	// Payout-instruction retry before PenCom approval: clear 409.
	code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker1", `{}`)
	if code != 409 {
		t.Fatalf("payout retry before PenCom approval = %d, want 409", code)
	}
	// Lodge the s.8(2) application via the PenCas channel.
	code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-submit", "ops1", `{}`)
	if code != 200 {
		t.Fatalf("pencom-submit = %d %v", code, body)
	}
	claim, _ = body["claim"].(map[string]any)
	if got, _ := claim["status"].(string); got != "PENCOM_SUBMITTED" {
		t.Fatalf("claim after pencom-submit: %v", body)
	}
	if got, _ := claim["pencom_receipt_id"].(string); got != "PC-TEST-1" {
		t.Fatalf("pencom receipt not bound: %v", body)
	}
	receipt, _ := body["pencom_receipt"].(map[string]any)
	if got, _ := receipt["receipt_id"].(string); got != "PC-TEST-1" {
		t.Fatalf("pencom receipt missing: %v", body)
	}
	// Dual control: the internal approver may NOT record the PenCom decision.
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-decision", "checker1",
		`{"pencom_ref":"PENCOM-2026-0001","approved":true}`); code != 403 {
		t.Fatalf("pencom-decision by internal approver = %d, want 403 PENCOM_DUAL_CONTROL", code)
	}
	// Reference is mandatory.
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-decision", "ops2",
		`{"approved":true}`); code != 400 {
		t.Fatalf("pencom-decision without ref = %d, want 400", code)
	}
	// Record PenCom approval (recorder != internal approver): payout gate
	// opens — RSA debited, clearing credited.
	code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-decision", "ops2",
		`{"pencom_ref":"PENCOM-2026-0001","approved":true,"decided_at":"2026-11-20T09:00:00Z","custodian_ref":"PFC-D1"}`)
	if code != 200 {
		t.Fatalf("pencom-decision = %d %v", code, body)
	}
	claim, _ = body["claim"].(map[string]any)
	if got, _ := claim["status"].(string); got != "PENCOM_APPROVED" {
		t.Fatalf("claim after pencom approval: %v", body)
	}
	if got, _ := claim["pencom_ref"].(string); got != "PENCOM-2026-0001" {
		t.Fatalf("pencom ref not recorded: %v", body)
	}
	if got, _ := claim["pencom_recorded_by"].(string); got != "ops2" {
		t.Fatalf("pencom recorder not attributed: %v", body)
	}
	if got := f.lg.Balance(benefit.RSAAccount("rsa-1")); got != money.NGN(300000) {
		t.Fatalf("deceased RSA balance = %s, want ₦300,000.00", got.Naira())
	}
	if got := f.lg.Balance(benefit.PayoutClearingAccount); got != money.NGN(200000) {
		t.Fatalf("clearing = %s, want ₦200,000.00", got.Naira())
	}
	payout, _ = body["payout"].(map[string]any)
	bid, _ := payout["benefit_claim_id"].(string)
	if bid == "" {
		t.Fatalf("no benefit claim id: %v", body)
	}
	// Re-approval of a paid-out claim is rejected.
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker2", `{}`); code != 409 {
		t.Fatalf("re-approve = %d, want 409", code)
	}
	// Custodian settles the death payout like any other claim (staff).
	code, body = f.reqActor("POST", "/v1/claims/"+bid+"/confirm-paid", "custodian-ops", `{"payment_ref":"PAY-D1"}`)
	if code != 200 {
		t.Fatalf("confirm-paid = %d %v", code, body)
	}
	if got := f.lg.Balance(benefit.PayoutClearingAccount); got != 0 {
		t.Fatalf("clearing must net to zero, got %s", got.Naira())
	}
}

// TestDeathClaimPenComRejected: a PenCom rejection is terminal — no payout
// ever executes and the claim cannot be re-approved.
func TestDeathClaimPenComRejected(t *testing.T) {
	f := newPayoutFixture(t)
	code, body := f.reqActor("POST", "/v1/death-claims", "maker1",
		`{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"WILL_PROBATE","nok_id":"nok-1","amount_kobo":20000000}`)
	if code != 201 {
		t.Fatalf("submit = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	_, _ = f.reqActor("POST", "/v1/death-claims/"+id+"/verify-docs", "ops1", `{"nok_kyc_passed":true}`)
	if code, _ = f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker1", `{}`); code != 200 {
		t.Fatalf("approve = %d", code)
	}
	if code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-submit", "ops1", `{}`); code != 200 {
		t.Fatalf("pencom-submit = %d %v", code, body)
	}
	code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-decision", "ops2",
		`{"pencom_ref":"PENCOM-2026-0002","approved":false}`)
	if code != 200 {
		t.Fatalf("pencom-decision = %d %v", code, body)
	}
	claim, _ := body["claim"].(map[string]any)
	if got, _ := claim["status"].(string); got != "PENCOM_REJECTED" {
		t.Fatalf("claim after pencom rejection: %v", body)
	}
	if n := len(f.lg.Entries()); n != 1 { // only the seed contribution
		t.Fatalf("rejected claim must never post, entries = %d", n)
	}
	// Rejected claims cannot re-enter the approval path.
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker2", `{}`); code == 200 {
		t.Fatal("approve after PenCom rejection must be rejected")
	}
}

// TestDeathClaimPenCasUnconfigured: fail-closed (G2) — with the PenCas
// channel unconfigured the pencom-submit route answers 503
// RAIL_UNCONFIGURED and the claim stays safely blocked pre-payout.
func TestDeathClaimPenCasUnconfigured(t *testing.T) {
	lg := ledger.New()
	_ = lg.OpenAccount(ledger.Account{ID: "custody-cash", TenantID: "t1", Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"})
	_ = lg.OpenAccount(ledger.Account{ID: benefit.RSAAccount("rsa-1"), TenantID: "t1", Name: "RSA rsa-1", Type: ledger.Liability, Currency: "NGN"})
	if _, err := lg.Post("t1", "seed", "seed", []ledger.Posting{
		{AccountID: "custody-cash", Debit: money.NGN(500000)},
		{AccountID: benefit.RSAAccount("rsa-1"), Credit: money.NGN(500000)},
	}); err != nil {
		t.Fatal(err)
	}
	svc := benefit.NewService()
	svc.AttachLedger(lg)
	// nil PenCas client = unconfigured channel.
	srv := httptest.NewServer(secure(authn.NewVerifier(testSigningSecret), true, newMux(svc, audit.NewStore(), lg, death.NewEngine(), nil, nil)))
	defer srv.Close()
	f := &payoutFixture{t: t, srv: srv, lg: lg}

	code, body := f.reqActor("POST", "/v1/death-claims", "maker1",
		`{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"WILL_PROBATE","amount_kobo":20000000}`)
	if code != 201 {
		t.Fatalf("submit = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	_, _ = f.reqActor("POST", "/v1/death-claims/"+id+"/verify-docs", "ops1", `{"nok_kyc_passed":true}`)
	if code, _ = f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker1", `{}`); code != 200 {
		t.Fatalf("approve = %d", code)
	}
	code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-submit", "ops1", `{}`)
	if code != 503 || body["code"] != "RAIL_UNCONFIGURED" {
		t.Fatalf("pencom-submit unconfigured = %d %v, want 503 RAIL_UNCONFIGURED", code, body)
	}
	// The claim is still blocked: payout retry stays a clear 409.
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker1", `{}`); code != 409 {
		t.Fatalf("payout retry while channel down = %d, want 409", code)
	}
	if n := len(lg.Entries()); n != 1 {
		t.Fatalf("blocked claim must never post, entries = %d", n)
	}
}

// TestDeathClaimFullBalanceDefault: amount_kobo 0 pays out the full RSA
// balance after the PenCom stage — an en-bloc (depleted-RSA) payout that
// the s.8(2) application flags for PenCom.
func TestDeathClaimFullBalanceDefault(t *testing.T) {
	f := newPayoutFixture(t)
	code, body := f.reqActor("POST", "/v1/death-claims", "maker1",
		`{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"LETTER_OF_ADMIN","nok_id":"nok-1"}`)
	if code != 201 {
		t.Fatalf("submit = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/verify-docs", "ops1", `{"nok_kyc_passed":true}`); code != 200 {
		t.Fatalf("verify = %d %v", code, body)
	}
	if code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker1", `{}`); code != 200 {
		t.Fatalf("approve = %d %v", code, body)
	}
	// PenCom stage: submit (flags the en-bloc depletion) then decision.
	code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-submit", "ops1", `{}`)
	if code != 200 {
		t.Fatalf("pencom-submit = %d %v", code, body)
	}
	if claim, _ := body["claim"].(map[string]any); claim["depleted_rsa"] != true {
		t.Fatalf("full-balance payout must be flagged depleted_rsa: %v", body)
	}
	if code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-decision", "ops2",
		`{"pencom_ref":"PENCOM-2026-0003","approved":true}`); code != 200 {
		t.Fatalf("pencom-decision = %d %v", code, body)
	}
	if got := f.lg.Balance(benefit.RSAAccount("rsa-1")); got != 0 {
		t.Fatalf("deceased RSA = %s, want zero after full payout", got.Naira())
	}
}

// TestDeathClaimInsufficientBalance: PenCom approval stands but the payout
// fails fail-closed when the RSA cannot cover the amount; the claim stays
// PENCOM_APPROVED and un-paid-out so staff can remedy and retry.
func TestDeathClaimInsufficientBalance(t *testing.T) {
	f := newPayoutFixture(t)
	code, body := f.reqActor("POST", "/v1/death-claims", "maker1",
		`{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"WILL_PROBATE","amount_kobo":60000000}`)
	if code != 201 {
		t.Fatalf("submit = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	_, _ = f.reqActor("POST", "/v1/death-claims/"+id+"/verify-docs", "ops1", `{"nok_kyc_passed":true}`)
	if code, _ = f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker1", `{}`); code != 200 {
		t.Fatalf("approve = %d", code)
	}
	if code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-submit", "ops1", `{}`); code != 200 {
		t.Fatalf("pencom-submit = %d %v", code, body)
	}
	code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/pencom-decision", "ops2",
		`{"pencom_ref":"PENCOM-2026-0004","approved":true}`)
	if code != 422 || body["code"] != "INSUFFICIENT_BALANCE" {
		t.Fatalf("pencom-decision = %d %v, want 422 INSUFFICIENT_BALANCE", code, body)
	}
	if n := len(f.lg.Entries()); n != 1 { // only the seed contribution
		t.Fatalf("failed payout must not post, entries = %d", n)
	}
	// The claim stays PENCOM_APPROVED and un-paid-out (staff read).
	code, body = f.reqActor("GET", "/v1/death-claims/"+id, "ops1", "")
	if code != 200 || body["status"] != "PENCOM_APPROVED" || body["benefit_claim_id"] != nil {
		t.Fatalf("claim after failed payout: %d %v", code, body)
	}
}

// TestDeathClaimReadsStaffOnly: death-claim reads expose deceased-member
// data and NOK KYC status, so both list and get are staff-only.
func TestDeathClaimReadsStaffOnly(t *testing.T) {
	f := newPayoutFixture(t)
	if code, _ := f.do("GET", "/v1/death-claims", "member-1", "MEMBER", ""); code != 403 {
		t.Fatalf("member list = %d, want 403", code)
	}
	if code, _ := f.do("GET", "/v1/death-claims", "", "", ""); code != 403 {
		t.Fatalf("anonymous dev list = %d, want 403", code)
	}
	if code, _ := f.reqActor("GET", "/v1/death-claims", "ops1", ""); code != 200 {
		t.Fatalf("staff list = %d, want 200", code)
	}
}

// TestClaimReadMemberScoped: the member-facing claim read requires auth but
// not staff, scoped to the caller's own RSA (subject/actor == rsa_id).
func TestClaimReadMemberScoped(t *testing.T) {
	f := newPayoutFixture(t)
	id := f.submitApprove(int64(money.NGN(100000)))
	// A member whose identity matches the claim RSA may read it.
	if code, _ := f.do("GET", "/v1/claims/"+id, "rsa-1", "MEMBER", ""); code != 200 {
		t.Fatalf("own-RSA member read = %d, want 200", code)
	}
	// A different member may NOT read it (no silent widening).
	if code, _ := f.do("GET", "/v1/claims/"+id, "rsa-2", "MEMBER", ""); code != 403 {
		t.Fatalf("other-RSA member read = %d, want 403", code)
	}
	// Staff can read any claim.
	if code, _ := f.reqActor("GET", "/v1/claims/"+id, "ops1", ""); code != 200 {
		t.Fatalf("staff read = %d, want 200", code)
	}
}

// submitApprove runs Submit → Decide (maker, then checker) with staff
// identities from the dev-bridge headers and returns the claim ID.
func (f *payoutFixture) submitApprove(amountKobo int64) string {
	f.t.Helper()
	code, body := f.reqActor("POST", "/v1/claims", "maker1", fmt.Sprintf(
		`{"rsa_id":"rsa-1","type":"LUMP_SUM","amount_kobo":%d,"balance_kobo":50000000,"age_years":55,"rule_version":"v1"}`, amountKobo))
	if code != 201 {
		f.t.Fatalf("submit: got %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if id == "" {
		f.t.Fatalf("no claim id in %v", body)
	}
	if code, _ := f.reqActor("POST", "/v1/claims/"+id+"/decision", "maker1", `{"approve":true,"reason":"self"}`); code == 200 {
		f.t.Fatal("maker self-approval must be rejected")
	}
	if code, body := f.reqActor("POST", "/v1/claims/"+id+"/decision", "checker1", `{"approve":true,"reason":"ok"}`); code != 200 {
		f.t.Fatalf("decide: got %d %v", code, body)
	}
	return id
}

// TestClaimReadMemberTokenRSAIDs is the Wave-6 regression: STRICT mode
// member tokens whose login resolved an account→RSA linkage (rsa_ids
// claim) may read their OWN claim; members with no mapping (or another
// member's mapping) fail closed with 403; staff read any claim. The dev
// bridge legacy path stays covered by TestClaimReadMemberScoped.
func TestClaimReadMemberTokenRSAIDs(t *testing.T) {
	const secret = "member-rsa-ids-signing-secret-01"
	auth := authn.NewService(secret)
	// The login-time linkage resolver (identity-svc wires the PG-backed
	// resolver in production; here a function): member1 owns rsa-1,
	// member2 owns rsa-2, member3 resolves to nothing (fail closed).
	auth.SetRSAResolver(authn.RSAResolverFunc(func(tenantID, email string) ([]string, error) {
		switch email {
		case "member1@pfa.ng":
			return []string{"rsa-1"}, nil
		case "member2@pfa.ng":
			return []string{"rsa-2"}, nil
		default:
			return nil, nil
		}
	}))
	mkToken := func(email string, roles ...authn.Role) string {
		t.Helper()
		if _, err := auth.CreateAccount("t1", email, "pw-0123456789", roles...); err != nil {
			t.Fatal(err)
		}
		tok, err := auth.Login(email, "pw-0123456789", "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	makerTok := mkToken("maker@pfa.ng", authn.RoleOps)
	checkerTok := mkToken("checker@pfa.ng", authn.RoleOps)
	member1Tok := mkToken("member1@pfa.ng", authn.RoleMember)
	member2Tok := mkToken("member2@pfa.ng", authn.RoleMember)
	member3Tok := mkToken("member3@pfa.ng", authn.RoleMember)

	lg := ledger.New()
	_ = lg.OpenAccount(ledger.Account{ID: "custody-cash", TenantID: "t1", Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"})
	_ = lg.OpenAccount(ledger.Account{ID: benefit.RSAAccount("rsa-1"), TenantID: "t1", Name: "RSA rsa-1", Type: ledger.Liability, Currency: "NGN"})
	if _, err := lg.Post("t1", "seed", "seed", []ledger.Posting{
		{AccountID: "custody-cash", Debit: money.NGN(500000)},
		{AccountID: benefit.RSAAccount("rsa-1"), Credit: money.NGN(500000)},
	}); err != nil {
		t.Fatal(err)
	}
	svc := benefit.NewService()
	svc.AttachLedger(lg)
	// No death-claim flow in this test — PenCas channel left unconfigured.
	srv := httptest.NewServer(secure(auth, false, newMux(svc, audit.NewStore(), lg, death.NewEngine(), nil, nil)))
	defer srv.Close()

	do := func(method, path, tok, body string) (int, map[string]any) {
		t.Helper()
		var rdr *bytes.Buffer
		if body != "" {
			rdr = bytes.NewBufferString(body)
		} else {
			rdr = &bytes.Buffer{}
		}
		req, err := http.NewRequest(method, srv.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-ID", "t1")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}

	// Staff submit + approve a claim against rsa-1 (maker-checker).
	code, body := do("POST", "/v1/claims", makerTok,
		`{"rsa_id":"rsa-1","type":"LUMP_SUM","amount_kobo":5000000,"balance_kobo":40000000,"age_years":55,"rule_version":"v1"}`)
	if code != 201 {
		t.Fatalf("staff submit = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("no claim id: %v", body)
	}
	if code, body = do("POST", "/v1/claims/"+id+"/decision", checkerTok, `{"approve":true,"reason":"ok"}`); code != 200 {
		t.Fatalf("checker decision = %d %v", code, body)
	}

	// Member with the mapped RSA reads their own claim.
	if code, body = do("GET", "/v1/claims/"+id, member1Tok, ""); code != 200 {
		t.Fatalf("mapped member read = %d %v, want 200", code, body)
	}
	// Member mapped to a DIFFERENT RSA is forbidden.
	if code, body = do("GET", "/v1/claims/"+id, member2Tok, ""); code != 403 || body["code"] != "FORBIDDEN" {
		t.Fatalf("other-RSA member read = %d %v, want 403 FORBIDDEN", code, body)
	}
	// Member with NO resolved linkage fails closed.
	if code, body = do("GET", "/v1/claims/"+id, member3Tok, ""); code != 403 || body["code"] != "FORBIDDEN" {
		t.Fatalf("unmapped member read = %d %v, want 403 FORBIDDEN", code, body)
	}
	// Staff still read any claim.
	if code, _ = do("GET", "/v1/claims/"+id, checkerTok, ""); code != 200 {
		t.Fatalf("staff read = %d, want 200", code)
	}
}

// TestDecisionApproverMismatch: a body approver that contradicts the
// verified claims identity is rejected fail-closed (no silent override).
func TestDecisionApproverMismatch(t *testing.T) {
	f := newPayoutFixture(t)
	code, body := f.reqActor("POST", "/v1/claims", "maker1",
		`{"rsa_id":"rsa-1","type":"LUMP_SUM","amount_kobo":10000000,"balance_kobo":50000000,"age_years":55,"rule_version":"v1"}`)
	if code != 201 {
		t.Fatalf("submit: got %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if code, body := f.reqActor("POST", "/v1/claims/"+id+"/decision", "checker1",
		`{"approver":"mallory","approve":true,"reason":"forged"}`); code != 403 || body["code"] != "APPROVER_MISMATCH" {
		t.Fatalf("mismatched approver = %d %v, want 403 APPROVER_MISMATCH", code, body)
	}
	// A matching body approver remains accepted (staff-portal compat).
	if code, body := f.reqActor("POST", "/v1/claims/"+id+"/decision", "checker1",
		`{"approver":"checker1","approve":true,"reason":"ok"}`); code != 200 {
		t.Fatalf("matching approver = %d %v, want 200", code, body)
	}
}

// TestFullPayoutLifecycle: Submit → Decide(maker-checker) → InstructPayment
// (ledger debit asserted, clearing credited, member balance reduced) →
// ConfirmPaid (200, clearing nets zero, PAID).
func TestFullPayoutLifecycle(t *testing.T) {
	f := newPayoutFixture(t)
	id := f.submitApprove(int64(money.NGN(200000)))

	code, body := f.reqActor("POST", "/v1/claims/"+id+"/instruct-payment", "ops1", `{"CustodianRef":"PFC-REF-1"}`)
	if code != 200 {
		t.Fatalf("instruct: got %d %v", code, body)
	}
	if body["ledger_entry_id"] == "" {
		t.Fatalf("instruct must return the ledger entry id: %v", body)
	}
	if got := f.lg.Balance(benefit.RSAAccount("rsa-1")); got != money.NGN(300000) {
		t.Fatalf("member balance after debit = %s, want ₦300,000.00", got.Naira())
	}
	if got := f.lg.Balance(benefit.PayoutClearingAccount); got != money.NGN(200000) {
		t.Fatalf("clearing after instruct = %s, want ₦200,000.00", got.Naira())
	}

	code, body = f.reqActor("POST", "/v1/claims/"+id+"/confirm-paid", "custodian-ops", `{"payment_ref":"PAY-1","evidence":"nip-rtgs-123"}`)
	if code != 200 {
		t.Fatalf("confirm-paid: got %d %v", code, body)
	}
	if body["state"] != "PAID" {
		t.Fatalf("claim state = %v, want PAID", body["state"])
	}
	if body["payment_ref"] != "PAY-1" {
		t.Fatalf("payment ref not recorded: %v", body)
	}
	if got := f.lg.Balance(benefit.PayoutClearingAccount); got != 0 {
		t.Fatalf("clearing must net to zero, got %s", got.Naira())
	}
	if got := f.lg.Balance(benefit.PayoutSettledAccount); got != money.NGN(200000) {
		t.Fatalf("settled = %s, want ₦200,000.00", got.Naira())
	}
}

func TestInstructInsufficientBalance422NoPosting(t *testing.T) {
	f := newPayoutFixture(t)
	id := f.submitApprove(int64(money.NGN(600000))) // member only has ₦500,000

	code, body := f.reqActor("POST", "/v1/claims/"+id+"/instruct-payment", "ops1", `{"CustodianRef":"PFC-REF-1"}`)
	if code != 422 || body["code"] != "INSUFFICIENT_BALANCE" {
		t.Fatalf("want 422 INSUFFICIENT_BALANCE, got %d %v", code, body)
	}
	if n := len(f.lg.Entries()); n != 1 { // only the seed contribution
		t.Fatalf("failed instruct must not post, entries = %d", n)
	}
	// Claim stays APPROVED (fail-closed).
	code, body = f.reqActor("GET", "/v1/claims/"+id, "ops1", "")
	if code != 200 || body["state"] != "APPROVED" {
		t.Fatalf("claim must stay APPROVED, got %d %v", code, body)
	}
}

func TestDoubleInstructIdempotent(t *testing.T) {
	f := newPayoutFixture(t)
	id := f.submitApprove(int64(money.NGN(200000)))

	if code, body := f.reqActor("POST", "/v1/claims/"+id+"/instruct-payment", "ops1", `{"CustodianRef":"PFC-REF-1"}`); code != 200 {
		t.Fatalf("first instruct: got %d %v", code, body)
	}
	if code, body := f.reqActor("POST", "/v1/claims/"+id+"/instruct-payment", "ops1", `{"CustodianRef":"PFC-REF-1"}`); code != 200 {
		t.Fatalf("repeat instruct must succeed idempotently, got %d %v", code, body)
	}
	if n := len(f.lg.Entries()); n != 2 { // seed + single payout entry
		t.Fatalf("double instruct must not double-post, entries = %d", n)
	}
	if got := f.lg.Balance(benefit.RSAAccount("rsa-1")); got != money.NGN(300000) {
		t.Fatalf("member balance = %s, want ₦300,000.00", got.Naira())
	}
}

func TestConfirmBeforeInstruct409(t *testing.T) {
	f := newPayoutFixture(t)
	id := f.submitApprove(int64(money.NGN(200000)))

	code, body := f.reqActor("POST", "/v1/claims/"+id+"/confirm-paid", "custodian-ops", `{"payment_ref":"PAY-1"}`)
	if code != 409 {
		t.Fatalf("confirm before instruct: want 409, got %d %v", code, body)
	}
	if n := len(f.lg.Entries()); n != 1 {
		t.Fatalf("no settlement entry must be posted, entries = %d", n)
	}
}

// TestStrictModeDualControl is the Wave-5 regression test for the
// claims-identity trust model: STRICT mode (no AUTH_DEV_MODE) — forged
// identity headers without a token are 401, staff gates read the verified
// token's roles, and dual control (approver != submitter) is driven by the
// verified claims subject, never by spoofable headers.
func TestStrictModeDualControl(t *testing.T) {
	const secret = "strict-signing-secret-0123456789"
	auth := authn.NewService(secret)
	mkToken := func(email string, roles ...authn.Role) string {
		t.Helper()
		if _, err := auth.CreateAccount("t1", email, "pw-0123456789", roles...); err != nil {
			t.Fatal(err)
		}
		tok, err := auth.Login(email, "pw-0123456789", "", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	makerTok := mkToken("maker@pfa.ng", authn.RoleOps)
	checkerTok := mkToken("checker@pfa.ng", authn.RoleOps)
	memberTok := mkToken("member@pfa.ng", authn.RoleMember)

	lg := ledger.New()
	_ = lg.OpenAccount(ledger.Account{ID: "custody-cash", TenantID: "t1", Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"})
	_ = lg.OpenAccount(ledger.Account{ID: benefit.RSAAccount("rsa-1"), TenantID: "t1", Name: "RSA rsa-1", Type: ledger.Liability, Currency: "NGN"})
	if _, err := lg.Post("t1", "seed", "seed", []ledger.Posting{
		{AccountID: "custody-cash", Debit: money.NGN(500000)},
		{AccountID: benefit.RSAAccount("rsa-1"), Credit: money.NGN(500000)},
	}); err != nil {
		t.Fatal(err)
	}
	svc := benefit.NewService()
	svc.AttachLedger(lg)
	// Fake PenCas channel so the Wave-8 PenCom stage can be walked end to
	// end in strict mode.
	srv := httptest.NewServer(secure(auth, false, newMux(svc, audit.NewStore(), lg, death.NewEngine(), fakePenCas(t), nil)))
	defer srv.Close()

	doTok := func(method, path, tok, body string, headers ...string) (int, map[string]any) {
		t.Helper()
		var rdr *bytes.Buffer
		if body != "" {
			rdr = bytes.NewBufferString(body)
		} else {
			rdr = &bytes.Buffer{}
		}
		req, err := http.NewRequest(method, srv.URL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-ID", "t1")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}

	// Health probes stay public in strict mode.
	if code, _ := doTok("GET", "/healthz", "", ""); code != 200 {
		t.Fatalf("healthz = %d, want 200 (public)", code)
	}
	// No token -> 401 UNAUTHORIZED, even with forged identity headers
	// (the old trust model would have accepted X-Actor alone).
	if code, body := doTok("POST", "/v1/death-claims", "",
		`{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"WILL_PROBATE"}`,
		"X-Actor", "mallory", "X-Actor-Role", "ADMIN"); code != 401 || body["code"] != "UNAUTHORIZED" {
		t.Fatalf("forged headers without token = %d %v, want 401 UNAUTHORIZED", code, body)
	}
	// Bogus token -> 401.
	if code, _ := doTok("GET", "/v1/claims/anything", "e2e-bogus-token", ""); code != 401 {
		t.Fatalf("bogus token = %d, want 401", code)
	}
	// MEMBER role is not staff: mutating routes -> 403 STAFF_REQUIRED.
	if code, body := doTok("POST", "/v1/death-claims", memberTok,
		`{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"WILL_PROBATE"}`); code != 403 || body["code"] != "STAFF_REQUIRED" {
		t.Fatalf("member death submit = %d %v, want 403 STAFF_REQUIRED", code, body)
	}
	if code, body := doTok("POST", "/v1/claims", memberTok,
		`{"rsa_id":"rsa-1","type":"LUMP_SUM","amount_kobo":1000,"balance_kobo":50000000,"age_years":55,"rule_version":"v1"}`); code != 403 || body["code"] != "STAFF_REQUIRED" {
		t.Fatalf("member claim submit = %d %v, want 403 STAFF_REQUIRED", code, body)
	}
	// Death-claim dual control via VERIFIED claims: the token subject is
	// the maker/checker identity (not the email in this strict fixture —
	// Subject is the account ID, consistent across submit and approve).
	code, body := doTok("POST", "/v1/death-claims", makerTok,
		`{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"WILL_PROBATE","amount_kobo":10000000}`)
	if code != 201 {
		t.Fatalf("maker submit = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if submittedBy, _ := body["submitted_by"].(string); submittedBy == "" {
		t.Fatalf("submitted_by must carry the verified claims identity, got %v", body)
	}
	if code, body := doTok("POST", "/v1/death-claims/"+id+"/verify-docs", checkerTok, `{"nok_kyc_passed":true}`); code != 200 {
		t.Fatalf("verify-docs = %d %v", code, body)
	}
	// The submitter's own token cannot approve (maker-checker).
	if code, body := doTok("POST", "/v1/death-claims/"+id+"/approve", makerTok, `{}`); code != 403 || body["code"] != "MAKER_CHECKER" {
		t.Fatalf("self-approve = %d %v, want 403 MAKER_CHECKER", code, body)
	}
	// A different staff token approves internally — but the Wave-8 PenCom
	// stage (G4, PRA s.8(2)) blocks the payout until PenCom's decision is
	// recorded by a THIRD staff identity (dual control).
	code, body = doTok("POST", "/v1/death-claims/"+id+"/approve", checkerTok, `{"custodian_ref":"PFC-STRICT"}`)
	if code != 200 {
		t.Fatalf("checker approve = %d %v", code, body)
	}
	if got := lg.Balance(benefit.PayoutClearingAccount); got != 0 {
		t.Fatalf("payout must be blocked before PenCom approval, clearing = %s", got.Naira())
	}
	if code, body := doTok("POST", "/v1/death-claims/"+id+"/pencom-submit", checkerTok, `{}`); code != 200 {
		t.Fatalf("pencom-submit = %d %v", code, body)
	}
	// The internal approver cannot record the PenCom decision.
	if code, body := doTok("POST", "/v1/death-claims/"+id+"/pencom-decision", checkerTok,
		`{"pencom_ref":"PENCOM-STRICT-1","approved":true}`); code != 403 || body["code"] != "PENCOM_DUAL_CONTROL" {
		t.Fatalf("pencom-decision by internal approver = %d %v, want 403 PENCOM_DUAL_CONTROL", code, body)
	}
	// A third staff identity records PenCom's approval — payout executes.
	code, body = doTok("POST", "/v1/death-claims/"+id+"/pencom-decision", makerTok,
		`{"pencom_ref":"PENCOM-STRICT-1","approved":true,"custodian_ref":"PFC-STRICT"}`)
	if code != 200 {
		t.Fatalf("pencom-decision = %d %v", code, body)
	}
	if got := lg.Balance(benefit.PayoutClearingAccount); got != money.NGN(100000) {
		t.Fatalf("clearing = %s, want ₦100,000.00", got.Naira())
	}

	// Benefit-claim dual control via verified claims: decision approver is
	// the token subject; the submitter cannot decide their own claim.
	code, body = doTok("POST", "/v1/claims", makerTok,
		`{"rsa_id":"rsa-1","type":"LUMP_SUM","amount_kobo":5000000,"balance_kobo":40000000,"age_years":55,"rule_version":"v1"}`)
	if code != 201 {
		t.Fatalf("maker claim submit = %d %v", code, body)
	}
	bid, _ := body["id"].(string)
	if code, _ := doTok("POST", "/v1/claims/"+bid+"/decision", makerTok, `{"approve":true,"reason":"self"}`); code == 200 {
		t.Fatal("maker self-decision must be rejected (maker-checker)")
	}
	if code, body := doTok("POST", "/v1/claims/"+bid+"/decision", checkerTok, `{"approve":true,"reason":"ok"}`); code != 200 {
		t.Fatalf("checker decision = %d %v", code, body)
	}
}

// TestGeneralClaimEnBlocPenComGate covers the Wave-9 G4 follow-up over
// HTTP: a GENERAL benefit claim whose payout would exhaust the RSA
// (en-bloc per the shared s.8(2) detector) is blocked at instruct-payment
// with 409 PENCOM_APPROVAL_REQUIRED until a staff-recorded PenCom decision
// (dual-controlled, recorder != internal approver) clears the gate.
// Non-en-bloc claims flow unchanged (covered by TestFullPayoutLifecycle).
func TestGeneralClaimEnBlocPenComGate(t *testing.T) {
	f := newPayoutFixture(t)
	// Claim amount == the seeded RSA balance (NGN 500,000): en-bloc.
	id := f.submitApprove(int64(money.NGN(500000)))

	// Instruct-payment is BLOCKED fail-closed; nothing posts.
	code, body := f.reqActor("POST", "/v1/claims/"+id+"/instruct-payment", "ops1", `{"CustodianRef":"PFC-REF-1"}`)
	if code != 409 || body["code"] != "PENCOM_APPROVAL_REQUIRED" {
		t.Fatalf("en-bloc instruct = %d %v, want 409 PENCOM_APPROVAL_REQUIRED", code, body)
	}
	if n := len(f.lg.Entries()); n != 1 { // only the seed contribution
		t.Fatalf("blocked en-bloc payout must not post, entries = %d", n)
	}
	code, body = f.reqActor("GET", "/v1/claims/"+id, "ops1", "")
	if code != 200 || body["state"] != "APPROVED" || body["pencom_required"] != true {
		t.Fatalf("blocked claim must stay APPROVED + pencom_required: %d %v", code, body)
	}

	// PenCom decision before any gate detection on a DIFFERENT (non-en-bloc)
	// claim is fine state-machine-wise, but dual control applies on ours.
	// The internal approver (checker1) may NOT record the decision.
	if code, body = f.reqActor("POST", "/v1/claims/"+id+"/pencom-decision", "checker1",
		`{"pencom_ref":"PENCOM-2026-1001","approved":true}`); code != 403 || body["code"] != "PENCOM_DUAL_CONTROL" {
		t.Fatalf("pencom-decision by internal approver = %d %v, want 403 PENCOM_DUAL_CONTROL", code, body)
	}
	// The reference is mandatory.
	if code, _ = f.reqActor("POST", "/v1/claims/"+id+"/pencom-decision", "ops2",
		`{"approved":true}`); code != 400 {
		t.Fatalf("pencom-decision without ref = %d, want 400", code)
	}
	// A third staff identity records PenCom's approval.
	code, body = f.reqActor("POST", "/v1/claims/"+id+"/pencom-decision", "ops2",
		`{"pencom_ref":"PENCOM-2026-1001","approved":true,"decided_at":"2026-12-20T09:00:00Z"}`)
	if code != 200 {
		t.Fatalf("pencom-decision = %d %v", code, body)
	}
	claim, _ := body["claim"].(map[string]any)
	if got, _ := claim["pencom_ref"].(string); got != "PENCOM-2026-1001" {
		t.Fatalf("pencom ref not recorded: %v", body)
	}
	if got, _ := claim["pencom_recorded_by"].(string); got != "ops2" {
		t.Fatalf("pencom recorder not attributed: %v", body)
	}

	// The gate is open: the en-bloc payout posts and exhausts the RSA.
	code, body = f.reqActor("POST", "/v1/claims/"+id+"/instruct-payment", "ops1", `{"CustodianRef":"PFC-REF-1"}`)
	if code != 200 {
		t.Fatalf("instruct after PenCom approval = %d %v", code, body)
	}
	if got := f.lg.Balance(benefit.RSAAccount("rsa-1")); got != 0 {
		t.Fatalf("en-bloc payout must exhaust the RSA, got %s", got.Naira())
	}
	if got := f.lg.Balance(benefit.PayoutClearingAccount); got != money.NGN(500000) {
		t.Fatalf("clearing = %s, want ₦500,000.00", got.Naira())
	}
	// Settlement nets the clearing account to zero like any payout.
	code, body = f.reqActor("POST", "/v1/claims/"+id+"/confirm-paid", "custodian-ops", `{"payment_ref":"PAY-EB1"}`)
	if code != 200 {
		t.Fatalf("confirm-paid = %d %v", code, body)
	}
	if got := f.lg.Balance(benefit.PayoutClearingAccount); got != 0 {
		t.Fatalf("clearing must net to zero, got %s", got.Naira())
	}
}

// TestGeneralClaimEnBlocPenComRejected: a PenCom rejection on an en-bloc
// general claim is terminal — the claim is REJECTED and never pays out.
func TestGeneralClaimEnBlocPenComRejected(t *testing.T) {
	f := newPayoutFixture(t)
	id := f.submitApprove(int64(money.NGN(500000)))
	if code, _ := f.reqActor("POST", "/v1/claims/"+id+"/instruct-payment", "ops1", `{}`); code != 409 {
		t.Fatalf("en-bloc instruct must block, got %d", code)
	}
	code, body := f.reqActor("POST", "/v1/claims/"+id+"/pencom-decision", "ops2",
		`{"pencom_ref":"PENCOM-2026-1002","approved":false}`)
	if code != 200 {
		t.Fatalf("pencom-decision = %d %v", code, body)
	}
	claim, _ := body["claim"].(map[string]any)
	if got, _ := claim["state"].(string); got != "REJECTED" {
		t.Fatalf("PenCom rejection must reject the claim: %v", body)
	}
	if code, _ = f.reqActor("POST", "/v1/claims/"+id+"/instruct-payment", "ops1", `{}`); code != 409 {
		t.Fatalf("rejected claim must never pay out, got %d", code)
	}
	if n := len(f.lg.Entries()); n != 1 { // only the seed contribution
		t.Fatalf("rejected claim must not post, entries = %d", n)
	}
}
