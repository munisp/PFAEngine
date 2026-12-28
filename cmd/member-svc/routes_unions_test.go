package main

// Wave 33 (Track 2) union micropension route tests — hermetic (in-memory
// engine + ledger; wireCoop(nil) keeps the engine repo-less). Covers the
// staff union register, bulk onboarding with the member-registry
// verifier, the idempotent weekly debit run (real in-memory ledger
// postings), the collection dashboard, the member /mine self-service
// scope, and the staff-vs-member auth gates. Unique tenants keep tests
// robust against the package-level coop engine slot.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/member"
)

// coopTestHandler mounts ONLY the coop routes on a fresh mux with the
// same middleware chain as (*deps).handler (the lead adds these routes to
// the central apiRoutes table; the test mux mirrors that registration).
func coopTestHandler(d *deps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/unions", d.coopCreateUnion)
	mux.HandleFunc("GET /api/v1/unions", d.coopListUnions)
	mux.HandleFunc("GET /api/v1/unions/mine", d.coopMine)
	mux.HandleFunc("GET /api/v1/unions/{id}", d.coopGetUnion)
	mux.HandleFunc("POST /api/v1/unions/{id}/members:bulk", d.coopBulkOnboard)
	mux.HandleFunc("POST /api/v1/unions/{id}/debits:run", d.coopRunDebits)
	mux.HandleFunc("GET /api/v1/unions/{id}/dashboard", d.coopDashboard)
	var h http.Handler = mux
	h = httpsrv.Tenant(h)
	h = httpsrv.RequireAuth(d.authn, d.devMode, memberPublicPath)(h)
	return h
}

// coopTestDeps resets the package-level coop slots and wires a fresh
// in-memory engine onto newTestDeps.
func coopTestDeps(t *testing.T) (*deps, http.Handler, string) {
	t.Helper()
	coopEng, coopRepo = nil, nil
	d := newTestDeps()
	d.wireCoop(nil) // nil db: in-memory mode (nil-safe wiring check)
	if coopEng == nil {
		t.Fatal("wireCoop did not set the engine")
	}
	t.Cleanup(func() { coopEng, coopRepo = nil, nil })
	return d, coopTestHandler(d), fmt.Sprintf("coop-t-%d", time.Now().UnixNano())
}

// coopSeedMember registers a member with an ISSUED PIN and ACTIVE RSA in
// the deps member registry (the verifier's existence/consent source).
func coopSeedMember(t *testing.T, d *deps, tenant, pin string) {
	t.Helper()
	p := d.members.CreatePerson(tenant, "Coop Member "+pin, "1985-05-05", "080", "")
	rsa, err := d.members.OpenRSA(tenant, p.ID, "FUND5", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.members.AckPIN(rsa.ID, pin); err != nil {
		t.Fatal(err)
	}
	got, ok := d.members.RSAByPIN(pin)
	if !ok || got.PINStatus != member.PINIssued || got.Status != "ACTIVE" {
		t.Fatalf("seeded rsa = %+v ok=%v", got, ok)
	}
}

func coopStaff() map[string]string { return staffActor("union-admin") }

func TestCoopUnconfiguredFailsClosed(t *testing.T) {
	coopEng, coopRepo = nil, nil
	d := newTestDeps()
	h := coopTestHandler(d)
	t.Cleanup(func() { coopEng, coopRepo = nil, nil })
	rr := doHdr(t, h, http.MethodGet, "/api/v1/unions", "t1", "", coopStaff())
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured = %d (%s)", rr.Code, rr.Body.String())
	}
}

func TestCoopUnionLifecycle(t *testing.T) {
	d, h, tenant := coopTestDeps(t)
	_ = d

	// Auth gates: members (and anonymous-dev callers without a staff
	// role) are forbidden from the staff surface.
	rr := doHdr(t, h, http.MethodPost, "/api/v1/unions", tenant,
		`{"name":"X"}`, map[string]string{"X-Actor": "PEN-X"})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("member create = %d", rr.Code)
	}

	rr = doHdr(t, h, http.MethodPost, "/api/v1/unions", tenant,
		`{"name":"Balogun Market Traders","sector":"MARKET_TRADERS","state":"Lagos","lga":"Lagos Island","admin_name":"Iya Oloja","admin_phone":"0803"}`, coopStaff())
	if rr.Code != http.StatusCreated {
		t.Fatalf("create = %d (%s)", rr.Code, rr.Body.String())
	}
	var created struct {
		Union struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"union"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	uid := created.Union.ID
	if uid == "" || created.Union.Status != "ACTIVE" {
		t.Fatalf("created = %+v", created)
	}

	// Name is required.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/unions", tenant, `{"name":"  "}`, coopStaff())
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("empty name = %d", rr.Code)
	}

	// List + get.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/unions", tenant, "", coopStaff())
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), uid) {
		t.Fatalf("list = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = doHdr(t, h, http.MethodGet, "/api/v1/unions/"+uid, tenant, "", coopStaff())
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"members":[]`) {
		t.Fatalf("get = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = doHdr(t, h, http.MethodGet, "/api/v1/unions/cu-404", tenant, "", coopStaff())
	if rr.Code != http.StatusNotFound {
		t.Fatalf("missing = %d", rr.Code)
	}
	// Tenant isolation.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/unions/"+uid, tenant+"-x", "", coopStaff())
	if rr.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant get = %d", rr.Code)
	}
}

func TestCoopBulkOnboardAndDebits(t *testing.T) {
	d, h, tenant := coopTestDeps(t)
	coopSeedMember(t, d, tenant, "PEN100001")
	coopSeedMember(t, d, tenant, "PEN100002")

	rr := doHdr(t, h, http.MethodPost, "/api/v1/unions", tenant,
		`{"name":"Okada Riders Coop","sector":"TRANSPORT","state":"Kano"}`, coopStaff())
	if rr.Code != 201 {
		t.Fatalf("create = %d (%s)", rr.Code, rr.Body.String())
	}
	var created struct {
		Union struct {
			ID string `json:"id"`
		} `json:"union"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	uid := created.Union.ID

	// Bulk onboarding: two known members onboard, one duplicate, one
	// unknown (verifier fail-closed), one below the ₦200 band.
	bulk := `{"prospects":[
		{"member_ref":"PEN100001","weekly_amount_kobo":50000},
		{"member_ref":"PEN100002","weekly_amount_kobo":100000},
		{"member_ref":"PEN100001","weekly_amount_kobo":50000},
		{"member_ref":"PEN999999","weekly_amount_kobo":50000},
		{"member_ref":"PEN100002","weekly_amount_kobo":100}]}`
	rr = doHdr(t, h, http.MethodPost, "/api/v1/unions/"+uid+"/members:bulk", tenant, bulk, coopStaff())
	if rr.Code != 200 {
		t.Fatalf("bulk = %d (%s)", rr.Code, rr.Body.String())
	}
	var bulkOut struct {
		Results []struct {
			MemberRef string `json:"member_ref"`
			Status    string `json:"status"`
		} `json:"results"`
		Summary map[string]int `json:"summary"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &bulkOut); err != nil {
		t.Fatal(err)
	}
	if bulkOut.Summary["ONBOARDED"] != 2 || bulkOut.Summary["DUPLICATE"] != 1 || bulkOut.Summary["REJECTED"] != 2 {
		t.Fatalf("bulk summary = %+v", bulkOut.Summary)
	}

	// Weekly debit run: both ACTIVE members post against the real
	// in-memory ledger; the member RSA balances reflect the credits.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/unions/"+uid+"/debits:run", tenant,
		`{"week_start":"2026-02-02"}`, coopStaff())
	if rr.Code != 200 {
		t.Fatalf("run = %d (%s)", rr.Code, rr.Body.String())
	}
	var runOut struct {
		Summary struct {
			Posted        int   `json:"posted"`
			Failed        int   `json:"failed"`
			Skipped       int   `json:"skipped"`
			CollectedKobo int64 `json:"collected_kobo"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &runOut); err != nil {
		t.Fatal(err)
	}
	if runOut.Summary.Posted != 2 || runOut.Summary.CollectedKobo != 150000 {
		t.Fatalf("run summary = %+v", runOut.Summary)
	}
	if bal := d.ledger.Balance("member-rsa:PEN100001"); bal != 50000 {
		t.Fatalf("PEN100001 rsa balance = %d", bal)
	}
	// custody-cash is an ASSET account: Balance is debit-normal.
	if bal := d.ledger.Balance("custody-cash"); bal != 150000 {
		t.Fatalf("custody-cash balance = %d", bal)
	}

	// Idempotent re-run: no double posting.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/unions/"+uid+"/debits:run", tenant,
		`{"week_start":"2026-02-02"}`, coopStaff())
	if rr.Code != 200 {
		t.Fatalf("re-run = %d", rr.Code)
	}
	if bal := d.ledger.Balance("member-rsa:PEN100001"); bal != 50000 {
		t.Fatalf("after re-run rsa balance = %d", bal)
	}

	// Bad week format.
	rr = doHdr(t, h, http.MethodPost, "/api/v1/unions/"+uid+"/debits:run", tenant,
		`{"week_start":"next monday"}`, coopStaff())
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("bad week = %d", rr.Code)
	}

	// Dashboard: 2 active members, 100% collection this week.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/unions/"+uid+"/dashboard", tenant, "", coopStaff())
	if rr.Code != 200 {
		t.Fatalf("dashboard = %d", rr.Code)
	}
	var dashOut struct {
		Dashboard struct {
			MembersActive      int   `json:"members_active"`
			WeeklyExpectedKobo int64 `json:"weekly_expected_kobo"`
			CollectedKobo      int64 `json:"collected_kobo"`
			CollectionRateBps  int64 `json:"collection_rate_bps"`
		} `json:"dashboard"`
		RecentRuns []struct {
			LedgerRef string `json:"ledger_ref"`
			Status    string `json:"status"`
		} `json:"recent_runs"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &dashOut); err != nil {
		t.Fatal(err)
	}
	if dashOut.Dashboard.MembersActive != 2 || dashOut.Dashboard.WeeklyExpectedKobo != 150000 ||
		dashOut.Dashboard.CollectedKobo != 150000 || dashOut.Dashboard.CollectionRateBps != 10000 {
		t.Fatalf("dashboard = %+v", dashOut.Dashboard)
	}
	if len(dashOut.RecentRuns) != 2 || !strings.HasPrefix(dashOut.RecentRuns[0].LedgerRef, "coop:debit:"+uid+":") {
		t.Fatalf("recent runs = %+v", dashOut.RecentRuns)
	}
}

func TestCoopSuspendedUnionHaltsDebits(t *testing.T) {
	d, h, tenant := coopTestDeps(t)
	coopSeedMember(t, d, tenant, "PEN200001")
	rr := doHdr(t, h, http.MethodPost, "/api/v1/unions", tenant, `{"name":"Trade Assoc"}`, coopStaff())
	if rr.Code != 201 {
		t.Fatalf("create = %d", rr.Code)
	}
	var created struct {
		Union struct {
			ID string `json:"id"`
		} `json:"union"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	uid := created.Union.ID
	rr = doHdr(t, h, http.MethodPost, "/api/v1/unions/"+uid+"/members:bulk", tenant,
		`{"prospects":[{"member_ref":"PEN200001","weekly_amount_kobo":30000}]}`, coopStaff())
	if rr.Code != 200 {
		t.Fatalf("bulk = %d", rr.Code)
	}
	if _, err := coopEng.SuspendUnion(tenant, uid); err != nil {
		t.Fatal(err)
	}
	rr = doHdr(t, h, http.MethodPost, "/api/v1/unions/"+uid+"/debits:run", tenant,
		`{"week_start":"2026-02-02"}`, coopStaff())
	if rr.Code != http.StatusConflict {
		t.Fatalf("suspended run = %d (%s)", rr.Code, rr.Body.String())
	}
	if bal := d.ledger.Balance("member-rsa:PEN200001"); bal != 0 {
		t.Fatalf("suspended union debited: %d", bal)
	}
}

func TestCoopMineMemberScope(t *testing.T) {
	d, h, tenant := coopTestDeps(t)
	coopSeedMember(t, d, tenant, "PEN300001")
	rr := doHdr(t, h, http.MethodPost, "/api/v1/unions", tenant, `{"name":"Artisan Guild"}`, coopStaff())
	if rr.Code != 201 {
		t.Fatalf("create = %d", rr.Code)
	}
	var created struct {
		Union struct {
			ID string `json:"id"`
		} `json:"union"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	uid := created.Union.ID
	rr = doHdr(t, h, http.MethodPost, "/api/v1/unions/"+uid+"/members:bulk", tenant,
		`{"prospects":[{"member_ref":"PEN300001","weekly_amount_kobo":25000}]}`, coopStaff())
	if rr.Code != 200 {
		t.Fatalf("bulk = %d (%s)", rr.Code, rr.Body.String())
	}

	// The rostered member sees their membership (dev bridge: X-Actor IS
	// the member ref — the OwnsRSA identity convention).
	rr = doHdr(t, h, http.MethodGet, "/api/v1/unions/mine", tenant, "",
		map[string]string{"X-Actor": "PEN300001"})
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "Artisan Guild") {
		t.Fatalf("mine = %d (%s)", rr.Code, rr.Body.String())
	}
	// An unrelated member sees an empty list (fail closed, never a
	// guess).
	rr = doHdr(t, h, http.MethodGet, "/api/v1/unions/mine", tenant, "",
		map[string]string{"X-Actor": "PEN-STRANGER"})
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"memberships":[]`) {
		t.Fatalf("stranger mine = %d (%s)", rr.Code, rr.Body.String())
	}
	// Staff callers get an empty membership list (staff accounts carry
	// no RSA scope) — the route is member self-service, not a staff
	// lookup.
	rr = doHdr(t, h, http.MethodGet, "/api/v1/unions/mine", tenant, "", coopStaff())
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"memberships":[]`) {
		t.Fatalf("staff mine = %d (%s)", rr.Code, rr.Body.String())
	}
}
