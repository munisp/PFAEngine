package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/fcy"
	"github.com/munisp/pfaengine/internal/legacy"
	"github.com/munisp/pfaengine/internal/money"
)

type oneViewBody struct {
	RSA struct {
		BalanceKobo int64  `json:"balance_kobo"`
		FundID      string `json:"fund_id"`
		FundName    string `json:"fund_name"`
	} `json:"rsa"`
	FCY *struct {
		BalanceCents int64  `json:"balance_cents"`
		Currency     string `json:"currency"`
	} `json:"fcy"`
	Legacy []struct {
		Scheme          string `json:"scheme"`
		EntitlementKobo int64  `json:"entitlement_kobo"`
		Note            string `json:"note"`
	} `json:"legacy"`
	NSITFCreditKobo int64  `json:"nsitf_credit_kobo"`
	TotalKobo       int64  `json:"total_kobo"`
	TotalNote       string `json:"total_note"`
}

func TestRetirementViewScopingAndDefaults(t *testing.T) {
	legacyViews = legacy.NewViewStore() // isolate the read model
	h := newTestDeps().handler()
	memberID := onboardMemberC(t, h,
		`{"full_name":"One View","dob":"1985-03-10","nin":"12345678905","phone":"+2348000000004"}`)
	path := "/api/v1/members/" + memberID + "/retirement-view"

	// Another member is refused; staff and self pass.
	if rr := doHdr(t, h, http.MethodGet, path, "t1", "", map[string]string{"X-Actor": "mallory"}); rr.Code != 403 {
		t.Fatalf("other-member status = %d, want 403", rr.Code)
	}
	for name, hdr := range map[string]map[string]string{
		"staff": staffHdr,
		"self":  {"X-Actor": memberID},
	} {
		rr := doHdr(t, h, http.MethodGet, path, "t1", "", hdr)
		if rr.Code != 200 {
			t.Fatalf("%s status = %d (%s)", name, rr.Code, rr.Body.String())
		}
		var out oneViewBody
		if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		// Fresh member: zero RSA, no FCY account, empty legacy, zero total.
		if out.RSA.BalanceKobo != 0 || out.FCY != nil || len(out.Legacy) != 0 ||
			out.NSITFCreditKobo != 0 || out.TotalKobo != 0 {
			t.Fatalf("%s view = %+v", name, out)
		}
		if out.TotalNote == "" {
			t.Fatal("total_note must explain the FCY exclusion")
		}
	}
	// Unknown member → 404.
	if rr := doHdr(t, h, http.MethodGet, "/api/v1/members/nope/retirement-view", "t1", "", staffHdr); rr.Code != 404 {
		t.Fatalf("unknown status = %d, want 404", rr.Code)
	}
}

func TestRetirementViewComposition(t *testing.T) {
	legacyViews = legacy.NewViewStore()
	d := newTestDeps()
	d.fcy = fcy.NewEngine()
	h := d.handler()
	memberID := onboardMemberC(t, h,
		`{"full_name":"Rich View","dob":"1985-03-10","nin":"12345678906","phone":"+2348000000005"}`)
	base := "/api/v1/members/" + memberID

	// Fund VII account with $12,345.67 (60/40 split → total 1,234,567¢).
	rr := doHdr(t, h, http.MethodPost, base+"/fcy/account", "t1", `{}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("fcy open status = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = doHdr(t, h, http.MethodPost, base+"/fcy/contributions", "t1",
		`{"amount_cents":1234567,"tx_id":"tx-ov-1"}`, staffHdr)
	if rr.Code != 201 {
		t.Fatalf("fcy contribute status = %d (%s)", rr.Code, rr.Body.String())
	}

	// Legacy read model: an AES entitlement + a pre-2004 NSITF credit.
	legacyViews.Put(legacy.Entitlement{MemberID: memberID, Scheme: legacy.AES,
		Amount: money.NGN(250000), Note: "AES balance confirmed by custodian"})
	ns, err := legacy.NewNSITFCredit(memberID, money.NGN(12000), time.Date(2004, 5, 31, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	legacyViews.CreditNSITF(ns)

	rr = doHdr(t, h, http.MethodGet, base+"/retirement-view", "t1", "", map[string]string{"X-Actor": memberID})
	if rr.Code != 200 {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out oneViewBody
	if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.FCY == nil || out.FCY.BalanceCents != 1234567 || out.FCY.Currency != "USD" {
		t.Fatalf("fcy = %+v", out.FCY)
	}
	if len(out.Legacy) != 1 || out.Legacy[0].Scheme != "AES" || out.Legacy[0].EntitlementKobo != 25000000 {
		t.Fatalf("legacy = %+v", out.Legacy)
	}
	if out.NSITFCreditKobo != 1200000 {
		t.Fatalf("nsitf = %d, want 1200000", out.NSITFCreditKobo)
	}
	// total = naira only: RSA(0) + AES(₦250,000) + NSITF(₦12,000); the
	// USD balance is NEVER converted in.
	if out.TotalKobo != 26200000 {
		t.Fatalf("total = %d, want 26200000 (FCY excluded)", out.TotalKobo)
	}
	if out.RSA.FundName == "" {
		t.Fatal("fund_name must always be present")
	}
}
