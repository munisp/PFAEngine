package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/benefit"
	"github.com/munisp/pfaengine/internal/death"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

type payoutFixture struct {
	t   *testing.T
	srv *httptest.Server
	lg  *ledger.Ledger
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
	// authority; DATABASE_URL attaches the Postgres repo in main()).
	srv := httptest.NewServer(appx.TenantMiddleware(newMux(svc, audit.NewStore(), lg, death.NewEngine())))
	t.Cleanup(srv.Close)
	return &payoutFixture{t: t, srv: srv, lg: lg}
}

// reqActor is req plus a staff identity header.
func (f *payoutFixture) reqActor(method, path, actor, body string) (int, map[string]any) {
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
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// TestDeathClaimPayoutLifecycle drives FR-512/BR-20 over HTTP: submit ->
// docs+NOK KYC verify -> maker-checker approve -> the deceased member's RSA
// is debited via the standard payout clearing path.
func TestDeathClaimPayoutLifecycle(t *testing.T) {
	f := newPayoutFixture(t)

	// Staff gate: no identity header.
	if code, _ := f.reqActor("POST", "/v1/death-claims", "", `{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"WILL_PROBATE"}`); code != 403 {
		t.Fatalf("ungated submit = %d, want 403", code)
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
	// Approval before docs verification is blocked.
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker1", `{}`); code != 422 {
		t.Fatalf("approve before docs = %d, want 422", code)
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
	// Maker-checker: submitter cannot approve.
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "maker1", `{}`); code != 403 {
		t.Fatalf("self-approve = %d, want 403", code)
	}
	// Approve: payout instructed, RSA debited, clearing credited.
	code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker1", `{"custodian_ref":"PFC-D1"}`)
	if code != 200 {
		t.Fatalf("approve = %d %v", code, body)
	}
	if got := f.lg.Balance(benefit.RSAAccount("rsa-1")); got != money.NGN(300000) {
		t.Fatalf("deceased RSA balance = %s, want ₦300,000.00", got.Naira())
	}
	if got := f.lg.Balance(benefit.PayoutClearingAccount); got != money.NGN(200000) {
		t.Fatalf("clearing = %s, want ₦200,000.00", got.Naira())
	}
	payout, _ := body["payout"].(map[string]any)
	bid, _ := payout["benefit_claim_id"].(string)
	if bid == "" {
		t.Fatalf("no benefit claim id: %v", body)
	}
	// Re-approval of a paid-out claim is rejected.
	if code, _ := f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker2", `{}`); code != 409 {
		t.Fatalf("re-approve = %d, want 409", code)
	}
	// Custodian settles the death payout like any other claim.
	code, body = f.post("/v1/claims/"+bid+"/confirm-paid", `{"payment_ref":"PAY-D1"}`)
	if code != 200 {
		t.Fatalf("confirm-paid = %d %v", code, body)
	}
	if got := f.lg.Balance(benefit.PayoutClearingAccount); got != 0 {
		t.Fatalf("clearing must net to zero, got %s", got.Naira())
	}
}

// TestDeathClaimFullBalanceDefault: amount_kobo 0 pays out the full RSA
// balance at approval time.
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
	if got := f.lg.Balance(benefit.RSAAccount("rsa-1")); got != 0 {
		t.Fatalf("deceased RSA = %s, want zero after full payout", got.Naira())
	}
}

// TestDeathClaimInsufficientBalance: approval stands but the payout fails
// fail-closed when the RSA cannot cover the amount.
func TestDeathClaimInsufficientBalance(t *testing.T) {
	f := newPayoutFixture(t)
	code, body := f.reqActor("POST", "/v1/death-claims", "maker1",
		`{"rsa_id":"rsa-1","deceased_name":"Late Member","doc_type":"WILL_PROBATE","amount_kobo":60000000}`)
	if code != 201 {
		t.Fatalf("submit = %d %v", code, body)
	}
	id, _ := body["id"].(string)
	_, _ = f.reqActor("POST", "/v1/death-claims/"+id+"/verify-docs", "ops1", `{"nok_kyc_passed":true}`)
	code, body = f.reqActor("POST", "/v1/death-claims/"+id+"/approve", "checker1", `{}`)
	if code != 422 || body["code"] != "INSUFFICIENT_BALANCE" {
		t.Fatalf("approve = %d %v, want 422 INSUFFICIENT_BALANCE", code, body)
	}
	if n := len(f.lg.Entries()); n != 1 { // only the seed contribution
		t.Fatalf("failed payout must not post, entries = %d", n)
	}
	// The claim stays APPROVED and un-paid-out.
	code, body = f.reqActor("GET", "/v1/death-claims/"+id, "", "")
	if code != 200 || body["status"] != "APPROVED" || body["benefit_claim_id"] != nil {
		t.Fatalf("claim after failed payout: %d %v", code, body)
	}
}

func (f *payoutFixture) req(method, path, body string) (int, map[string]any) {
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
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func (f *payoutFixture) post(path, body string) (int, map[string]any) {
	return f.req("POST", path, body)
}

func (f *payoutFixture) get(path string) (int, map[string]any) {
	return f.req("GET", path, "")
}

// submitApprove runs Submit → Decide (maker, then checker) and returns the claim ID.
func (f *payoutFixture) submitApprove(amountKobo int64) string {
	f.t.Helper()
	code, body := f.post("/v1/claims", fmt.Sprintf(
		`{"rsa_id":"rsa-1","type":"LUMP_SUM","amount_kobo":%d,"balance_kobo":50000000,"age_years":55,"rule_version":"v1","actor":"maker1"}`, amountKobo))
	if code != 201 {
		f.t.Fatalf("submit: got %d %v", code, body)
	}
	id, _ := body["id"].(string)
	if id == "" {
		f.t.Fatalf("no claim id in %v", body)
	}
	if code, _ := f.post("/v1/claims/"+id+"/decision", `{"approver":"maker1","approve":true,"reason":"self"}`); code == 200 {
		f.t.Fatal("maker self-approval must be rejected")
	}
	if code, body := f.post("/v1/claims/"+id+"/decision", `{"approver":"checker1","approve":true,"reason":"ok"}`); code != 200 {
		f.t.Fatalf("decide: got %d %v", code, body)
	}
	return id
}

// TestFullPayoutLifecycle: Submit → Decide(maker-checker) → InstructPayment
// (ledger debit asserted, clearing credited, member balance reduced) →
// ConfirmPaid (200, clearing nets zero, PAID).
func TestFullPayoutLifecycle(t *testing.T) {
	f := newPayoutFixture(t)
	id := f.submitApprove(int64(money.NGN(200000)))

	code, body := f.post("/v1/claims/"+id+"/instruct-payment", `{"CustodianRef":"PFC-REF-1"}`)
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

	code, body = f.post("/v1/claims/"+id+"/confirm-paid", `{"payment_ref":"PAY-1","evidence":"nip-rtgs-123"}`)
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

	code, body := f.post("/v1/claims/"+id+"/instruct-payment", `{"CustodianRef":"PFC-REF-1"}`)
	if code != 422 || body["code"] != "INSUFFICIENT_BALANCE" {
		t.Fatalf("want 422 INSUFFICIENT_BALANCE, got %d %v", code, body)
	}
	if n := len(f.lg.Entries()); n != 1 { // only the seed contribution
		t.Fatalf("failed instruct must not post, entries = %d", n)
	}
	// Claim stays APPROVED (fail-closed).
	code, body = f.get("/v1/claims/" + id)
	if code != 200 || body["state"] != "APPROVED" {
		t.Fatalf("claim must stay APPROVED, got %d %v", code, body)
	}
}

func TestDoubleInstructIdempotent(t *testing.T) {
	f := newPayoutFixture(t)
	id := f.submitApprove(int64(money.NGN(200000)))

	if code, body := f.post("/v1/claims/"+id+"/instruct-payment", `{"CustodianRef":"PFC-REF-1"}`); code != 200 {
		t.Fatalf("first instruct: got %d %v", code, body)
	}
	if code, body := f.post("/v1/claims/"+id+"/instruct-payment", `{"CustodianRef":"PFC-REF-1"}`); code != 200 {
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

	code, body := f.post("/v1/claims/"+id+"/confirm-paid", `{"payment_ref":"PAY-1"}`)
	if code != 409 {
		t.Fatalf("confirm before instruct: want 409, got %d %v", code, body)
	}
	if n := len(f.lg.Entries()); n != 1 {
		t.Fatalf("no settlement entry must be posted, entries = %d", n)
	}
}
