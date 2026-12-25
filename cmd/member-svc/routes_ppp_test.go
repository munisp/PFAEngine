package main

// --- Wave 13 Track B: PPP + child RSA ---
// Route coverage: PPP_CONTINGENT_PCT env wiring (default + override +
// fail-safe), the 24h contingent-withdrawal payout SLA (initiate →
// mark-paid → live report), and child RSA registration (guardian
// validations fail closed, consent required, under-18 withdrawal block).

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/member"
	"github.com/munisp/pfaengine/internal/micropension"
	"github.com/munisp/pfaengine/internal/money"
	// --- Wave 14 Track B: micro-SLA boot restore ---
	"github.com/munisp/pfaengine/internal/store"
	// --- end Wave 14 Track B ---
)

func TestPPPContingentPctFromEnv(t *testing.T) {
	t.Setenv("PPP_CONTINGENT_PCT", "")
	if got := pppContingentPctFromEnv(); got != nil {
		t.Fatalf("unset must be nil (default), got %d", *got)
	}
	if got := newTestDeps().microContingentPct(); got != micropension.ContingentPct {
		t.Fatalf("default split = %d, want %d", got, micropension.ContingentPct)
	}
	t.Setenv("PPP_CONTINGENT_PCT", "40")
	if got := pppContingentPctFromEnv(); got == nil || *got != 40 {
		t.Fatalf("override 40: %v", got)
	}
	d := newTestDeps()
	pct := 40
	d.microSplitPct = &pct
	if got := d.microContingentPct(); got != 40 {
		t.Fatalf("override split = %d, want 40", got)
	}
	// Out of range fails safe to the default.
	for _, bad := range []string{"-1", "101", "abc"} {
		t.Setenv("PPP_CONTINGENT_PCT", bad)
		if got := pppContingentPctFromEnv(); got != nil {
			t.Fatalf("%q must fail safe to default, got %d", bad, *got)
		}
	}
	// The PenCom-official 40/60 ratio flows into new accounts.
	acct, err := micropension.OpenWithSplit(time.Now().UTC(), 40)
	if err != nil {
		t.Fatal(err)
	}
	acct.Contribute(money.NGN(10000), time.Now().UTC())
	if acct.Contingent != money.NGN(4000) || acct.Retirement != money.NGN(6000) {
		t.Fatalf("40/60 account split: %+v", acct)
	}
}

// pppGuardian seeds an ACTIVE adult guardian with a recorded child_rsa
// consent and returns (deps, guardianID, consentID).
func pppGuardian(t *testing.T, d *deps, tenant string) (string, string) {
	t.Helper()
	g := d.members.CreatePerson(tenant, "Guardian Adult", "1985-06-15", "+234801", "g@example.com")
	if err := d.members.SetCategory(g.ID, member.CatActive); err != nil {
		t.Fatal(err)
	}
	c := d.kyc.RecordConsent(tenant, g.ID, purposeChildRSA, "wording-v1", true)
	return g.ID, c.ID
}

func TestChildRSARouteLifecycle(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	tenant := fmt.Sprintf("child-rsa-%d", time.Now().UnixNano())
	guardianID, consentID := pppGuardian(t, d, tenant)
	childDOB := time.Now().UTC().AddDate(-10, 0, 0).Format("2006-01-02")

	// Non-staff is rejected.
	rr := doRole(t, h, http.MethodPost, "/api/v1/members/child-rsa", tenant, "MEMBER",
		`{"guardian_id":"`+guardianID+`","child_name":"Kid","dob":"`+childDOB+`","relationship":"parent","consent_ref":"`+consentID+`"}`)
	if rr.Code != 403 {
		t.Fatalf("member role status = %d, want 403", rr.Code)
	}

	// Consent not recorded (wrong ref): 422 CONSENT_REQUIRED.
	rr = doRole(t, h, http.MethodPost, "/api/v1/members/child-rsa", tenant, "STAFF",
		`{"guardian_id":"`+guardianID+`","child_name":"Kid","dob":"`+childDOB+`","relationship":"parent","consent_ref":"consent-999"}`)
	if rr.Code != 422 {
		t.Fatalf("bad consent status = %d (%s)", rr.Code, rr.Body.String())
	}

	// Missing child DOB fails closed: 422 CHILD_NOT_MINOR.
	rr = doRole(t, h, http.MethodPost, "/api/v1/members/child-rsa", tenant, "STAFF",
		`{"guardian_id":"`+guardianID+`","child_name":"Kid","relationship":"parent","consent_ref":"`+consentID+`"}`)
	assertCode(t, rr, 422, "CHILD_NOT_MINOR")

	// Happy path: 201, RSA flagged child with guardian linkage.
	rr = doRole(t, h, http.MethodPost, "/api/v1/members/child-rsa", tenant, "STAFF",
		`{"guardian_id":"`+guardianID+`","child_name":"Kid Minor","dob":"`+childDOB+`","fund_id":"FUND_II","relationship":"parent","consent_ref":"`+consentID+`"}`)
	if rr.Code != 201 {
		t.Fatalf("child RSA status = %d (%s)", rr.Code, rr.Body.String())
	}
	var created struct {
		ChildPersonID string     `json:"child_person_id"`
		RSA           member.RSA `json:"rsa"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	if !created.RSA.Child || created.RSA.GuardianPersonID != guardianID ||
		created.RSA.GuardianConsentRef != consentID {
		t.Fatalf("child RSA: %+v", created.RSA)
	}

	// Guardian children listing.
	rr = doRole(t, h, http.MethodGet, "/api/v1/members/"+guardianID+"/guardian-children", tenant, "STAFF", "")
	if rr.Code != 200 {
		t.Fatalf("guardian-children status = %d", rr.Code)
	}
	var listing struct {
		Children []member.RSA `json:"children"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Children) != 1 || listing.Children[0].ID != created.RSA.ID {
		t.Fatalf("guardian children: %+v", listing.Children)
	}

	// Under-18 withdrawal block: the child holds a (funded, seasoned) PPP
	// account but cannot withdraw until 18.
	past := time.Now().UTC().AddDate(0, -4, 0)
	acct := micropension.Open(past)
	acct.OwnerID = created.ChildPersonID
	acct.Contribute(money.NGN(10000), past)
	d.micro[created.ChildPersonID] = acct
	rr = doRole(t, h, http.MethodPost, "/api/v1/members/"+created.ChildPersonID+"/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":100000}`)
	assertCode(t, rr, 422, "MINOR_WITHDRAWAL_BLOCKED")
}

func TestChildRSAMinorGuardianRejected(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	tenant := fmt.Sprintf("child-rsa-minor-%d", time.Now().UnixNano())
	// Guardian is 16: adulthood unprovable -> GUARDIAN_NOT_ADULT.
	g := d.members.CreatePerson(tenant, "Teen", time.Now().UTC().AddDate(-16, 0, 0).Format("2006-01-02"), "", "")
	if err := d.members.SetCategory(g.ID, member.CatActive); err != nil {
		t.Fatal(err)
	}
	c := d.kyc.RecordConsent(tenant, g.ID, purposeChildRSA, "v1", true)
	rr := doRole(t, h, http.MethodPost, "/api/v1/members/child-rsa", tenant, "STAFF",
		`{"guardian_id":"`+g.ID+`","child_name":"Baby","dob":"`+
			time.Now().UTC().AddDate(-2, 0, 0).Format("2006-01-02")+
			`","relationship":"parent","consent_ref":"`+c.ID+`"}`)
	assertCode(t, rr, 422, "GUARDIAN_NOT_ADULT")
}

// assertCode checks an HTTP response status and error envelope code.
func assertCode(t *testing.T, rr *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if rr.Code != wantStatus {
		t.Fatalf("status = %d, want %d (%s)", rr.Code, wantStatus, rr.Body.String())
	}
	var env httpsrv.ErrorBody
	if err := json.NewDecoder(rr.Body).Decode(&env); err != nil {
		t.Fatal(err)
	}
	if env.Code != wantCode {
		t.Fatalf("error code = %q, want %q (%s)", env.Code, wantCode, rr.Body.String())
	}
}

func TestMicroWithdrawalSLARoutes(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	tenant := fmt.Sprintf("micro-sla-%d", time.Now().UnixNano())

	p := d.members.CreatePerson(tenant, "PPP Saver", "1990-01-01", "", "")
	past := time.Now().UTC().AddDate(0, -4, 0)
	acct := micropension.Open(past)
	acct.OwnerID = p.ID
	acct.Contribute(money.NGN(20000), past)
	d.micro[p.ID] = acct

	// Seasoning rejection surfaces as 422 SEASONING: brand-new account.
	fresh := d.members.CreatePerson(tenant, "Fresh Saver", "1991-01-01", "", "")
	facct := micropension.Open(time.Now().UTC())
	facct.OwnerID = fresh.ID
	facct.Contribute(money.NGN(1000), time.Now().UTC())
	d.micro[fresh.ID] = facct
	rr := doRole(t, h, http.MethodPost, "/api/v1/members/"+fresh.ID+"/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":100}`)
	assertCode(t, rr, 422, "SEASONING")

	// Unknown member: 404.
	rr = doRole(t, h, http.MethodPost, "/api/v1/members/prs-none/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":100}`)
	if rr.Code != 404 {
		t.Fatalf("unknown member status = %d, want 404", rr.Code)
	}

	// Initiate: 201 with the SLA clock stamped (due_at = +24h).
	rr = doRole(t, h, http.MethodPost, "/api/v1/members/"+p.ID+"/micropension/withdrawals",
		tenant, "STAFF", `{"amount_kobo":500000}`)
	if rr.Code != 201 {
		t.Fatalf("withdraw status = %d (%s)", rr.Code, rr.Body.String())
	}
	var wd micropension.Withdrawal
	if err := json.NewDecoder(rr.Body).Decode(&wd); err != nil {
		t.Fatal(err)
	}
	if wd.ID == "" || wd.PaidAt != nil || wd.Breach ||
		!wd.DueAt.Equal(wd.RequestedAt.Add(24*time.Hour)) {
		t.Fatalf("withdrawal SLA clock: %+v", wd)
	}

	// SLA report: the new withdrawal is open but not yet breached.
	rr = doRole(t, h, http.MethodGet, "/api/v1/micropension/sla-report", tenant, "STAFF", "")
	var report struct {
		OnTime       int `json:"on_time"`
		Late         int `json:"late"`
		OpenBreaches []struct {
			ID string `json:"id"`
		} `json:"open_breaches"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&report); err != nil {
		t.Fatal(err)
	}
	if report.OnTime != 0 || report.Late != 0 || len(report.OpenBreaches) != 0 {
		t.Fatalf("fresh report: %+v", report)
	}

	// Mark paid within the SLA: on time, then a re-mark is 409.
	rr = doRole(t, h, http.MethodPost, "/api/v1/micropension/withdrawals/"+wd.ID+"/paid", tenant, "STAFF", "")
	if rr.Code != 200 {
		t.Fatalf("mark-paid status = %d (%s)", rr.Code, rr.Body.String())
	}
	var settled micropension.Withdrawal
	if err := json.NewDecoder(rr.Body).Decode(&settled); err != nil {
		t.Fatal(err)
	}
	if settled.PaidAt == nil || settled.Breach {
		t.Fatalf("settled on time: %+v", settled)
	}
	rr = doRole(t, h, http.MethodPost, "/api/v1/micropension/withdrawals/"+wd.ID+"/paid", tenant, "STAFF", "")
	if rr.Code != 409 {
		t.Fatalf("re-mark status = %d, want 409", rr.Code)
	}
	rr = doRole(t, h, http.MethodPost, "/api/v1/micropension/withdrawals/cw-unknown/paid", tenant, "STAFF", "")
	if rr.Code != 404 {
		t.Fatalf("unknown withdrawal status = %d, want 404", rr.Code)
	}

	// Report now: one on-time settlement.
	rr = doRole(t, h, http.MethodGet, "/api/v1/micropension/sla-report", tenant, "STAFF", "")
	if err := json.NewDecoder(rr.Body).Decode(&report); err != nil {
		t.Fatal(err)
	}
	if report.OnTime != 1 || report.Late != 0 || len(report.OpenBreaches) != 0 {
		t.Fatalf("post-settle report: %+v", report)
	}

	// An open withdrawal 25h old is a live breach on the report.
	overdue := d.members.CreatePerson(tenant, "Overdue Saver", "1992-01-01", "", "")
	oacct := micropension.Open(past)
	oacct.OwnerID = overdue.ID
	oacct.Contribute(money.NGN(10000), past)
	if err := oacct.WithdrawContingent(money.NGN(1000), time.Now().UTC().Add(-25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	d.micro[overdue.ID] = oacct
	rr = doRole(t, h, http.MethodGet, "/api/v1/micropension/sla-report", tenant, "STAFF", "")
	if err := json.NewDecoder(rr.Body).Decode(&report); err != nil {
		t.Fatal(err)
	}
	if len(report.OpenBreaches) != 1 || report.OpenBreaches[0].ID != overdue.ID+"-cw-1" {
		t.Fatalf("open breach report: %+v", report)
	}
}

// --- Wave 14 Track B: micro-SLA boot restore ---

// TestMicroWithdrawalBootRestore covers NFR-10 durability of the 24h
// payout SLA register: rows written through before a "restart" restore
// DB-wins into a fresh process, so the SLA report survives — a settled
// row restores settled and an open row past due_at surfaces as a live
// breach. Live-DB: gated on TEST_DATABASE_URL.
func TestMicroWithdrawalBootRestore(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := store.NewMicropensionRepo(db)
	tenant := "micro-restore-" + time.Now().Format("20060102150405.000000000")
	personID := tenant + "-person"
	// person.id is a GLOBAL primary key and the withdrawal FK target:
	// mint the person row scoped to this test tenant (never real data).
	if err := db.WithTenant(ctx, tenant, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO person (id, tenant_id, full_name, dob) VALUES ($1,$2,'PPP Saver','1990-01-01')
			ON CONFLICT (id) DO NOTHING`, personID, tenant)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Pre-restart write-through: one settled-on-time row, one open row
	// already past its 24h deadline.
	req := time.Now().UTC().Add(-26 * time.Hour).Truncate(time.Microsecond)
	paid := req.Add(2 * time.Hour)
	for _, row := range []store.MicropensionWithdrawal{
		{ID: personID + "-cw-1", TenantID: tenant, PersonID: personID,
			Amount: money.NGN(1000), RequestedAt: req, DueAt: req.Add(24 * time.Hour), PaidAt: &paid},
		{ID: personID + "-cw-2", TenantID: tenant, PersonID: personID,
			Amount: money.NGN(500), RequestedAt: req, DueAt: req.Add(24 * time.Hour)},
	} {
		if err := repo.SaveWithdrawal(ctx, row); err != nil {
			t.Fatal(err)
		}
	}

	// "Restart": a fresh deps with nothing in memory restores DB-wins.
	d := newTestDeps()
	d.microRepo = repo
	if err := d.restoreMicroWithdrawals(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	acct, ok := d.micro[personID]
	if !ok {
		t.Fatal("restored withdrawal shell account missing")
	}
	if acct.OwnerID != personID || len(acct.Withdrawals) != 2 {
		t.Fatalf("restored shell: %+v", acct)
	}
	settled, _ := acct.Withdrawal(personID + "-cw-1")
	if settled.PaidAt == nil || settled.Breach {
		t.Fatalf("settled row must restore settled: %+v", settled)
	}

	// The SLA report (HTTP) shows the restored register: one on-time
	// settlement and the open breach.
	h := d.handler()
	rr := doRole(t, h, http.MethodGet, "/api/v1/micropension/sla-report", tenant, "STAFF", "")
	var report struct {
		OnTime       int `json:"on_time"`
		Late         int `json:"late"`
		OpenBreaches []struct {
			ID string `json:"id"`
		} `json:"open_breaches"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&report); err != nil {
		t.Fatal(err)
	}
	if report.OnTime != 1 || report.Late != 0 || len(report.OpenBreaches) != 1 ||
		report.OpenBreaches[0].ID != personID+"-cw-2" {
		t.Fatalf("restored SLA report: %+v", report)
	}

	// Nil-repo restore is a no-op (house nil-safe convention).
	d2 := newTestDeps()
	if err := d2.restoreMicroWithdrawals(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	if len(d2.micro) != 0 {
		t.Fatal("nil-repo restore must be a no-op")
	}
}

// --- end Wave 14 Track B: micro-SLA boot restore ---
