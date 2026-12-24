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
	srv := httptest.NewServer(appx.TenantMiddleware(newMux(svc, audit.NewStore(), ledger.New())))
	t.Cleanup(srv.Close)
	return &payoutFixture{t: t, srv: srv, lg: lg}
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
