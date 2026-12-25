package main

// # --- Wave 16 Track C: TigerBeetle replay-parity job route tests ---
// Covers the staff gate, the postgres-only "not configured" skip, the
// match summary, and the divergence → P1 compliance case escalation
// (mirroring audit-verify), including dedup-merge on a repeat run.
// --- end Wave 16 Track C ---

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/munisp/pfaengine/internal/casemgmt"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerparity"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/tbgate"
)

// parityTestHandler serves the tb-parity route behind the same
// auth/tenant middleware chain as deps.handler() — the route row itself
// lands in main.go's Routes() at Wave-16 integration (cmd/member-svc/
// main.go is lead-owned this wave), so the test mounts it directly.
func parityTestHandler(d *deps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/jobs/tb-parity", d.jobTBParity)
	var h http.Handler = mux
	h = httpsrv.Tenant(h)
	h = httpsrv.RequireAuth(d.authn, d.devMode, memberPublicPath)(h)
	return h
}

// stubTBJournal is a scripted ledgerparity.TBJournalSource for route
// tests.
type stubTBJournal struct {
	entries []tbgate.Entry
	err     error
}

func (s stubTBJournal) TBJournal(context.Context, string) ([]tbgate.Entry, error) {
	return s.entries, s.err
}

// wireParity stubs the TB journal source for one test and restores the
// unwired default afterwards.
func wireParity(t *testing.T, tb ledgerparity.TBJournalSource) {
	t.Helper()
	SetTBJournalSource(tb)
	t.Cleanup(func() {
		SetTBJournalSource(nil)
		SetPGJournalSource(nil)
	})
}

// postParityJournal opens two t1 accounts and posts one balanced entry so
// the PG journal has replayable content. Returns the reference.
func postParityJournal(t *testing.T, d *deps) {
	t.Helper()
	for _, a := range []string{"rsa-1", "custody"} {
		if err := d.ledger.OpenAccount(ledger.Account{
			ID: a, TenantID: "t1", Name: a, Type: ledger.Asset, Currency: "NGN",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.ledger.Post("t1", "contribution", "contrib:t1|1", []ledger.Posting{
		{AccountID: "rsa-1", Debit: money.Kobo(1000)},
		{AccountID: "custody", Credit: money.Kobo(1000)},
	}); err != nil {
		t.Fatal(err)
	}
}

type tbParitySummary struct {
	Mode             string `json:"mode"`
	Status           string `json:"status"`
	AccountsCompared int    `json:"accounts_compared"`
	Matched          int    `json:"matched"`
	Divergences      []struct {
		Account      string `json:"account"`
		PGBalance    int64  `json:"pg_balance"`
		TBBalance    int64  `json:"tb_balance"`
		FirstDiffRef string `json:"first_diff_ref"`
	} `json:"divergences"`
	ComplianceCaseID     string `json:"compliance_case_id"`
	ComplianceCaseMerged bool   `json:"compliance_case_merged"`
}

// TestJobTBParityRouteNotConfigured covers the deliberate skip while
// TigerBeetle is unwired: 200, postgres-only, "not configured", and the
// staff gate.
func TestJobTBParityRouteNotConfigured(t *testing.T) {
	d := newTestDeps()
	h := parityTestHandler(d)
	wireParity(t, nil)

	// Staff gate: no role → 403.
	if rr := doJob(t, h, "/api/v1/jobs/tb-parity", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("unstaffed call: status = %d", rr.Code)
	}

	postParityJournal(t, d)
	rr := doJob(t, h, "/api/v1/jobs/tb-parity", "STAFF")
	env := decodeJob(t, rr)
	if env.Job != "tb-parity" {
		t.Fatalf("job = %q", env.Job)
	}
	var sum tbParitySummary
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Mode != "postgres-only" || sum.Status != "not configured" {
		t.Fatalf("summary = %+v", sum)
	}
	if sum.AccountsCompared != 0 || sum.ComplianceCaseID != "" {
		t.Fatalf("summary = %+v", sum)
	}
}

// TestJobTBParityRouteMatch covers the agreeing-journals path: status
// match with every account matched and no case.
func TestJobTBParityRouteMatch(t *testing.T) {
	d := newTestDeps()
	h := parityTestHandler(d)
	postParityJournal(t, d)
	wireParity(t, stubTBJournal{entries: []tbgate.Entry{
		{AccountID: "rsa-1", Debit: money.Kobo(1000)},
		{AccountID: "custody", Credit: money.Kobo(1000)},
	}})

	rr := doJob(t, h, "/api/v1/jobs/tb-parity", "STAFF")
	env := decodeJob(t, rr)
	var sum tbParitySummary
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Mode != "tigerbeetle" || sum.Status != "match" {
		t.Fatalf("summary = %+v", sum)
	}
	if sum.AccountsCompared != 2 || sum.Matched != 2 || len(sum.Divergences) != 0 {
		t.Fatalf("summary = %+v", sum)
	}
	if sum.ComplianceCaseID != "" {
		t.Fatalf("no case expected on match: %+v", sum)
	}
}

// TestJobTBParityRouteDivergence covers the escalation path: a divergent
// TigerBeetle journal returns status "diverged" with the attributed
// divergence AND opens a P1 compliance case (dedup-merged on re-run),
// mirroring audit-verify.
func TestJobTBParityRouteDivergence(t *testing.T) {
	d := newTestDeps()
	h := parityTestHandler(d)
	postParityJournal(t, d)
	wireParity(t, stubTBJournal{entries: []tbgate.Entry{
		{AccountID: "rsa-1", Debit: money.Kobo(700)}, // divergent amount
		{AccountID: "custody", Credit: money.Kobo(1000)},
	}})

	rr := doJob(t, h, "/api/v1/jobs/tb-parity", "STAFF")
	env := decodeJob(t, rr)
	var sum tbParitySummary
	if err := json.Unmarshal(env.Summary, &sum); err != nil {
		t.Fatal(err)
	}
	if sum.Status != "diverged" || sum.AccountsCompared != 2 || sum.Matched != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	if len(sum.Divergences) != 1 {
		t.Fatalf("divergences = %+v", sum.Divergences)
	}
	div := sum.Divergences[0]
	if div.Account != "rsa-1" || div.PGBalance != 1000 || div.TBBalance != 700 {
		t.Fatalf("divergence = %+v", div)
	}
	if div.FirstDiffRef != "contrib:t1|1" {
		t.Fatalf("first_diff_ref = %q", div.FirstDiffRef)
	}
	// P1 escalation, mirroring audit-verify.
	if sum.ComplianceCaseID == "" {
		t.Fatalf("expected compliance case: %+v", sum)
	}
	c, err := d.cases.Get("t1", sum.ComplianceCaseID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Priority != casemgmt.P1 || c.Type != casemgmt.TypeKYCReview {
		t.Fatalf("case = %+v", c)
	}

	// Repeat run while the case is open: dedup-merge, not a new case.
	rr = doJob(t, h, "/api/v1/jobs/tb-parity", "STAFF")
	env = decodeJob(t, rr)
	var sum2 tbParitySummary
	if err := json.Unmarshal(env.Summary, &sum2); err != nil {
		t.Fatal(err)
	}
	if sum2.ComplianceCaseID != sum.ComplianceCaseID || !sum2.ComplianceCaseMerged {
		t.Fatalf("re-run must merge: %+v vs %+v", sum, sum2)
	}
	open := d.cases.List("t1", casemgmt.Filter{OpenOnly: true})
	if len(open) != 1 {
		t.Fatalf("expected exactly 1 open case, got %d", len(open))
	}
}
