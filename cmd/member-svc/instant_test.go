package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/vendors"
)

// fakeRail stubs the vendor seam — no network in handler tests.
type fakeRail struct {
	name  string
	calls int
	resp  vendors.RailResponse
	err   error
}

func (f *fakeRail) Name() string { return f.name }
func (f *fakeRail) Initiate(_ context.Context, req vendors.RailRequest) (vendors.RailResponse, error) {
	f.calls++
	r := f.resp
	r.Reference = req.Reference
	return r, f.err
}

// stubRails installs fake rails and restores the env-backed resolver.
func stubRails(t *testing.T, rails map[string]vendors.Rail) {
	t.Helper()
	prevRails, prevStore := instantRails, instantTopups
	instantRails = func() map[string]vendors.Rail { return rails }
	instantTopups = contribution.NewInstantStore()
	t.Cleanup(func() { instantRails, instantTopups = prevRails, prevStore })
}

type instantBody struct {
	Reference        string `json:"reference"`
	Rail             string `json:"rail"`
	AuthorizationURL string `json:"authorization_url"`
	USSDCode         string `json:"ussd_code"`
	NIPInstruction   *struct {
		AccountNumber string `json:"account_number"`
		SessionID     string `json:"session_id"`
	} `json:"nip_instruction"`
	Status         string `json:"status"`
	EFCCReportable bool   `json:"efcc_reportable"`
	Duplicate      bool   `json:"duplicate"`
}

func decodeInstant(t *testing.T, rrBody []byte) instantBody {
	t.Helper()
	var out instantBody
	if err := json.Unmarshal(rrBody, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestInstantTopupRails(t *testing.T) {
	paystack := &fakeRail{name: "paystack", resp: vendors.RailResponse{AuthorizationURL: "https://checkout.paystack.com/x"}}
	opay := &fakeRail{name: "opay", resp: vendors.RailResponse{USSDCode: "*737*50*1#"}}
	nip := &fakeRail{name: "nip", resp: vendors.RailResponse{NIP: &vendors.NIPInstruction{AccountNumber: "0123456789", SessionID: "123"}}}
	stubRails(t, map[string]vendors.Rail{"paystack": paystack, "opay": opay, "nip": nip})
	h := newTestDeps().handler()
	memberID := onboardMemberC(t, h,
		`{"full_name":"Inst Ant","dob":"1992-01-01","nin":"12345678907","phone":"+2348000000006"}`)
	self := map[string]string{"X-Actor": memberID}
	post := func(body string, hdr map[string]string) (int, instantBody) {
		rr := doHdr(t, h, http.MethodPost, "/api/v1/contributions/instant", "t1", body, hdr)
		return rr.Code, decodeInstant(t, rr.Body.Bytes())
	}

	// Self paystack → authorization_url, PENDING.
	code, out := post(`{"member_id":"`+memberID+`","amount_kobo":250000,"rail":"paystack"}`, self)
	if code != 201 || out.Reference == "" || out.AuthorizationURL == "" || out.Status != "PENDING" || out.EFCCReportable {
		t.Fatalf("paystack: code=%d out=%+v", code, out)
	}
	// Staff opay → ussd_code.
	code, out = post(`{"member_id":"`+memberID+`","amount_kobo":100000,"rail":"opay"}`, staffHdr)
	if code != 201 || out.USSDCode == "" {
		t.Fatalf("opay: code=%d out=%+v", code, out)
	}
	// Self NIP → instruction.
	code, out = post(`{"member_id":"`+memberID+`","amount_kobo":50000,"rail":"nip"}`, self)
	if code != 201 || out.NIPInstruction == nil || out.NIPInstruction.AccountNumber != "0123456789" {
		t.Fatalf("nip: code=%d out=%+v", code, out)
	}
	// Another member → 403.
	code, _ = post(`{"member_id":"`+memberID+`","amount_kobo":1000,"rail":"paystack"}`,
		map[string]string{"X-Actor": "mallory"})
	if code != 403 {
		t.Fatalf("other-member code = %d, want 403", code)
	}
}

func TestInstantTopupIdempotency(t *testing.T) {
	paystack := &fakeRail{name: "paystack", resp: vendors.RailResponse{AuthorizationURL: "https://checkout.paystack.com/x"}}
	stubRails(t, map[string]vendors.Rail{"paystack": paystack})
	h := newTestDeps().handler()
	memberID := onboardMemberC(t, h,
		`{"full_name":"Idem Potent","dob":"1992-01-01","nin":"12345678908","phone":"+2348000000007"}`)
	self := map[string]string{"X-Actor": memberID}
	body := `{"member_id":"` + memberID + `","amount_kobo":250000,"rail":"paystack","idempotency_key":"key-1"}`

	first := doHdr(t, h, http.MethodPost, "/api/v1/contributions/instant", "t1", body, self)
	second := doHdr(t, h, http.MethodPost, "/api/v1/contributions/instant", "t1", body, self)
	if first.Code != 201 || second.Code != 200 {
		t.Fatalf("codes = %d, %d", first.Code, second.Code)
	}
	a, b := decodeInstant(t, first.Body.Bytes()), decodeInstant(t, second.Body.Bytes())
	if a.Reference == "" || a.Reference != b.Reference {
		t.Fatalf("same key must return the same reference: %q vs %q", a.Reference, b.Reference)
	}
	if !b.Duplicate {
		t.Fatal("replay must be flagged duplicate")
	}
	if paystack.calls != 1 {
		t.Fatalf("rail called %d times, want 1", paystack.calls)
	}
}

func TestInstantTopupCapsAndFailures(t *testing.T) {
	paystack := &fakeRail{name: "paystack", resp: vendors.RailResponse{AuthorizationURL: "https://checkout.paystack.com/x"}}
	stubRails(t, map[string]vendors.Rail{"paystack": paystack})
	h := newTestDeps().handler()
	memberID := onboardMemberC(t, h,
		`{"full_name":"Cap Test","dob":"1992-01-01","nin":"12345678909","phone":"+2348000000008"}`)
	self := map[string]string{"X-Actor": memberID}
	post := func(body string) int {
		return doHdr(t, h, http.MethodPost, "/api/v1/contributions/instant", "t1", body, self).Code
	}

	// Exactly ₦5,000,000 is allowed and flagged EFCC-reportable.
	rr := doHdr(t, h, http.MethodPost, "/api/v1/contributions/instant", "t1",
		`{"member_id":"`+memberID+`","amount_kobo":500000000,"rail":"paystack"}`, self)
	if rr.Code != 201 {
		t.Fatalf("5m status = %d (%s)", rr.Code, rr.Body.String())
	}
	if out := decodeInstant(t, rr.Body.Bytes()); !out.EFCCReportable {
		t.Fatal("₦5m lodgment must be efcc_reportable")
	}
	// Over the cap → 422.
	if code := post(`{"member_id":"` + memberID + `","amount_kobo":500000001,"rail":"paystack"}`); code != 422 {
		t.Fatalf("over-cap code = %d, want 422", code)
	}
	// Zero amount → 400.
	if code := post(`{"member_id":"` + memberID + `","amount_kobo":0,"rail":"paystack"}`); code != 400 {
		t.Fatalf("zero code = %d, want 400", code)
	}
	// Unknown rail name → 400.
	if code := post(`{"member_id":"` + memberID + `","amount_kobo":1000,"rail":"western-union"}`); code != 400 {
		t.Fatalf("bad rail code = %d, want 400", code)
	}
	// Known but unconfigured rail → 503 RAIL_UNCONFIGURED.
	if code := post(`{"member_id":"` + memberID + `","amount_kobo":1000,"rail":"nip"}`); code != 503 {
		t.Fatalf("unconfigured rail code = %d, want 503", code)
	}
	// Rail upstream failure → 502.
	broken := &fakeRail{name: "paystack", err: errors.New("dial fail")}
	instantRails = func() map[string]vendors.Rail { return map[string]vendors.Rail{"paystack": broken} }
	if code := post(`{"member_id":"` + memberID + `","amount_kobo":1000,"rail":"paystack"}`); code != 502 {
		t.Fatalf("rail error code = %d, want 502", code)
	}
}

// TestInstantTopupDeviceCapture covers the Wave 26 OPTIONAL device
// capture (ML-A5-H9 §6): the X-Device-ID header wins over the body
// field, the id lands on the stored top-up (the write-through anchor),
// and a missing id is fail-open (never an error, no device recorded).
func TestInstantTopupDeviceCapture(t *testing.T) {
	paystack := &fakeRail{name: "paystack", resp: vendors.RailResponse{AuthorizationURL: "https://checkout.paystack.com/x"}}
	stubRails(t, map[string]vendors.Rail{"paystack": paystack})
	h := newTestDeps().handler()
	memberID := onboardMemberC(t, h,
		`{"full_name":"Dev Capture","dob":"1992-01-01","nin":"12345678910","phone":"+2348000000009"}`)
	self := map[string]string{"X-Actor": memberID}

	// Header wins over the body field.
	hdr := map[string]string{"X-Actor": memberID, "X-Device-ID": "dev-hdr-1"}
	rr := doHdr(t, h, http.MethodPost, "/api/v1/contributions/instant", "t1",
		`{"member_id":"`+memberID+`","amount_kobo":100000,"rail":"paystack","device_id":"dev-body-1"}`, hdr)
	if rr.Code != 201 {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	topup, ok := instantTopups.ByReference(decodeInstant(t, rr.Body.Bytes()).Reference)
	if !ok || topup.DeviceID != "dev-hdr-1" {
		t.Fatalf("header capture = %+v, %v", topup, ok)
	}

	// Body field alone is captured too.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/contributions/instant", "t1",
		`{"member_id":"`+memberID+`","amount_kobo":200000,"rail":"paystack","device_id":"dev-body-2"}`, self)
	if rr.Code != 201 {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	topup, ok = instantTopups.ByReference(decodeInstant(t, rr.Body.Bytes()).Reference)
	if !ok || topup.DeviceID != "dev-body-2" {
		t.Fatalf("body capture = %+v, %v", topup, ok)
	}

	// Fail-open: no device id is never an error and records ''.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/contributions/instant", "t1",
		`{"member_id":"`+memberID+`","amount_kobo":300000,"rail":"paystack"}`, self)
	if rr.Code != 201 {
		t.Fatalf("fail-open status = %d (%s)", rr.Code, rr.Body.String())
	}
	topup, ok = instantTopups.ByReference(decodeInstant(t, rr.Body.Bytes()).Reference)
	if !ok || topup.DeviceID != "" {
		t.Fatalf("device-less top-up = %+v, %v", topup, ok)
	}
}
