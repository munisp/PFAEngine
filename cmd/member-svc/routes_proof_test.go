package main

// # --- Wave 33 Track 3: PROOF OF PENSION ---
// Hermetic HTTP coverage for the proof surface: member receipt listing
// (OwnsRSA-scoped), verify success/failure/member-scoping, the monthly
// allocation breakdown, the PII-free solvency snapshot, the staff chain
// audit and the idempotent backfill. The engine is unit-tested
// exhaustively in internal/proof — these tests pin the HTTP wiring. The
// central apiRoutes table lives in main.go (lead integration), so these
// tests mount the handlers on a private mux.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/proof"
	"github.com/munisp/pfaengine/internal/tenancy"
)

// proofTestDeps builds hermetic deps with a fresh proof engine wired to
// the in-memory money ledger, and a mux mounting exactly the proof
// routes. Dev identity headers (X-Actor / X-Actor-Role / X-Tenant-ID)
// are reified into claims the same way AUTH_DEV_MODE does at the edge.
func proofTestDeps(t *testing.T) (*deps, http.Handler) {
	t.Helper()
	d := newTestDeps()
	prev := proofEngine
	t.Cleanup(func() { proofEngine = prev })
	proofEngine = proof.New()
	proofEngine.SetBackend(d.moneyLedger())

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/proof/receipts", d.proofReceipts)
	mux.HandleFunc("POST /api/v1/proof/verify", d.proofVerify)
	mux.HandleFunc("GET /api/v1/proof/allocation", d.proofAllocation)
	mux.HandleFunc("GET /api/v1/solvency/{fundID}", d.proofSolvency)
	mux.HandleFunc("GET /api/v1/proof/chain/verify", d.proofChainVerify)
	mux.HandleFunc("POST /api/v1/proof/receipts:backfill", d.proofBackfill)
	return d, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := tenancy.WithTenant(r.Context(), r.Header.Get(httpsrv.TenantHeader))
		if r.Header.Get("X-Actor") != "" || r.Header.Get("X-Actor-Role") != "" {
			ctx = authn.WithClaims(ctx, authn.DevClaimsFromHeaders(r))
		}
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

// doProof issues one JSON request against the proof mux.
func doProof(t *testing.T, h http.Handler, method, path, body, actor, role string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(httpsrv.TenantHeader, "t1")
	if actor != "" {
		req.Header.Set("X-Actor", actor)
	}
	if role != "" {
		req.Header.Set("X-Actor-Role", role)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// proofSeedContribution posts one contribution for member m-1 and one
// for member m-2, then mints receipts for both via the event handler.
func proofSeedContribution(t *testing.T, d *deps) (entryM1 ledger.Entry, receiptM1 proof.Receipt) {
	t.Helper()
	d.openMemberAccounts("t1", "m-1")
	d.openMemberAccounts("t1", "m-2")
	e1, err := d.moneyLedger().Post("t1", "march payroll", "contrib:t1|emp|2026-03|m-1|770000", []ledger.Posting{
		{AccountID: "custody-cash", Debit: 770000}, {AccountID: "member-rsa:m-1", Credit: 770000},
	})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := d.moneyLedger().Post("t1", "march payroll", "contrib:t1|emp|2026-03|m-2|300000", []ledger.Posting{
		{AccountID: "custody-cash", Debit: 300000}, {AccountID: "member-rsa:m-2", Credit: 300000},
	})
	if err != nil {
		t.Fatal(err)
	}
	r1, _, err := proofEngine.Issue(context.Background(), "t1", e1.ID, e1.Reference, 770000, e1.PostedAt)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := proofEngine.Issue(context.Background(), "t1", e2.ID, e2.Reference, 300000, e2.PostedAt); err != nil {
		t.Fatal(err)
	}
	return e1, r1
}

func TestProofReceiptsMemberScoped(t *testing.T) {
	d, h := proofTestDeps(t)
	e1, r1 := proofSeedContribution(t, d)

	rr := doProof(t, h, http.MethodGet, "/api/v1/proof/receipts?member_id=m-1", "", "m-1", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("member receipts = %d: %s", rr.Code, rr.Body.String())
	}
	var out struct {
		Receipts []proof.Receipt   `json:"receipts"`
		Chain    proof.ChainReport `json:"chain"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Receipts) != 1 || out.Receipts[0].EntryID != e1.ID ||
		out.Receipts[0].ReceiptHash != r1.ReceiptHash {
		t.Fatalf("member receipts: %+v", out.Receipts)
	}
	if !out.Chain.Valid || out.Chain.Length != 2 {
		t.Fatalf("chain summary: %+v", out.Chain)
	}

	// Cross-member access is refused (unknown linkage fails closed).
	rr = doProof(t, h, http.MethodGet, "/api/v1/proof/receipts?member_id=m-2", "", "m-1", "")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross-member = %d, want 403", rr.Code)
	}
	// Staff may list any member's receipts.
	rr = doProof(t, h, http.MethodGet, "/api/v1/proof/receipts?member_id=m-2", "", "ops@pfa", "STAFF")
	if rr.Code != http.StatusOK {
		t.Fatalf("staff receipts = %d: %s", rr.Code, rr.Body.String())
	}
	// No claims at all: 401.
	rr = doProof(t, h, http.MethodGet, "/api/v1/proof/receipts?member_id=m-1", "", "", "")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d, want 401", rr.Code)
	}
}

func TestProofVerifySuccessAndFailure(t *testing.T) {
	d, h := proofTestDeps(t)
	e1, r1 := proofSeedContribution(t, d)

	// Member verifies their own receipt: VALID.
	body := `{"entry_id":"` + e1.ID + `","receipt_hash":"` + r1.ReceiptHash + `"}`
	rr := doProof(t, h, http.MethodPost, "/api/v1/proof/verify", body, "m-1", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("verify = %d: %s", rr.Code, rr.Body.String())
	}
	var v proof.Verification
	if err := json.Unmarshal(rr.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if !v.Valid || v.Status != "VALID" || v.Position != 0 || v.Receipt == nil {
		t.Fatalf("verification: %+v", v)
	}

	// A wrong hash is INVALID.
	bad := `{"entry_id":"` + e1.ID + `","receipt_hash":"` + strings.Repeat("f", 64) + `"}`
	rr = doProof(t, h, http.MethodPost, "/api/v1/proof/verify", bad, "m-1", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("verify wrong hash = %d", rr.Code)
	}
	json.Unmarshal(rr.Body.Bytes(), &v)
	if v.Valid || v.Status != "INVALID" {
		t.Fatalf("wrong hash must be INVALID: %+v", v)
	}

	// Cross-member verify is refused even with a correct hash.
	rr = doProof(t, h, http.MethodPost, "/api/v1/proof/verify", body, "m-2", "")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross-member verify = %d, want 403", rr.Code)
	}
	// Staff verify anything.
	rr = doProof(t, h, http.MethodPost, "/api/v1/proof/verify", body, "ops@pfa", "STAFF")
	if rr.Code != http.StatusOK {
		t.Fatalf("staff verify = %d: %s", rr.Code, rr.Body.String())
	}
	// Unknown entry: 404.
	rr = doProof(t, h, http.MethodPost, "/api/v1/proof/verify",
		`{"entry_id":"le-nope","receipt_hash":"x"}`, "ops@pfa", "STAFF")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown entry = %d, want 404", rr.Code)
	}
}

func TestProofAllocationMemberView(t *testing.T) {
	d, h := proofTestDeps(t)
	proofSeedContribution(t, d)
	// The seeded entries post with current timestamps; use the live UTC
	// month so the window matches regardless of run date.
	month := time.Now().UTC().Format("2006-01")

	rr := doProof(t, h, http.MethodGet, "/api/v1/proof/allocation?member_id=m-1&month="+month, "", "m-1", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("allocation = %d: %s", rr.Code, rr.Body.String())
	}
	var rep proof.AllocationReport
	if err := json.Unmarshal(rr.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.TotalInKobo != 770000 || len(rep.Lines) != 1 ||
		!strings.Contains(rep.Lines[0].Description, "Employer pension contribution") {
		t.Fatalf("allocation: %+v", rep)
	}
	// Bad / missing month: 400.
	rr = doProof(t, h, http.MethodGet, "/api/v1/proof/allocation?member_id=m-1&month=2026-13", "", "m-1", "")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("bad month = %d, want 400", rr.Code)
	}
	rr = doProof(t, h, http.MethodGet, "/api/v1/proof/allocation?member_id=m-1", "", "m-1", "")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("missing month = %d, want 400", rr.Code)
	}
	// Cross-member: 403.
	rr = doProof(t, h, http.MethodGet, "/api/v1/proof/allocation?member_id=m-2&month="+month, "", "m-1", "")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cross-member allocation = %d, want 403", rr.Code)
	}
}

func TestProofSolvencyNoPII(t *testing.T) {
	d, h := proofTestDeps(t)
	proofSeedContribution(t, d)

	// Any authenticated caller (member included) reads the snapshot.
	rr := doProof(t, h, http.MethodGet, "/api/v1/solvency/FUND2", "", "m-1", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("solvency = %d: %s", rr.Code, rr.Body.String())
	}
	var rep proof.SolvencyReport
	if err := json.Unmarshal(rr.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.FundID != "FUND2" || rep.AUMKobo != 1070000 || rep.ReceiptCount != 2 ||
		rep.ChainHeadHash == "" || !rep.ChainValid {
		t.Fatalf("solvency: %+v", rep)
	}
	// No member identifiers anywhere in the payload.
	if strings.Contains(rr.Body.String(), "m-1") || strings.Contains(rr.Body.String(), "member-rsa") {
		t.Fatalf("solvency leaks member identifiers: %s", rr.Body.String())
	}
	// Anonymous: 401.
	rr = doProof(t, h, http.MethodGet, "/api/v1/solvency/FUND2", "", "", "")
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous solvency = %d, want 401", rr.Code)
	}
}

func TestProofChainVerifyStaffOnly(t *testing.T) {
	d, h := proofTestDeps(t)
	proofSeedContribution(t, d)

	rr := doProof(t, h, http.MethodGet, "/api/v1/proof/chain/verify", "", "ops@pfa", "STAFF")
	if rr.Code != http.StatusOK {
		t.Fatalf("chain verify = %d: %s", rr.Code, rr.Body.String())
	}
	var rep proof.ChainReport
	if err := json.Unmarshal(rr.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if !rep.Valid || rep.Length != 2 {
		t.Fatalf("chain report: %+v", rep)
	}
	// Members are refused.
	rr = doProof(t, h, http.MethodGet, "/api/v1/proof/chain/verify", "", "m-1", "")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("member chain verify = %d, want 403", rr.Code)
	}
}

func TestProofBackfillIdempotent(t *testing.T) {
	d, h := proofTestDeps(t)
	// Post entries but mint NO receipts: backfill must mint all, then 0.
	d.openMemberAccounts("t1", "m-1")
	if _, err := d.moneyLedger().Post("t1", "payroll", "contrib:t1|emp|2026-03|m-1|770000", []ledger.Posting{
		{AccountID: "custody-cash", Debit: 770000}, {AccountID: "member-rsa:m-1", Credit: 770000},
	}); err != nil {
		t.Fatal(err)
	}

	rr := doProof(t, h, http.MethodPost, "/api/v1/proof/receipts:backfill", "", "ops@pfa", "STAFF")
	if rr.Code != http.StatusOK {
		t.Fatalf("backfill = %d: %s", rr.Code, rr.Body.String())
	}
	var out struct {
		Minted int               `json:"minted"`
		Chain  proof.ChainReport `json:"chain"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Minted != 1 || !out.Chain.Valid || out.Chain.Length != 1 {
		t.Fatalf("backfill: %+v", out)
	}
	// Re-run mints nothing.
	rr = doProof(t, h, http.MethodPost, "/api/v1/proof/receipts:backfill", "", "ops@pfa", "STAFF")
	json.Unmarshal(rr.Body.Bytes(), &out)
	if out.Minted != 0 {
		t.Fatalf("second backfill minted %d", out.Minted)
	}
	// Members are refused.
	rr = doProof(t, h, http.MethodPost, "/api/v1/proof/receipts:backfill", "", "m-1", "")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("member backfill = %d, want 403", rr.Code)
	}
}

func TestProofEventHandlerBridge(t *testing.T) {
	d, _ := proofTestDeps(t)
	h, ok := d.proofEventHandler()
	if !ok || h == nil {
		t.Fatal("proofEventHandler must be wired after the engine exists")
	}
	// The handler consumes a ledger.entry.posted envelope idempotently.
	d.openMemberAccounts("t1", "m-1")
	e, err := d.moneyLedger().Post("t1", "payroll", "contrib:t1|emp|2026-03|m-1|770000", []ledger.Posting{
		{AccountID: "custody-cash", Debit: 770000}, {AccountID: "member-rsa:m-1", Credit: 770000},
	})
	if err != nil {
		t.Fatal(err)
	}
	env := events.New(events.TopicLedgerPosted, "t1", e.ID, "ledger", ledger.PostedEventPayload(e))
	h(env)
	h(env) // redelivery
	if got := proofEngine.Receipts("t1"); len(got) != 1 {
		t.Fatalf("event handler minted %d receipts, want 1", len(got))
	}
}
