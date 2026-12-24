package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/munisp/pfaengine/internal/legacy"
)

// resetLegacyReadModel isolates the ingestion store + read model and
// restores them afterwards.
func resetLegacyReadModel(t *testing.T) {
	t.Helper()
	prevViews, prevIngester := legacyViews, legacyIngester
	legacyViews = legacy.NewViewStore()
	legacyIngester = legacy.NewIngester(legacyViews)
	t.Cleanup(func() { legacyViews, legacyIngester = prevViews, prevIngester })
}

func ingestRowsBody() string {
	return `{"rows":[` +
		`{"source_ref":"AES-2024-0001","member_id":"%s","kind":"entitlement","scheme":"AES","amount_kobo":25000000,"note":"AES balance confirmed by custodian 2024-12"},` +
		`{"source_ref":"NSITF-2004-0001","member_id":"%s","kind":"nsitf_credit","amount_kobo":1200000,"period_end":"2004-05-31"}` +
		`]}`
}

func TestLegacyIngestRoute(t *testing.T) {
	resetLegacyReadModel(t)
	h := newTestDeps().handler()
	memberID := onboardMemberC(t, h,
		`{"full_name":"Legacy Ingest","dob":"1960-06-01","nin":"12345678913","phone":"+2348000000012"}`)

	url := "/api/v1/ops/legacy-ingest"
	body := fmt.Sprintf(ingestRowsBody(), memberID, memberID)

	// Members cannot ingest: staff only.
	if rr := doHdr(t, h, http.MethodPost, url, "t1", body, map[string]string{"X-Actor": memberID}); rr.Code != http.StatusForbidden {
		t.Fatalf("member code = %d, want 403", rr.Code)
	}
	// Staff ingest applies both rows.
	rr := doHdr(t, h, http.MethodPost, url, "t1", body, staffHdr)
	if rr.Code != http.StatusOK {
		t.Fatalf("ingest code = %d (%s)", rr.Code, rr.Body.String())
	}
	var out struct {
		Applied    int `json:"applied"`
		Duplicates int `json:"duplicates"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Applied != 2 || out.Duplicates != 0 {
		t.Fatalf("ingest out = %+v", out)
	}
	// Replay is an idempotent duplicate — never a double-credit.
	rr = doHdr(t, h, http.MethodPost, url, "t1", body, staffHdr)
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Applied != 0 || out.Duplicates != 2 {
		t.Fatalf("replay out = %+v", out)
	}

	// The G10 retirement view now serves the ingested data.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/members/"+memberID+"/retirement-view", "t1", "",
		map[string]string{"X-Actor": memberID})
	if rr.Code != http.StatusOK {
		t.Fatalf("view code = %d (%s)", rr.Code, rr.Body.String())
	}
	var view struct {
		Legacy []struct {
			Scheme          string `json:"scheme"`
			EntitlementKobo int64  `json:"entitlement_kobo"`
			Note            string `json:"note"`
		} `json:"legacy"`
		NSITFCreditKobo int64 `json:"nsitf_credit_kobo"`
		TotalKobo       int64 `json:"total_kobo"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Legacy) != 1 || view.Legacy[0].Scheme != "AES" ||
		view.Legacy[0].EntitlementKobo != 25000000 ||
		view.Legacy[0].Note != "AES balance confirmed by custodian 2024-12" {
		t.Fatalf("view legacy = %+v", view.Legacy)
	}
	if view.NSITFCreditKobo != 1200000 {
		t.Fatalf("view nsitf = %d", view.NSITFCreditKobo)
	}
	// Total = RSA (0) + entitlement + NSITF credit (replay must not double).
	if view.TotalKobo != 25000000+1200000 {
		t.Fatalf("view total = %d", view.TotalKobo)
	}
}

func TestLegacyIngestRejectsBadBatchAllOrNothing(t *testing.T) {
	resetLegacyReadModel(t)
	h := newTestDeps().handler()
	memberID := onboardMemberC(t, h,
		`{"full_name":"Bad Batch","dob":"1960-06-01","nin":"12345678914","phone":"+2348000000013"}`)

	url := "/api/v1/ops/legacy-ingest"
	// One invalid row (negative amount) rejects the whole batch.
	bad := `{"rows":[` +
		`{"source_ref":"AES-1","member_id":"` + memberID + `","kind":"entitlement","scheme":"AES","amount_kobo":1000},` +
		`{"source_ref":"AES-2","member_id":"` + memberID + `","kind":"entitlement","scheme":"AES","amount_kobo":-5}` +
		`]}`
	rr := doHdr(t, h, http.MethodPost, url, "t1", bad, staffHdr)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad batch code = %d (%s)", rr.Code, rr.Body.String())
	}
	if n := len(legacyViews.Entitlements(memberID)); n != 0 {
		t.Fatalf("rejected batch applied %d lines", n)
	}

	// Malformed JSON → 400.
	if rr := doHdr(t, h, http.MethodPost, url, "t1", `{not json`, staffHdr); rr.Code != http.StatusBadRequest {
		t.Fatalf("malformed code = %d, want 400", rr.Code)
	}
	// Empty rows → 400.
	if rr := doHdr(t, h, http.MethodPost, url, "t1", `{"rows":[]}`, staffHdr); rr.Code != http.StatusBadRequest {
		t.Fatalf("empty batch code = %d, want 400", rr.Code)
	}

	// CSV content type ingests too.
	csvBody := "source_ref,member_id,kind,scheme,amount_kobo,note,period_end\n" +
		"CPFA-9," + memberID + ",entitlement,CPFA,7700,cpfa line,\n"
	rr = doHdr(t, h, http.MethodPost, url, "t1", csvBody,
		map[string]string{"X-Actor-Role": "STAFF", "Content-Type": "text/csv"})
	if rr.Code != http.StatusOK {
		t.Fatalf("csv code = %d (%s)", rr.Code, rr.Body.String())
	}
	ents := legacyViews.Entitlements(memberID)
	if len(ents) != 1 || ents[0].Scheme != legacy.CPFA || ents[0].Amount != 7700 {
		t.Fatalf("csv entitlements = %+v", ents)
	}
}
