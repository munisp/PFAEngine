package main

// Wave-3 scheduler trigger surface: staff-gated operational job routes the
// cmd/scheduler service calls on cron ticks. Every job returns
// {job, started_at, summary}, is idempotent per cron tick, and records its
// run in the audit chain (SC-02) — no job ever skips errors silently.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	// --- Wave 13 Track F: annuity + autopay ---
	"github.com/munisp/pfaengine/internal/annuity"
	// --- end Wave 13 Track F: annuity + autopay ---
	"github.com/munisp/pfaengine/internal/autopay"
	"github.com/munisp/pfaengine/internal/blobstore"
	"github.com/munisp/pfaengine/internal/casemgmt"
	"github.com/munisp/pfaengine/internal/contribution"
	// --- Wave 13 Track C ---
	"github.com/munisp/pfaengine/internal/dataprotection"
	// --- end Wave 13 Track C ---
	"github.com/munisp/pfaengine/internal/fcy"
	"github.com/munisp/pfaengine/internal/grouplife"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/investment"
	// --- Wave 15 Track C: ISPO ---
	"github.com/munisp/pfaengine/internal/ispo"
	// --- end Wave 15 Track C: ISPO ---
	"github.com/munisp/pfaengine/internal/ledger"
	// --- Wave 16 Track C: TigerBeetle replay parity ---
	"github.com/munisp/pfaengine/internal/ledgerparity"
	// --- end Wave 16 Track C: TigerBeetle replay parity ---
	"github.com/munisp/pfaengine/internal/micropension"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/penalty"
	"github.com/munisp/pfaengine/internal/regfile"
	"github.com/munisp/pfaengine/internal/reporting"
	"github.com/munisp/pfaengine/internal/statement"
	"github.com/munisp/pfaengine/internal/store"
	// --- Wave 16 Track C: TigerBeetle replay parity ---
	"github.com/munisp/pfaengine/internal/tbgate"
	// --- end Wave 16 Track C: TigerBeetle replay parity ---
	"github.com/munisp/pfaengine/internal/vendors"
	wf "github.com/munisp/pfaengine/internal/workflow"
)

// Temporal enqueue for the retiree liveness campaign (Wave 5): when
// TEMPORAL_HOST_PORT is set the campaign tick ALSO starts
// LivenessCampaignWorkflow for durable tracking; when unset the direct
// in-process campaign remains the default and only path. The starter is a
// package-level lazy singleton so every campaign run reuses the cached
// client (dial failures are cached inside the starter — the direct path
// never pays for a down Temporal server).
var (
	campaignStarterOnce sync.Once
	campaignStarterVal  *wf.Starter
)

// campaignStarter returns the Temporal starter, or nil when
// TEMPORAL_HOST_PORT is unset (direct campaign is the default).
func campaignStarter() *wf.Starter {
	campaignStarterOnce.Do(func() { campaignStarterVal = wf.StarterFromEnv() })
	return campaignStarterVal
}

// jobResponse is the common envelope for every job-trigger route.
type jobResponse struct {
	Job       string    `json:"job"`
	StartedAt time.Time `json:"started_at"`
	Summary   any       `json:"summary"`
}

// writeJob writes the job envelope (and one audit-chain record so the
// scheduler's actions are themselves tamper-evident).
func (d *deps) writeJob(w http.ResponseWriter, tenant, job string, started time.Time, summary any) {
	d.audit.Append(audit.Record{
		TenantID: tenant, Actor: "scheduler", Action: "job." + job,
		EntityType: "job_run", EntityID: job, After: summary,
	})
	httpsrv.WriteJSON(w, http.StatusOK, jobResponse{Job: job, StartedAt: started, Summary: summary})
}

// jobRetireeCampaign handles POST /api/v1/jobs/retiree-campaign — the FR-108
// liveness campaign: members past the 12-month due date enter GRACE, members
// past due+3-month grace are SUSPENDED (and their next-of-kin notified per
// FR-513). Idempotent: re-running the same tick re-derives statuses from
// the liveness timestamps; only newly suspended retirees are reported.
//
// Wave 6 flip: when TEMPORAL_HOST_PORT is set the LivenessCampaignWorkflow
// becomes the EXECUTOR — this route enqueues it and returns; the workflow's
// RunRetireeCampaign activity calls this same route back with the
// X-Workflow-Executor: direct marker, which forces the direct in-process
// run (skipping the re-enqueue, so there is no recursion). The direct path
// remains when (a) TEMPORAL_HOST_PORT is unset, (b) the enqueue fails
// (logged, direct run continues), or (c) the executor marker is present.
// Exactly-once: the engine re-derives suspension/NOK state from liveness
// timestamps (a transition, not an event log), so an at-least-once
// activity retry or a direct+workflow double run converges to the same
// state — no double suspension, no double payroll effect.
func (d *deps) jobRetireeCampaign(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	executorDirect := r.Header.Get("X-Workflow-Executor") == "direct" ||
		r.URL.Query().Get("executor") == "direct"
	workflowID := ""
	if !executorDirect {
		if st := campaignStarter(); st != nil {
			if id, err := st.StartLivenessCampaign(r.Context(), tenant, started); err != nil {
				log.Printf("member-svc: retiree-campaign workflow enqueue failed (direct campaign continues): %v", err)
			} else {
				workflowID = id
			}
		}
	}
	// The workflow executes the campaign: acknowledge the enqueue and let
	// RunRetireeCampaign call back with the executor marker.
	if workflowID != "" {
		d.writeJob(w, tenant, "retiree-campaign", started, map[string]any{
			"as_of":       started,
			"executor":    "workflow",
			"workflow_id": workflowID,
		})
		return
	}
	executor := "direct"
	if executorDirect {
		executor = "workflow-callback"
	}
	dueSoon, suspended := d.retirees.Campaign(tenant, started)
	nok := d.retirees.NOKNotifications(tenant, started)
	if dueSoon == nil {
		dueSoon = []string{}
	}
	if suspended == nil {
		suspended = []string{}
	}
	if nok == nil {
		nok = []string{}
	}
	d.writeJob(w, tenant, "retiree-campaign", started, map[string]any{
		"as_of":            started,
		"executor":         executor,
		"due_soon_count":   len(dueSoon),
		"suspended_count":  len(suspended),
		"due_soon":         dueSoon,
		"suspended":        suspended,
		"nok_notify_count": len(nok),
		"nok_notify":       nok,
	})
}

// jobRetireePayrollRun handles POST /api/v1/jobs/retiree-payroll-run — the
// FR-403 monthly pension payroll: ACTIVE retirees are paid; SUSPENDED
// (liveness-lapsed) retirees are gated out. Money stays integer kobo.
func (d *deps) jobRetireePayrollRun(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	period := strings.TrimSpace(r.URL.Query().Get("period"))
	if period == "" {
		period = started.Format("2006-01")
	}
	if _, err := time.Parse("2006-01", period); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_PERIOD",
			errors.New("period must be YYYY-MM"))
		return
	}
	// Reconciliation counts: paid = ACTIVE, skipped = everyone else on the
	// tenant register (GRACE retirees are still payable per FR-108 grace).
	run := d.retirees.RunPayroll(tenant, period, started)
	skipped := len(d.retirees.List(tenant)) - run.Count
	if skipped < 0 {
		skipped = 0
	}
	d.writeJob(w, tenant, "retiree-payroll-run", started, map[string]any{
		"period":        period,
		"run_id":        run.ID,
		"paid_count":    run.Count,
		"skipped_count": skipped,
		"total_kobo":    run.Total,
	})
}

// buildStatement assembles one member's statement payload for a period —
// the shared core of statementJSON (on-demand, FR-501) and the batch
// statements-generate job. Money stays integer kobo end-to-end.
func (d *deps) buildStatement(tenant, memberID, period string) (statement.Payload, error) {
	p, ok := d.members.Person(memberID)
	if !ok {
		return statement.Payload{}, errors.New("member not found")
	}
	closing := d.ledger.Balance(rsaAccount(memberID))
	opening, txns := memberStatementActivity(d.ledger, rsaAccount(memberID), period)
	payload := statement.Payload{
		ID: "stmt-" + memberID + "-" + period, TenantID: tenant, RSAID: memberID,
		MemberName: p.FullName, RSAPIN: memberID, Period: period,
		OpeningBalance: opening, ClosingBalance: closing,
		Holdings: d.enrichedHoldings(memberID), Transactions: txns,
		GeneratedAt: time.Now().UTC(),
	}
	payload.VerifyCode = statement.Sign(d.stmtSecret, tenant, memberID, period, closing)
	return payload, nil
}

// statementDocKey is the idempotency/artifact key for a generated
// statement: one artifact per (tenant, member, period).
func statementDocKey(tenant, memberID, period string) string {
	return tenant + "|" + memberID + "|" + period
}

// jobStatementsGenerate handles POST /api/v1/jobs/statements-generate?period=
// YYYY-MM — batch statement generation for every member of the tenant. The
// payload logic is the statementJSON core; artifacts persist to the blob
// store when one is configured (statement PDF), and the run is idempotent
// per (member, period): already-generated statements are skipped, never
// duplicated.
func (d *deps) jobStatementsGenerate(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	period := strings.TrimSpace(r.URL.Query().Get("period"))
	if period == "" {
		period = started.Format("2006-01")
	}
	if _, err := time.Parse("2006-01", period); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_PERIOD",
			errors.New("period must be YYYY-MM"))
		return
	}
	generated, skipped := 0, 0
	failures := []map[string]string{}
	d.stmtJobsMu.Lock()
	if d.stmtJobs == nil { // test/dev deps may skip main()'s initialisation
		d.stmtJobs = map[string]bool{}
	}
	d.stmtJobsMu.Unlock()
	for _, p := range d.members.ListPersons(tenant) {
		key := statementDocKey(tenant, p.ID, period)
		d.stmtJobsMu.Lock()
		seen := d.stmtJobs[key]
		d.stmtJobsMu.Unlock()
		if seen {
			skipped++
			continue
		}
		payload, err := d.buildStatement(tenant, p.ID, period)
		if err != nil {
			failures = append(failures, map[string]string{
				"member_id": p.ID, "error": err.Error()})
			continue
		}
		// Durable artifact: the FR-501 PDF under the canonical blobstore
		// key. When no blob store is configured (dev/test) the in-memory
		// idempotency ledger below is the record.
		if d.blob != nil {
			pdf := statement.RenderPDF(payload)
			bkey, kerr := blobstore.Key(tenant, payload.ID, period+".pdf")
			if kerr != nil {
				failures = append(failures, map[string]string{
					"member_id": p.ID, "error": kerr.Error()})
				continue
			}
			if rc, gerr := d.blob.Get(r.Context(), bkey); gerr == nil {
				_ = rc.Close()
				skipped++
				d.stmtJobsMu.Lock()
				d.stmtJobs[key] = true
				d.stmtJobsMu.Unlock()
				continue
			}
			if perr := d.blob.Put(r.Context(), bkey, bytes.NewReader(pdf),
				int64(len(pdf)), "application/pdf"); perr != nil {
				failures = append(failures, map[string]string{
					"member_id": p.ID, "error": perr.Error()})
				continue
			}
		}
		d.stmtJobsMu.Lock()
		d.stmtJobs[key] = true
		d.stmtJobsMu.Unlock()
		generated++
	}
	d.writeJob(w, tenant, "statements-generate", started, map[string]any{
		"period":        period,
		"members":       generated + skipped + len(failures),
		"generated":     generated,
		"skipped":       skipped,
		"failure_count": len(failures),
		"failures":      failures,
	})
}

// jobAuditVerify handles POST /api/v1/jobs/audit-verify — recomputes the
// SC-02 WORM audit hash chain. On a break the response carries the first
// corrupt index AND a P1 compliance case is opened (dedup-merged while
// open) so tamper evidence can never go unnoticed.
func (d *deps) jobAuditVerify(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	events := d.audit.Events()
	tenantEntries := 0
	for _, e := range events {
		if e.TenantID == tenant {
			tenantEntries++
		}
	}
	badIdx, verr := d.audit.VerifyAt()
	summary := map[string]any{
		"entries":         tenantEntries,
		"chain_entries":   len(events),
		"ok":              verr == nil,
		"first_bad_index": badIdx,
	}
	// Wave 6: when the durable audit repo is attached, additionally verify
	// every tenant chain directly in Postgres (defence in depth — catches
	// tampering that bypassed this service's in-memory projection). A
	// durable break also opens the P1 case below.
	badTenant, badSeq, derr := d.audit.VerifyDB(r.Context())
	summary["durable_ok"] = derr == nil
	if derr != nil {
		summary["durable_bad_tenant"] = badTenant
		summary["durable_bad_seq"] = badSeq
		summary["durable_error"] = derr.Error()
		if verr == nil {
			verr = derr
		}
	}
	if verr != nil {
		summary["error"] = verr.Error()
		// Tamper evidence: open (or merge into) the compliance case so the
		// break is tracked to resolution. Dedup keeps repeat verifications
		// from flooding the queue while the case is open.
		c, merged, cerr := d.cases.Open(casemgmt.OpenInput{
			TenantID:    tenant,
			Type:        casemgmt.TypeKYCReview, // compliance queue
			Subject:     "Audit chain verification failed (SC-02 tamper evidence)",
			Description: fmt.Sprintf("audit.Verify failed: %v; first bad entry index %d of %d", verr, badIdx, len(events)),
			Source:      casemgmt.SourceAPI,
			Priority:    casemgmt.P1,
			Tags:        []string{"audit-chain", "tamper-evidence", "scheduler"},
			Actor:       "scheduler",
		})
		if cerr != nil {
			// Never swallow the error: the job itself fails loud.
			httpsrv.WriteError(w, http.StatusInternalServerError,
				"COMPLIANCE_CASE_FAILED", fmt.Errorf("audit chain broken (%v) and compliance case open failed: %w", verr, cerr))
			return
		}
		summary["compliance_case_id"] = c.ID
		summary["compliance_case_merged"] = merged
	}
	d.writeJob(w, tenant, "audit-verify", started, summary)
}

// jobFCYUSDReport handles POST /api/v1/jobs/fcy-usd-report?kind=daily|
// monthly&period=YYYY-MM-DD|YYYY-MM — the PenCom FCY Guidelines (Sep
// 2025) daily/monthly USD rendition for Fund VII accounts: account
// counts and closing sub-balances, window inflows/outflows, NFIU-
// reportable lodgments (>$10,000), BR-22 return activity, and the
// early-withdrawal tax remittances due (21-day PFC obligation). The
// rendition is deterministic (ledger journal + engine snapshots); when a
// blob store is configured the JSON + CSV artifacts persist under the
// canonical key (idempotent re-rendition per period).
func (d *deps) jobFCYUSDReport(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind == "" {
		kind = "daily"
	}
	period := strings.TrimSpace(r.URL.Query().Get("period"))
	var start, end time.Time
	switch kind {
	case "daily":
		if period == "" {
			period = started.Format("2006-01-02")
		}
		day, err := time.Parse("2006-01-02", period)
		if err != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_PERIOD",
				errors.New("daily period must be YYYY-MM-DD"))
			return
		}
		start, end = day, day.AddDate(0, 0, 1)
	case "monthly":
		if period == "" {
			period = started.Format("2006-01")
		}
		month, err := time.Parse("2006-01", period)
		if err != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_PERIOD",
				errors.New("monthly period must be YYYY-MM"))
			return
		}
		start, end = month, month.AddDate(0, 1, 0)
	default:
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_KIND",
			errors.New("kind must be daily or monthly"))
		return
	}

	// Window events come from the ledger journal (the deterministic money
	// record). Ref shape: fcy:{tenant}|{memberID}|{txid} ("returns" for the
	// BR-22 unapplied-funds legs); the memo discriminates the event kind.
	custody := fcyCustodyID(tenant)
	inWindow := func(t time.Time) bool { return !t.Before(start) && t.Before(end) }
	// Early-withdrawal tax assessed in the window, matched to withdrawal
	// events by member + amount (cap of 2 withdrawals/year makes the match
	// unambiguous in practice).
	remInWindow := map[string][]fcy.MemberTaxRemittance{}
	for _, tr := range d.fcy.TaxRemittances(tenant) {
		if inWindow(tr.WithdrawalAt) {
			remInWindow[tr.MemberID] = append(remInWindow[tr.MemberID], tr)
		}
	}
	matchTax := func(memberID string, amount int64) int64 {
		list := remInWindow[memberID]
		for i, tr := range list {
			if int64(tr.BaseCents) == amount {
				remInWindow[memberID] = append(list[:i], list[i+1:]...)
				return int64(tr.TaxCents)
			}
		}
		return 0
	}
	events := []reporting.FCYUSDEvent{}
	for _, e := range d.ledger.Entries() {
		if e.TenantID != tenant || !strings.HasPrefix(e.Reference, "fcy:") || !inWindow(e.PostedAt) {
			continue
		}
		parts := strings.Split(e.Reference, "|")
		memberID := ""
		if len(parts) == 3 {
			memberID = parts[1]
		}
		var amount int64
		var taxWithheld int64
		for _, p := range e.Postings {
			if p.AccountID == custody {
				amount = int64(p.Debit)
				if p.Credit > 0 {
					amount = int64(p.Credit)
				}
			}
			// Wave 9 withholding: withdrawal entries carry the withheld tax
			// as a credit to fcy-tax-payable:{tenant}; the custody leg is
			// then the NET payout, so gross = custody + withheld tax.
			if p.AccountID == fcyTaxPayableID(tenant) && p.Credit > 0 {
				taxWithheld = int64(p.Credit)
			}
		}
		// grossPayout reconstructs a withdrawal's gross amount and withheld
		// tax: withholding entries carry the tax leg so gross = custody
		// (net) + withheld; legacy (pre-withholding) entries posted the
		// gross payout with no tax leg — fall back to the remittance-record
		// match (only consulted for withdrawals).
		grossPayout := func() (gross, tax int64) {
			gross = amount + taxWithheld
			tax = taxWithheld
			if tax == 0 {
				tax = matchTax(memberID, gross)
			}
			return gross, tax
		}
		switch {
		case strings.HasPrefix(e.Memo, "FCY contribution "):
			events = append(events, reporting.FCYUSDEvent{
				Kind: reporting.FCYUSDContribution, AmountCents: amount,
				NFIUReportable: fcy.NFIUReportable(fcy.Cents(amount)),
			})
		case strings.HasPrefix(e.Memo, "FCY retirement withdrawal "):
			gross, tax := grossPayout()
			events = append(events, reporting.FCYUSDEvent{
				Kind: reporting.FCYUSDRetirementWithdrawal, AmountCents: gross,
				TaxCents: tax,
			})
		case strings.HasPrefix(e.Memo, "FCY withdrawal "):
			gross, tax := grossPayout()
			events = append(events, reporting.FCYUSDEvent{
				Kind: reporting.FCYUSDWithdrawal, AmountCents: gross,
				TaxCents: tax,
			})
		case strings.HasPrefix(e.Memo, "FCY return "):
			events = append(events, reporting.FCYUSDEvent{
				Kind: reporting.FCYUSDReturnInitiated, AmountCents: amount,
			})
		}
	}
	// Completed returns are engine-side (no ledger leg on completion).
	for _, ret := range d.fcy.Returns(tenant) {
		if ret.State == fcy.ReturnReturned && inWindow(ret.ReturnedAt) {
			events = append(events, reporting.FCYUSDEvent{
				Kind: reporting.FCYUSDReturnCompleted, AmountCents: int64(ret.AmountCents),
			})
		}
	}
	balances := []reporting.FCYUSDBalance{}
	for _, a := range d.fcy.Accounts(tenant) {
		balances = append(balances, reporting.FCYUSDBalance{
			RetirementCents: int64(a.Retirement), ContingentCents: int64(a.Contingent),
		})
	}
	taxes := []reporting.FCYUSDTaxRemittance{}
	for _, tr := range d.fcy.TaxRemittances(tenant) {
		taxes = append(taxes, reporting.FCYUSDTaxRemittance{
			TaxCents: int64(tr.TaxCents), DueAt: tr.DueAt, Remitted: tr.Remitted,
		})
	}
	rep := reporting.BuildFCYUSDReport(tenant, period, kind == "daily", started, balances, events, taxes)

	summary := map[string]any{"report": rep, "csv": string(rep.CSV())}
	// Durable artifacts (JSON + CSV) when the blob store is configured;
	// keyed per (code, period) so a re-run is an idempotent overwrite.
	if d.blob != nil {
		payload, _ := json.Marshal(rep)
		jkey, jerr := blobstore.Key(tenant, rep.Code+"-"+period, "json")
		ckey, kerr := blobstore.Key(tenant, rep.Code+"-"+period, "csv")
		if jerr != nil || kerr != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "BLOB_KEY_FAILED",
				fmt.Errorf("blob key: %v %v", jerr, kerr))
			return
		}
		if err := d.blob.Put(r.Context(), jkey, bytes.NewReader(payload), int64(len(payload)), "application/json"); err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "BLOB_PUT_FAILED", err)
			return
		}
		csv := rep.CSV()
		if err := d.blob.Put(r.Context(), ckey, bytes.NewReader(csv), int64(len(csv)), "text/csv"); err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "BLOB_PUT_FAILED", err)
			return
		}
		summary["json_artifact"] = jkey
		summary["csv_artifact"] = ckey
	}
	d.writeJob(w, tenant, "fcy-usd-report", started, summary)
}

// jobPenaltiesAccrue handles POST /api/v1/jobs/penalties-accrue?period=
// YYYY-MM — the scheduled trigger for the PRA 2014 s.11 late-remittance
// penalty accrual (BR-12). The posting is idempotent: one ledger charge per
// (employer, period, started overdue month), so a re-run only tops up newly
// accrued months and never double-charges. Money stays integer kobo.
func (d *deps) jobPenaltiesAccrue(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	period := strings.TrimSpace(r.URL.Query().Get("period"))
	if period == "" {
		period = started.Format("2006-01")
	}
	salaryPaid, err := monthEnd(period)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_PERIOD",
			errors.New("period must be YYYY-MM"))
		return
	}
	refs := ledgerReferences(d.ledger, "penalty:")
	employers, chargesPosted := 0, 0
	var totalDue, totalPenalty money.Kobo
	for _, alert := range d.recon.Defaults(tenant, period) {
		principal := alert.Scheduled - alert.Remitted
		arr := penalty.Arrears{
			EmployerID: alert.EmployerID, Principal: principal,
			SalaryPaid: salaryPaid, AsOf: started,
		}
		before := len(refs)
		if err := d.ensurePenaltyCharges(tenant, alert.EmployerID, period,
			principal, arr.MonthsOverdue(), refs); err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError,
				"PENALTY_POST_FAILED", err)
			return
		}
		chargesPosted += len(refs) - before
		employers++
		totalDue += principal
		totalPenalty += arr.Penalty(penalty.DefaultPenaltyBpsPerMonth)
	}
	d.writeJob(w, tenant, "penalties-accrue", started, map[string]any{
		"period":             period,
		"employers":          employers,
		"charges_posted":     chargesPosted,
		"total_due_kobo":     totalDue,
		"total_penalty_kobo": totalPenalty,
	})
}

// ---------------------------------------------------------------------------
// Wave 9 (G5 follow-up): securities-lending/repo MTM job + refund wiring.
// ---------------------------------------------------------------------------

// seclendMonitor lazily builds the process-singleton MTM Monitor (Sep-2025
// circular rule (d)). Tolerances are env-configurable basis points:
// SECLEND_PRICE_TOL_BPS (default 50 — price differential vs the
// independent mark) and SECLEND_RATE_TOL_BPS (default 25 — rate
// reasonability). A lazy singleton keeps the Wave-3 deps struct untouched.
var (
	seclendMonitorOnce sync.Once
	seclendMonitorVal  *investment.Monitor
)

func seclendMonitor() *investment.Monitor {
	seclendMonitorOnce.Do(func() {
		seclendMonitorVal = investment.NewMonitor(
			envBps("SECLEND_PRICE_TOL_BPS", 50),
			envBps("SECLEND_RATE_TOL_BPS", 25),
		)
	})
	return seclendMonitorVal
}

// envBps reads an int64 basis-point env var with a default.
func envBps(name string, def int64) int64 {
	if v := strings.TrimSpace(httpsrv.Getenv(name, "")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

// pfaCompensationPayableID is the per-tenant PFA liability account that
// funds seclend/repo MTM-breach compensation (Sep-2025 circular rule (e):
// the PFA refunds the affected RSA >= 300% of the price differential).
func pfaCompensationPayableID(tenant string) string { return "pfa-compensation-payable:" + tenant }

// seclendRefundRef is the deterministic idempotency reference for one
// posted MTM-breach refund: seclend-refund:{tenant}|{instructionID}. The
// ledger journal is the idempotency store — a replayed job never
// double-posts a refund.
func seclendRefundRef(tenant, instructionID string) string {
	return "seclend-refund:" + tenant + "|" + instructionID
}

// jobSecLendMTM handles POST /api/v1/jobs/seclend-mtm — the daily
// mark-to-market confirmation intake for repo / securities-lending
// agreements (Sep-2025 circular rule (d)). Every confirmation is recorded
// and assessed against the configured price/rate tolerances; each breach
// (rule (e)) emits a >=300% RefundInstruction that this job posts to the
// shared ledger — Dr pfa-compensation-payable:{tenant} / Cr
// member-rsa:{rsaID} — and mirrors into the WORM audit chain (NFR-05).
//
// Idempotent: confirmations are keyed by confirmation_id (default
// "{agreement_id}-{confirmed date}"); a replayed submission replays the
// original outcome and the refund posting dedupes on the deterministic
// ledger reference seclend-refund:{tenant}|{instructionID}. Fail-closed:
// a ledger posting failure aborts the run with 500 so the failed refund
// stays unposted and retryable — never silently skipped.
func (d *deps) jobSecLendMTM(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	var in struct {
		Confirmations []investment.MTMConfirmation `json:"confirmations"`
	}
	if r.ContentLength > 0 {
		if err := decode(r, &in); err != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
			return
		}
	}
	mon := seclendMonitor()
	refs := ledgerReferences(d.ledger, "seclend-refund:")
	recorded, breaches, posted, skipped := 0, 0, 0, 0
	refunds := []map[string]any{}
	for _, c := range in.Confirmations {
		if strings.TrimSpace(c.AgreementID) == "" {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_CONFIRMATION",
				errors.New("every confirmation requires an agreement_id"))
			return
		}
		if c.ConfirmedAt.IsZero() {
			c.ConfirmedAt = started
		}
		if c.ConfirmationID == "" {
			// Natural idempotency key: one daily confirmation per
			// agreement — a same-day re-run replays instead of re-emitting.
			c.ConfirmationID = c.AgreementID + "-" + c.ConfirmedAt.Format("2006-01-02")
		}
		recorded++
		ri, breached := mon.Record(tenant, c)
		if !breached {
			continue
		}
		breaches++
		ref := seclendRefundRef(tenant, ri.ID)
		entry := map[string]any{
			"instruction_id":      ri.ID,
			"agreement_id":        ri.AgreementID,
			"rsa_id":              ri.RSAID,
			"differential_kobo":   int64(ri.Differential),
			"refund_pct":          ri.RefundPct,
			"amount_kobo":         int64(ri.Amount),
			"rate_deviation_bps":  ri.RateDeviationBps,
			"reason":              ri.Reason,
			"ledger_reference":    ref,
			"ledger_entry_posted": false,
		}
		switch {
		case refs[ref]:
			skipped++ // already posted (idempotent replay)
			entry["ledger_entry_posted"] = true
		case ri.Amount > 0 && ri.RSAID != "":
			// Rule (e) money path: Dr PFA compensation payable (liability
			// the PFA funds) / Cr member RSA (the refund the member is
			// owed). Zero-amount (pure rate breach) or fund-level (no RSA)
			// instructions are audit-only so the breach is never silent.
			if err := d.moneyLedger().OpenAccount(ledger.Account{
				ID: pfaCompensationPayableID(tenant), TenantID: tenant,
				Name: "PFA seclend compensation payable " + tenant, Type: ledger.Liability, Currency: "NGN",
			}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
				httpsrv.WriteError(w, http.StatusInternalServerError, "REFUND_ACCOUNT_FAILED", err)
				return
			}
			e, err := d.moneyLedger().Post(tenant, "seclend MTM refund "+ri.ID, ref, []ledger.Posting{
				{AccountID: pfaCompensationPayableID(tenant), Debit: ri.Amount},
				{AccountID: rsaAccount(ri.RSAID), Credit: ri.Amount},
			})
			if err != nil {
				// Fail-closed: nothing skipped silently; the refund stays
				// unposted (no ledger ref) and the next run retries it.
				httpsrv.WriteError(w, http.StatusInternalServerError, "REFUND_POST_FAILED",
					fmt.Errorf("refund %s: %w", ri.ID, err))
				return
			}
			refs[ref] = true
			posted++
			entry["ledger_entry_posted"] = true
			entry["ledger_entry_id"] = e.ID
		}
		// WORM audit chain mirror (NFR-05): every breach instruction is
		// recorded, posted or not.
		d.audit.Append(audit.Record{
			TenantID: tenant, Actor: "scheduler", Action: "seclend.refund_instruction",
			EntityType: "seclend_refund", EntityID: ri.ID, After: ri,
		})
		refunds = append(refunds, entry)
	}
	d.writeJob(w, tenant, "seclend-mtm", started, map[string]any{
		"as_of":             started,
		"recorded":          recorded,
		"breaches":          breaches,
		"refunds_posted":    posted,
		"refunds_duplicate": skipped,
		"refunds":           refunds,
		"price_tol_bps":     envBps("SECLEND_PRICE_TOL_BPS", 50),
		"rate_tol_bps":      envBps("SECLEND_RATE_TOL_BPS", 25),
	})
}

// ---------------------------------------------------------------------------
// Wave 9 (G1 follow-up): PPP auto-conversion to the CPS (Sep-2025 PPP
// Guidelines). Periodic job, modelled on the retiree-campaign pattern.
// ---------------------------------------------------------------------------

// pppConversionSourceID is the per-tenant liability account funding the
// CPS credit on PPP auto-conversion: Dr ppp-conversion-source:{tenant} /
// Cr member-rsa:{memberID} moves the member's PPP balances onto their
// formal CPS RSA in one idempotent posting.
func pppConversionSourceID(tenant string) string { return "ppp-conversion-source:" + tenant }

// pppConversionRef is the deterministic idempotency reference for one
// member's PPP→CPS conversion posting.
func pppConversionRef(tenant, memberID string) string {
	return "ppp-cps-conversion:" + tenant + "|" + memberID
}

// jobPPPCPSConversion handles POST /api/v1/jobs/ppp-cps-conversion — the
// periodic Sep-2025 PPP auto-conversion check (FR-504 / BR-17). For every
// unconverted PPP account the job (1) records formal-sector remittances
// (micropension.Account.RecordFormalRemittance) observed on the shared
// ledger — the CPS contribution posting path is the employer-schedule
// journal (reference "contrib:…") crediting the member's RSA — and (2)
// converts accounts due (1 month of formal remittances) via ConvertToCPS,
// crediting the member's CPS RSA in the same idempotent ledger posting
// (reference ppp-cps-conversion:{tenant}|{memberID}). Everything is
// replay-safe: RecordFormalRemittance keeps the earliest timestamp,
// ConvertToCPS is a one-way flag, and the ledger reference blocks
// double-credit — a re-run is a no-op.
func (d *deps) jobPPPCPSConversion(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	refs := ledgerReferences(d.ledger, "ppp-cps-conversion:")
	entries := d.ledger.Entries()
	scanned, marked, convertedCount := 0, 0, 0
	conversions := []map[string]any{}
	for _, p := range d.members.ListPersons(tenant) {
		d.microMu.Lock()
		acct, ok := d.micro[p.ID]
		if !ok || acct.ConvertedToCPS {
			d.microMu.Unlock()
			continue
		}
		scanned++
		// (1) Formal-sector remittance observation: employer-schedule
		// contribution postings (the CPS contribution posting path) that
		// credit this member's RSA. Only the earliest remittance starts the
		// conversion clock (RecordFormalRemittance is idempotent).
		hadRemittance := !acct.FormalRemittanceSince.IsZero()
		rsa := rsaAccount(p.ID)
		for _, e := range entries {
			if e.TenantID != tenant || !strings.HasPrefix(e.Reference, "contrib:") {
				continue
			}
			for _, po := range e.Postings {
				if po.AccountID == rsa && po.Credit > 0 {
					acct.RecordFormalRemittance(e.PostedAt)
				}
			}
		}
		newlyMarked := !hadRemittance && !acct.FormalRemittanceSince.IsZero()
		if newlyMarked {
			marked++
		}
		convertedNow := false
		// (2) Auto-conversion once CPSConversionMonths of formal
		// remittances have elapsed. The balances are zeroed by the engine
		// and credited to the member's CPS RSA in one idempotent posting.
		if acct.DueForCPSConversion(started) {
			conv, converted, err := acct.ConvertToCPS(started)
			if err != nil {
				d.microMu.Unlock()
				httpsrv.WriteError(w, http.StatusInternalServerError, "PPP_CONVERSION_FAILED", err)
				return
			}
			if converted {
				ref := pppConversionRef(tenant, p.ID)
				total := conv.Contingent + conv.Retirement
				posted := false
				if !refs[ref] {
					if total > 0 {
						d.openMemberAccounts(tenant, p.ID) // idempotent
						if err := d.moneyLedger().OpenAccount(ledger.Account{
							ID: pppConversionSourceID(tenant), TenantID: tenant,
							Name: "PPP to CPS conversion source " + tenant, Type: ledger.Liability, Currency: "NGN",
						}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
							d.microMu.Unlock()
							httpsrv.WriteError(w, http.StatusInternalServerError, "PPP_CONVERSION_POST_FAILED", err)
							return
						}
						if _, err := d.moneyLedger().Post(tenant, "PPP auto-conversion to CPS "+p.ID, ref, []ledger.Posting{
							{AccountID: pppConversionSourceID(tenant), Debit: total},
							{AccountID: rsa, Credit: total},
						}); err != nil {
							d.microMu.Unlock()
							httpsrv.WriteError(w, http.StatusInternalServerError, "PPP_CONVERSION_POST_FAILED", err)
							return
						}
						posted = true
					}
					refs[ref] = true
				}
				d.audit.Append(audit.Record{
					TenantID: tenant, Actor: "scheduler", Action: "micropension.cps_converted",
					EntityType: "micropension_account", EntityID: p.ID,
					After: map[string]any{
						"conversion": conv, "ledger_reference": ref, "ledger_entry_posted": posted,
					},
				})
				conversions = append(conversions, map[string]any{
					"member_id":        p.ID,
					"contingent_kobo":  int64(conv.Contingent),
					"retirement_kobo":  int64(conv.Retirement),
					"converted_at":     conv.ConvertedAt,
					"ledger_reference": ref,
				})
				convertedCount++
				convertedNow = true
			}
		}
		// Wave 20 Track A (NFR-10): the mutated account (new remittance
		// clock and/or terminal CPS conversion) writes through to the
		// durable registry, snapshotted under the lock so the row never
		// races a live mutation. The repo upsert is guarded so a stale
		// save can never resurrect a converted account.
		var acctCopy micropension.Account
		changed := newlyMarked || convertedNow
		if changed {
			acctCopy = *acct
		}
		d.microMu.Unlock()
		if changed {
			d.persistMicroAccount(r.Context(), tenant, p.ID, acctCopy)
		}
	}
	d.writeJob(w, tenant, "ppp-cps-conversion", started, map[string]any{
		"as_of":                started,
		"accounts_scanned":     scanned,
		"remittances_recorded": marked,
		"converted":            convertedCount,
		"conversions":          conversions,
	})
}

// ---------------------------------------------------------------------------
// Wave 10 (Track B): CSSA annual-review breach alarm (Sep-2025
// shared-services circular). No money moves — breaches are compliance
// alarms mirrored into the WORM audit chain (NFR-05).
// ---------------------------------------------------------------------------

// jobCSSABreaches handles POST /api/v1/jobs/cssa-breaches — the daily scan
// for overdue annual CSSA policy reviews (regfile.CSSABreaches). Every
// breach is mirrored into the audit chain with the domain-contract action
// cssa.policy_review_overdue (actor "system", entity_type "cssa_policy")
// exactly like the seclend job mirrors its refund instructions — the
// engine itself stays audit-free. Re-running the same tick re-derives the
// same breach set from the policy state (deterministic; no ledger side
// effects), and the review route (RecordCSSAReview) clears the breach by
// advancing the deadline.
func (d *deps) jobCSSABreaches(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	breaches := d.regfile.CSSABreaches(tenant, started)
	entries := []map[string]any{}
	for _, b := range breaches {
		d.audit.Append(audit.Record{
			TenantID: tenant, Actor: "system", Action: regfile.AuditActionCSSAReviewOverdue,
			EntityType: "cssa_policy", EntityID: b.PolicyID, After: b,
		})
		entries = append(entries, map[string]any{
			"rule":      b.Rule,
			"policy_id": b.PolicyID,
			"detail":    b.Detail,
			"due":       b.Due,
		})
	}
	d.writeJob(w, tenant, "cssa-breaches", started, map[string]any{
		"as_of":         started,
		"policies":      len(d.regfile.CSSAPolicies(tenant)),
		"breach_count":  len(breaches),
		"breaches":      entries,
		"audit_mirrors": len(breaches),
	})
}

// ---------------------------------------------------------------------------
// Wave 12 (Track B): PRA 2014 s.4(5) group-life expiry sweep. The register
// lives in internal/grouplife (engine) + internal/store.GroupLifeRepo
// (db/migrations/0025_group_life.sql); the employer-portal routes serve the
// register UX. This job is the daily cron trigger (SCHED_GROUP_LIFE_SWEEP,
// 05:29). No money moves — expiries are compliance transitions mirrored
// into the WORM audit chain (NFR-05).
// ---------------------------------------------------------------------------

// groupLifeEngine lazily builds the process-singleton group-life register
// (mirroring the seclendMonitor pattern, which keeps the Wave-3 deps struct
// untouched). Postgres write-through attaches when DATABASE_URL is set; the
// engine is in-memory otherwise (dev/test). The employer-portal attaches
// the same table in its process, so the DB is the shared state between the
// sweep (here) and the register routes (portal) — both Restore DB-wins.
var (
	groupLifeOnce sync.Once
	groupLifeVal  *grouplife.Engine
	// groupLifeRestored tracks lazy per-tenant rehydration of the sweep
	// engine (policies registered via the portal land here DB-wins).
	groupLifeRestoreMu sync.Mutex
	groupLifeRestored  = map[string]bool{}
)

func groupLifeEngine() *grouplife.Engine {
	groupLifeOnce.Do(func() {
		groupLifeVal = grouplife.NewEngine()
		if dsn := httpsrv.Getenv("DATABASE_URL", ""); dsn != "" {
			db, err := store.Open(context.Background(), dsn)
			if err != nil {
				log.Printf("member-svc: group-life store open failed (in-memory register): %v", err)
				return
			}
			groupLifeVal.AttachRepo(store.NewGroupLifeRepo(db))
			log.Printf("member-svc: group-life register persists to Postgres (0025_group_life)")
		}
	})
	return groupLifeVal
}

// groupLifeEnsureRestored lazily rehydrates a tenant's register into the
// sweep engine (idempotent per tenant; a restore failure retries on the
// next tick — fail-loud in the logs, never silently skipped).
func groupLifeEnsureRestored(ctx context.Context, eng *grouplife.Engine, tenant string) {
	groupLifeRestoreMu.Lock()
	done := groupLifeRestored[tenant]
	groupLifeRestoreMu.Unlock()
	if done {
		return
	}
	if err := eng.Restore(ctx, tenant); err != nil {
		log.Printf("member-svc: group-life restore %s: %v", tenant, err)
		return
	}
	groupLifeRestoreMu.Lock()
	groupLifeRestored[tenant] = true
	groupLifeRestoreMu.Unlock()
}

// groupLifeTemplates are registered on the notify service at sweep time
// (same pattern as retiree.GenerateAwarenessCampaign). These are INTERNAL
// OPS alarms (like sla-alarm), not member-facing notices: member-svc holds
// no employer contact, so the recipient is the compliance-ops mailbox and
// the employer reference is a template variable. Ops should mirror these
// templates into cmd/notification's registry when the templated-
// notification service owns dispatch — required vars:
//
//	employer_id, policy_number, expires_on, tenant
var groupLifeTemplates = []notify.Template{
	{ID: "group-life-expired", Channel: notify.Email, Name: "group_life_expired", Version: 1,
		Body: "[GROUP LIFE EXPIRED] Employer {{employer_id}} (tenant {{tenant}}): group life policy {{policy_number}} " +
			"lapsed on {{expires_on}}. PRA 2014 s.4(5) cover is no longer evidenced — employer degrades COMPLIANT→WATCH " +
			"pending renewal; PCC eligibility check now fails closed for this employer."},
	{ID: "group-life-renewal-due", Channel: notify.Email, Name: "group_life_renewal_due", Version: 1,
		Body: "[GROUP LIFE RENEWAL DUE] Employer {{employer_id}} (tenant {{tenant}}): group life policy {{policy_number}} " +
			"expires on {{expires_on}}. Chase renewal before lapse — PRA 2014 s.4(5) requires continuous cover."},
}

// groupLifeOpsRecipient is the internal compliance-ops mailbox the sweep
// alarms go to (member-svc holds no employer contact; the employer
// reference rides in the template vars). Configurable for deployments that
// route ops mail elsewhere.
func groupLifeOpsRecipient() string {
	if v := strings.TrimSpace(httpsrv.Getenv("GROUP_LIFE_OPS_EMAIL", "")); v != "" {
		return v
	}
	return "compliance-ops"
}

// jobGroupLifeSweep handles POST /api/v1/jobs/group-life-sweep — the daily
// PRA 2014 s.4(5) group-life expiry sweep. grouplife.Engine.ExpireSweep
// flips ACTIVE policies past expires_on to EXPIRED and RETURNS the newly
// expired set (the engine itself never touches employer state — no
// cross-service writes from the domain package). For every expired policy
// this job then:
//
//  1. mirrors grouplife.policy_expired into the WORM audit chain
//     (actor "system", entity_type "group_life_policy" — the same
//     domain-contract mirror style as the cssa-breaches job);
//  2. emits the compliance effect: employer.compliance_degraded
//     COMPLIANT→WATCH with reason group_life_expired. DEFAULTING stays a
//     manual staff decision — a lapsed group-life premium is not a missed
//     remittance. The employer-portal realises the in-memory state flip on
//     its read paths off the shared DB state (DB-wins Restore); there is
//     deliberately no cross-service API for the portal's compliance map;
//  3. notifies compliance-ops via the templated notify service (best-
//     effort: a notify failure is counted, never fatal, never silent).
//
// Idempotent: ExpireSweep is a one-way transition, so a re-run transitions
// nothing twice and re-derives the same renewal-due window. Renewal-due
// policies (expiring within GROUP_LIFE_RENEWAL_DAYS, default 30) are
// reported and notified but never transitioned.
func (d *deps) jobGroupLifeSweep(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	eng := groupLifeEngine()
	groupLifeEnsureRestored(r.Context(), eng, tenant)

	expired := eng.ExpireSweep(tenant, started)
	renewalDays := 30
	if v := strings.TrimSpace(httpsrv.Getenv("GROUP_LIFE_RENEWAL_DAYS", "")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			renewalDays = n
		}
	}
	renewals := eng.RenewalDue(tenant, renewalDays, started)

	expiredEntries := []map[string]any{}
	notified, notifyFailed := 0, 0
	sendAlarm := func(templateID string, p grouplife.Policy) {
		if d.notify == nil {
			return
		}
		for _, t := range groupLifeTemplates {
			d.notify.RegisterTemplate(t)
		}
		_, err := d.notify.Send(tenant, templateID, groupLifeOpsRecipient(), map[string]string{
			"employer_id":   p.EmployerID,
			"policy_number": p.PolicyNumber,
			"expires_on":    p.ExpiresOn.Format("2006-01-02"),
			"tenant":        tenant,
		})
		if err != nil {
			notifyFailed++
			log.Printf("member-svc: group-life notify %s for policy %s: %v", templateID, p.ID, err)
			return
		}
		notified++
	}
	for _, p := range expired {
		d.audit.Append(audit.Record{
			TenantID: tenant, Actor: "system", Action: "grouplife.policy_expired",
			EntityType: "group_life_policy", EntityID: p.ID, After: p,
		})
		// Compliance effect (deliverable: the engine RETURNS the affected
		// employers; the job emits the audit/event). The portal applies the
		// in-memory COMPLIANT→WATCH flip off the shared DB state.
		d.audit.Append(audit.Record{
			TenantID: tenant, Actor: "system", Action: "employer.compliance_degraded",
			EntityType: "employer", EntityID: p.EmployerID,
			After: map[string]any{
				"from": "COMPLIANT", "to": "WATCH",
				"reason": "group_life_expired", "policy_id": p.ID,
				"note": "PRA 2014 s.4(5) group-life policy lapsed; DEFAULTING stays manual",
			},
		})
		sendAlarm("group-life-expired", p)
		expiredEntries = append(expiredEntries, map[string]any{
			"policy_id":     p.ID,
			"employer_id":   p.EmployerID,
			"policy_number": p.PolicyNumber,
			"expired_on":    p.ExpiresOn.Format("2006-01-02"),
		})
	}
	renewalEntries := []map[string]any{}
	for _, p := range renewals {
		sendAlarm("group-life-renewal-due", p)
		renewalEntries = append(renewalEntries, map[string]any{
			"policy_id":     p.ID,
			"employer_id":   p.EmployerID,
			"policy_number": p.PolicyNumber,
			"expires_on":    p.ExpiresOn.Format("2006-01-02"),
		})
	}
	d.writeJob(w, tenant, "group-life-sweep", started, map[string]any{
		"as_of":               started,
		"expired_count":       len(expired),
		"expired":             expiredEntries,
		"renewal_window_days": renewalDays,
		"renewals_due_count":  len(renewals),
		"renewals_due":        renewalEntries,
		"audit_mirrors":       len(expired) * 2,
		"notified":            notified,
		"notify_failed":       notifyFailed,
	})
}

// ---------------------------------------------------------------------------
// # --- Wave 13 Track D: autopay + activation ---
// C1 funded-account activation: (1) the daily standing micro-debit run
// (autopay plans execute through the existing instant-rail seam) and (2)
// the weekly unfunded-PPP-account activation sweep. Plan/mandate state
// lives in internal/autopay (engine) + internal/store.AutopayRepo
// (db/migrations/0029_autopay.sql); the self-service routes live in
// routes_autopay.go. No money moves here: a due plan creates one INSTANT
// TOP-UP (the idempotency/audit anchor) and settlement rides the Wave-10
// signed instant-rail webhook path (routes_webhooks.go) with the existing
// recon/settlement fallback — the run's deterministic reference
// autopay:{plan}|{yyyymmdd} is the webhook/recon anchor end-to-end.
// ---------------------------------------------------------------------------

// autopayEngine lazily builds the process-singleton standing-debit engine
// (mirroring the groupLifeEngine pattern, which keeps the Wave-3 deps
// struct untouched). Postgres write-through attaches when DATABASE_URL is
// set; the engine is in-memory otherwise (dev/test). The self-service
// routes (routes_autopay.go) share the same engine, and the DB is the
// shared state between replicas — both Restore DB-wins.
var (
	autopayOnce sync.Once
	autopayVal  *autopay.Engine
)

func autopayEngine() *autopay.Engine {
	autopayOnce.Do(func() {
		autopayVal = autopay.NewEngine()
		if dsn := httpsrv.Getenv("DATABASE_URL", ""); dsn != "" {
			db, err := store.Open(context.Background(), dsn)
			if err != nil {
				log.Printf("member-svc: autopay store open failed (in-memory engine): %v", err)
				return
			}
			autopayVal.AttachRepo(store.NewAutopayRepo(db))
			log.Printf("member-svc: autopay register persists to Postgres (0029_autopay)")
		}
	})
	return autopayVal
}

// autopayEnsureRestored lazily rehydrates a tenant's plans/runs into the
// engine (idempotent per tenant; a restore failure retries on the next
// touch — fail-loud in the logs, never silently skipped).
func autopayEnsureRestored(ctx context.Context, eng *autopay.Engine, tenant string) {
	if eng.Restored(tenant) {
		return
	}
	if err := eng.Restore(ctx, tenant); err != nil {
		log.Printf("member-svc: autopay restore %s: %v", tenant, err)
	}
}

// jobAutopayRun handles POST /api/v1/jobs/autopay-run — the daily standing
// micro-debit run (cron SCHED_AUTOPAY_RUN, 06:11). Two phases:
//
//  1. RECONCILE: every INITIATED run is settled from the shared instant
//     top-up store — settlement lands there via the Wave-10 signed
//     instant-rail webhook (HMAC-verified) or the recon fallback. A
//     CONFIRMED top-up marks the run SETTLED (fail_count resets); a
//     FAILED top-up marks it FAILED and counts toward the auto-pause
//     threshold (3 consecutive failures PAUSE the plan — documented in
//     internal/autopay).
//  2. EXECUTE: for each due plan (ACTIVE, next_run_on <= today) the job
//     records one run (idempotent per plan+run_on — the PK is the
//     double-debit guard), advances the schedule (missed days SKIP,
//     never catch up), and initiates one instant top-up through the
//     configured rail seam with the deterministic reference
//     autopay:{plan}|{yyyymmdd}. Fail-closed: an UNCONFIGURED rail
//     records the run FAILED with reason RAIL_UNCONFIGURED and does NOT
//     count toward auto-pause (a platform credential gap must never
//     pause the member's mandate); a rail initiation ERROR records
//     FAILED and counts.
//
// Idempotent re-run safe: due plans are consumed (schedule advanced) and
// RecordRun dedupes per plan+due-date, so a same-day replay is a no-op
// (skipped), never a duplicate debit.
func (d *deps) jobAutopayRun(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	eng := autopayEngine()
	autopayEnsureRestored(r.Context(), eng, tenant)

	// Phase 1: settle INITIATED runs off the instant store (the Wave-10
	// webhook + recon fallback write the terminal state there).
	reconciled := 0
	for _, run := range eng.RunsByStatus(tenant, autopay.RunInitiated) {
		tp, ok := instantTopups.ByReference(run.InstantRef)
		if !ok || tp.Status == contribution.InstantPending {
			continue
		}
		var err error
		switch tp.Status {
		case contribution.InstantConfirmed:
			_, _, err = eng.MarkSettled(tenant, run.PlanID, run.RunOn, started)
		case contribution.InstantFailed:
			reason := tp.FailureReason
			if reason == "" {
				reason = "rail reported the collection failed"
			}
			_, _, err = eng.MarkFailed(tenant, run.PlanID, run.RunOn, started, reason, true)
		}
		if err != nil {
			log.Printf("member-svc: autopay reconcile %s: %v", run.InstantRef, err)
			continue
		}
		reconciled++
	}

	// Phase 2: execute due plans.
	due := eng.DuePlans(tenant, started)
	initiated, failedRail, failedOther, skipped, autoPaused := 0, 0, 0, 0, 0
	runs := []map[string]any{}
	for _, plan := range due {
		runOn := plan.NextRunOn
		run, created, err := eng.RecordRun(tenant, plan.ID, runOn, plan.AmountKobo)
		if err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "AUTOPAY_RUN_FAILED", err)
			return
		}
		if !created {
			skipped++ // idempotent replay of a crashed/retried tick
			continue
		}
		// Advance the schedule regardless of the initiation outcome below:
		// missed days are skipped, never caught up (engine docs) — and a
		// crash after this point never re-debits the same due date.
		if _, err := eng.AdvanceNextRun(tenant, plan.ID, started); err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "AUTOPAY_ADVANCE_FAILED", err)
			return
		}
		entry := map[string]any{
			"plan_id": plan.ID, "member_id": plan.MemberID,
			"run_on": run.RunOn.Format("2006-01-02"), "instant_ref": run.InstantRef,
			"amount_kobo": int64(plan.AmountKobo), "rail": plan.Rail,
		}
		rail, ok := instantRails()[plan.Rail]
		if !ok {
			// Fail-closed (never a mock success): the run is recorded
			// FAILED with reason RAIL_UNCONFIGURED and — per the documented
			// policy — does NOT count toward the auto-pause threshold.
			reason := "RAIL_UNCONFIGURED: rail " + plan.Rail + " not configured (set " + railEnvHint(plan.Rail) + ")"
			if _, _, err := eng.MarkFailed(tenant, plan.ID, runOn, started, reason, false); err != nil {
				log.Printf("member-svc: autopay mark-failed %s: %v", run.InstantRef, err)
			}
			entry["status"] = string(autopay.RunFailed)
			entry["failure_reason"] = reason
			failedRail++
			runs = append(runs, entry)
			continue
		}
		// Paystack requires an email; the member's registry email is
		// preferred, with the documented deterministic placeholder.
		email := plan.MemberID + "@autopay.local"
		if p, ok := d.members.Person(plan.MemberID); ok && p.Email != "" {
			email = p.Email
		}
		if _, err := instantHTTP(rail, vendors.RailRequest{
			Reference: run.InstantRef, Amount: plan.AmountKobo,
			MemberID: plan.MemberID, Email: email,
		}); err != nil {
			_, upd, merr := eng.MarkFailed(tenant, plan.ID, runOn, started, err.Error(), true)
			if merr != nil {
				log.Printf("member-svc: autopay mark-failed %s: %v", run.InstantRef, merr)
			}
			entry["status"] = string(autopay.RunFailed)
			entry["failure_reason"] = err.Error()
			if upd.Status == autopay.Paused {
				autoPaused++
				entry["auto_paused"] = true
			}
			failedOther++
			runs = append(runs, entry)
			continue
		}
		// Anchor the top-up in the shared instant store so the Wave-10
		// webhook settles this run (ref = webhook/recon anchor). The
		// rail instruction itself is re-derivable from the reference;
		// the member-facing channel renders it on demand.
		instantTopups.Put(contribution.InstantTopup{
			Reference: run.InstantRef, TenantID: tenant, MemberID: plan.MemberID,
			Rail: plan.Rail, Amount: plan.AmountKobo,
			Status: contribution.InstantPending, InitiatedAt: started,
		}, run.InstantRef)
		entry["status"] = string(autopay.RunInitiated)
		initiated++
		runs = append(runs, entry)
		d.audit.Append(audit.Record{TenantID: tenant, Actor: "scheduler",
			Action: "autopay.run_initiated", EntityType: "autopay_run", EntityID: run.InstantRef,
			After: map[string]any{
				"plan_id": plan.ID, "member_id": plan.MemberID,
				"amount_kobo": int64(plan.AmountKobo), "rail": plan.Rail,
				"run_on": run.RunOn.Format("2006-01-02"),
			}})
	}
	d.writeJob(w, tenant, "autopay-run", started, map[string]any{
		"as_of":       started,
		"reconciled":  reconciled,
		"plans_due":   len(due),
		"initiated":   initiated,
		"failed_rail": failedRail,
		"failed":      failedOther,
		"auto_paused": autoPaused,
		"skipped":     skipped,
		"runs":        runs,
	})
}

// pppActivationTemplates are registered on the notify service at sweep
// time (same pattern as groupLifeTemplates). The nudge is member-facing
// on WhatsApp (the mass-market informal-sector channel, INT-07). Ops
// should mirror the template into cmd/notification's registry when the
// templated-notification service owns dispatch — required vars:
//
//	member, ref, days, tenant
var pppActivationTemplates = []notify.Template{
	{ID: "ppp-activation", Channel: notify.WhatsApp, Name: "ppp_activation", Version: 1,
		Body: "Hello {{member}}, your Personal Pension Plan ({{ref}}) was opened over {{days}} days ago but has " +
			"no contribution yet. Start small — from just ₦100 you can fund it instantly in the app (Top Up: card, " +
			"OPay or bank transfer) or set up a standing micro-debit (autopay) so a small amount moves automatically " +
			"every day, week or month. Every kobo counts toward your retirement."},
}

// pppActivationDays is the inactivity threshold for the activation sweep
// (env PPP_ACTIVATION_DAYS, default 30).
func pppActivationDays() int {
	if v := strings.TrimSpace(httpsrv.Getenv("PPP_ACTIVATION_DAYS", "")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 30
}

// pppNudgeWeek is the ISO-week idempotency key for one sweep nudge.
func pppNudgeWeek(at time.Time) string {
	y, w := at.ISOWeek()
	return fmt.Sprintf("%04d-W%02d", y, w)
}

// jobPPPActivationSweep handles POST /api/v1/jobs/ppp-activation-sweep —
// the weekly unfunded-account activation nudge (cron
// SCHED_PPP_ACTIVATION, 06:41 Mondays; C1: ~7.6% of PPP RSAs are funded).
//
// INACTIVITY HEURISTIC (documented): the micropension package exposes no
// tenant-wide read seam, so — mirroring the ppp-cps-conversion job — the
// sweep walks the tenant's member registry and inspects each member's
// micropension.Account directly (member-svc holds the account map). An
// account is UNFUNDED when its contribution ledger is empty (zero
// contributions ever), INACTIVE >= N days when it was opened on or
// before now-N (PPP_ACTIVATION_DAYS, default 30); legacy accounts with
// no opening timestamp are treated as inactive (the nudge is
// non-destructive). CPS-converted accounts are excluded.
//
// Every nudge goes out on the ppp-activation WhatsApp template (vars
// member/ref/days/tenant) and is mirrored into the WORM audit chain
// (action ppp.activation_nudge, entity micropension_account). Idempotent
// per account+ISO-week: the audit chain itself is the dedupe ledger
// (survives restarts when the durable audit repo is attached) — a
// re-run the same week skips the account as a duplicate.
func (d *deps) jobPPPActivationSweep(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	days := pppActivationDays()
	week := pppNudgeWeek(started)
	cutoff := started.AddDate(0, 0, -days)

	// Weekly dedupe from the WORM audit chain (engine-level, documented).
	nudgedBefore := map[string]bool{}
	for _, e := range d.audit.Events() {
		if e.TenantID == tenant && e.Action == "ppp.activation_nudge" {
			nudgedBefore[e.EntityID] = true
		}
	}

	if d.notify != nil {
		for _, t := range pppActivationTemplates {
			d.notify.RegisterTemplate(t)
		}
	}
	scanned, eligible, sent, duplicates, notifyFailed := 0, 0, 0, 0, 0
	nudges := []map[string]any{}
	for _, p := range d.members.ListPersons(tenant) {
		d.microMu.Lock()
		acct, ok := d.micro[p.ID]
		d.microMu.Unlock()
		if !ok || acct.ConvertedToCPS {
			continue // not a PPP account (or already converted to the CPS)
		}
		scanned++
		if len(acct.Ledger) != 0 {
			continue // funded: at least one contribution on record
		}
		if len(acct.Withdrawals) != 0 {
			// Wave 14 Track B boot-restore shell: the account carries the
			// durable 24h payout SLA register but the in-memory balances/
			// ledger have not re-materialised — a member with withdrawals
			// demonstrably funded the account, so it is never an
			// activation-nudge candidate.
			continue
		}
		if !acct.OpenedAt.IsZero() && acct.OpenedAt.After(cutoff) {
			continue // opened too recently to be inactive
		}
		eligible++
		ref := p.ID + "|" + week
		if nudgedBefore[ref] {
			duplicates++
			continue
		}
		to := p.Phone
		if to == "" {
			to = p.Email
		}
		if to == "" {
			to = p.ID // documented fallback: the member id as the channel address
		}
		entry := map[string]any{"member_id": p.ID, "to": to, "week": week}
		notified := false
		if d.notify == nil {
			entry["note"] = "notify service unconfigured"
		} else if _, err := d.notify.Send(tenant, "ppp-activation", to, map[string]string{
			"member": p.FullName, "ref": p.ID, "days": strconv.Itoa(days), "tenant": tenant,
		}); err != nil {
			notifyFailed++
			entry["error"] = err.Error()
			log.Printf("member-svc: ppp-activation notify %s: %v", p.ID, err)
		} else {
			notified = true
			sent++
		}
		entry["notified"] = notified
		// WORM audit per nudge (also the weekly dedupe anchor).
		d.audit.Append(audit.Record{TenantID: tenant, Actor: "scheduler",
			Action: "ppp.activation_nudge", EntityType: "micropension_account", EntityID: ref,
			After: map[string]any{
				"member_id": p.ID, "to": to, "week": week,
				"inactive_days": days, "notified": notified,
			}})
		nudges = append(nudges, entry)
	}
	d.writeJob(w, tenant, "ppp-activation-sweep", started, map[string]any{
		"as_of":             started,
		"week":              week,
		"inactive_days":     days,
		"accounts_scanned":  scanned,
		"eligible":          eligible,
		"nudged":            sent,
		"notify_failed":     notifyFailed,
		"skipped_duplicate": duplicates,
		"nudges":            nudges,
	})
}

// ---------------------------------------------------------------------------
// --- Wave 13 Track C ---
// NDPA 2023 + GAID 2025 annual compliance audit-return reminder and the
// PenCom Revised ICT Guidelines annual VAPT cadence check. Cron
// SCHED_DP_AUDIT_RETURN (default "3 7 1 3 *" — Mar 1 07:03, thirty days
// before the 31 March filing deadline). The register lives in
// internal/dataprotection (engine) + internal/store.DPRepo
// (db/migrations/0028_dataprotection.sql); reminders mirror into the WORM
// audit chain and notify compliance-ops (best-effort, never fatal).
// ---------------------------------------------------------------------------

// dpReminderTemplates are registered on the notify service at reminder
// time (same pattern as the group-life sweep). These are INTERNAL OPS
// alarms: the recipient is the compliance-ops mailbox (DP_OPS_EMAIL).
// Required vars:
//
//	year, due, ref, tenant (audit return)
//	engagement_id, vendor, last_completed, cadence_due_by, tenant (VAPT)
var dpReminderTemplates = []notify.Template{
	{ID: "dp-audit-return-due", Channel: notify.Email, Name: "dp_audit_return_due", Version: 1,
		Body: "[NDPC AUDIT RETURN DUE] Tenant {{tenant}}: the {{year}} annual NDPC compliance audit return " +
			"(GAID 2025) is due {{due}}. File with the NDPC and record the reference via " +
			"POST /api/v1/compliance/audit-returns/{{year}}/submit."},
	{ID: "dp-audit-return-overdue", Channel: notify.Email, Name: "dp_audit_return_overdue", Version: 1,
		Body: "[NDPC AUDIT RETURN OVERDUE] Tenant {{tenant}}: the {{year}} annual NDPC compliance audit " +
			"return was due {{due}} and is UNSUBMITTED — this is a filing breach under GAID 2025."},
	{ID: "dp-vapt-annual-overdue", Channel: notify.Email, Name: "dp_vapt_annual_overdue", Version: 1,
		Body: "[VAPT ANNUAL CADENCE OVERDUE] Tenant {{tenant}}: last completed independent external VAPT " +
			"engagement {{engagement_id}} ({{vendor}}, completed {{last_completed}}) predates the 12-month " +
			"cadence (due by {{cadence_due_by}}) required by the PenCom Revised ICT Guidelines — commission " +
			"a new engagement and report the security status to PenCom."},
	{ID: "dp-vapt-never-completed", Channel: notify.Email, Name: "dp_vapt_never_completed", Version: 1,
		Body: "[VAPT NEVER COMPLETED] Tenant {{tenant}}: no completed independent external VAPT engagement " +
			"is on record — the PenCom Revised ICT Guidelines require an annual test. Commission one now."},
}

// dpOpsRecipient is the internal compliance-ops mailbox these reminders go
// to (member-svc holds no DPO contact guarantee; the details ride in the
// template vars). Configurable for deployments routing ops mail elsewhere.
func dpOpsRecipient() string {
	if v := strings.TrimSpace(httpsrv.Getenv("DP_OPS_EMAIL", "")); v != "" {
		return v
	}
	return "compliance-ops"
}

// jobDPAnnualReminder handles POST /api/v1/jobs/dp-annual-reminder — the
// annual (Mar 1, 07:03) NDPA/VAPT compliance reminder. It:
//
//  1. opens the current filing year's NDPC audit return when missing
//     (year = started.Year()-1, due 31 March of started.Year());
//  2. flags every unsubmitted return due within 30 days or overdue —
//     each flagged return mirrors dataprotection.audit_return_reminder
//     into the WORM audit chain and notifies compliance-ops;
//  3. flags the VAPT annual cadence when the last completed engagement
//     is older than 12 months (or none exists) — mirrored as
//     dataprotection.vapt_annual_overdue plus the ops notification.
//
// Idempotent per cron tick: the reminder audit mirrors re-derive the same
// set (a re-run adds a fresh WORM record — the evidence trail of repeated
// reminders), while the ops notification is de-duplicated per
// (tenant, kind, entity, due) per process so a manual double-trigger does
// not spam the mailbox.
func (d *deps) jobDPAnnualReminder(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	eng := d.dpEngine()
	// Open the current filing year's return (idempotent) so the reminder
	// fires even when staff never registered the row.
	currentYear := started.Year() - 1
	if _, err := eng.EnsureAuditReturn(tenant, "scheduler", currentYear); err != nil {
		log.Printf("member-svc: dp annual reminder: ensure audit return %d: %v", currentYear, err)
	}
	due := eng.AuditReturnsDue(tenant, started, 30*24*time.Hour)
	lastVAPT, vaptOverdue, vaptNever := eng.VAPTOverdue(tenant, started)

	notified, notifyFailed := 0, 0
	sendReminder := func(key, templateID string, vars map[string]string) {
		if d.notify == nil {
			return
		}
		// Per-process de-dup: a repeated trigger in the same process does
		// not re-send the identical reminder (the WORM mirror still
		// records every run).
		d.dpReminderMu.Lock()
		if d.dpReminderSent == nil {
			d.dpReminderSent = map[string]bool{}
		}
		sent := d.dpReminderSent[key]
		if !sent {
			d.dpReminderSent[key] = true
		}
		d.dpReminderMu.Unlock()
		if sent {
			return
		}
		for _, t := range dpReminderTemplates {
			d.notify.RegisterTemplate(t)
		}
		if _, err := d.notify.Send(tenant, templateID, dpOpsRecipient(), vars); err != nil {
			notifyFailed++
			log.Printf("member-svc: dp reminder notify %s (%s): %v", templateID, key, err)
			return
		}
		notified++
	}

	returnEntries := []map[string]any{}
	for _, a := range due {
		overdue := a.Overdue(started)
		templateID := "dp-audit-return-due"
		if overdue {
			templateID = "dp-audit-return-overdue"
		}
		d.audit.Append(audit.Record{
			TenantID: tenant, Actor: "system", Action: "dataprotection.audit_return_reminder",
			EntityType: "dp_audit_return", EntityID: a.ID,
			After: map[string]any{
				"year": a.Year, "due": a.DueDate(), "overdue": overdue,
				"note": "GAID 2025 annual NDPC compliance audit return (due 31 March)",
			},
		})
		sendReminder(fmt.Sprintf("%s|return|%d|%s", tenant, a.Year, a.DueDate().Format("2006-01-02")),
			templateID, map[string]string{
				"year": strconv.Itoa(a.Year), "due": a.DueDate().Format("2006-01-02"),
				"ref": a.Ref, "tenant": tenant,
			})
		returnEntries = append(returnEntries, map[string]any{
			"return_id": a.ID, "year": a.Year, "due": a.DueDate(), "overdue": overdue,
		})
	}
	vaptEntries := []map[string]any{}
	if vaptOverdue {
		entry := map[string]any{"never_completed": vaptNever}
		templateID := "dp-vapt-never-completed"
		vars := map[string]string{"tenant": tenant}
		if !vaptNever {
			templateID = "dp-vapt-annual-overdue"
			dueBy := lastVAPT.CompletedOn.AddDate(0, dataprotection.VAPTCadenceMonths, 0)
			entry["engagement_id"] = lastVAPT.ID
			entry["vendor"] = lastVAPT.Vendor
			entry["last_completed"] = lastVAPT.CompletedOn
			entry["cadence_due_by"] = dueBy
			vars["engagement_id"] = lastVAPT.ID
			vars["vendor"] = lastVAPT.Vendor
			vars["last_completed"] = lastVAPT.CompletedOn.Format("2006-01-02")
			vars["cadence_due_by"] = dueBy.Format("2006-01-02")
		}
		d.audit.Append(audit.Record{
			TenantID: tenant, Actor: "system", Action: "dataprotection.vapt_annual_overdue",
			EntityType: "dp_vapt", EntityID: lastVAPT.ID, After: entry,
		})
		sendReminder(tenant+"|vapt|"+lastVAPT.ID, templateID, vars)
		vaptEntries = append(vaptEntries, entry)
	}
	d.writeJob(w, tenant, "dp-annual-reminder", started, map[string]any{
		"as_of":                started,
		"filing_year":          currentYear,
		"returns_due_count":    len(due),
		"returns_due":          returnEntries,
		"vapt_overdue":         vaptOverdue,
		"vapt_never_completed": vaptNever,
		"vapt_flags":           vaptEntries,
		"audit_mirrors":        len(due) + len(vaptEntries),
		"notified":             notified,
		"notify_failed":        notifyFailed,
	})
}

// --- end Wave 13 Track C ---

// ---------------------------------------------------------------------------
// # --- Wave 13 Track F: annuity + autopay ---
// C3 retirement-income marketplace: the daily PROGRAMMED-WITHDRAWAL
// AUTOPAY calendar run. Due withdrawal schedules (ACTIVE, next_run_on <=
// today) are paid through the retiree payout ledger pattern — one
// double-entry posting per due run debiting the member's RSA liability
// and crediting the tenant custody-cash asset (the same direction the
// FCY withdrawal path posts: member debit / custody credit), anchored by
// the deterministic reference autopay-cal:{schedule}|{yyyymm}. Schedule
// state lives in internal/annuity (engine) + internal/store.AnnuityRepo
// (db/migrations/0031_annuity.sql); the marketplace + self-service
// routes live in routes_annuity.go.
// ---------------------------------------------------------------------------

// annuityEngine lazily builds the process-singleton annuity/withdrawal
// engine (mirroring the autopayEngine pattern, which keeps the Wave-3
// deps struct untouched). Postgres write-through attaches when
// DATABASE_URL is set; the engine is in-memory otherwise (dev/test). The
// routes (routes_annuity.go) share the same engine, and the DB is the
// shared state between replicas — both Restore DB-wins.
var (
	annuityOnce sync.Once
	annuityVal  *annuity.Engine
)

func annuityEngine() *annuity.Engine {
	annuityOnce.Do(func() {
		annuityVal = annuity.NewEngine()
		if dsn := httpsrv.Getenv("DATABASE_URL", ""); dsn != "" {
			db, err := store.Open(context.Background(), dsn)
			if err != nil {
				log.Printf("member-svc: annuity store open failed (in-memory engine): %v", err)
				return
			}
			annuityVal.AttachRepo(store.NewAnnuityRepo(db))
			log.Printf("member-svc: annuity register persists to Postgres (0031_annuity)")
		}
	})
	return annuityVal
}

// annuityEnsureRestored lazily rehydrates a tenant's quotes, schedules
// and runs into the engine (idempotent per tenant; a restore failure
// retries on the next touch — fail-loud in the logs, never silently
// skipped).
func annuityEnsureRestored(ctx context.Context, eng *annuity.Engine, tenant string) {
	if eng.Restored(tenant) {
		return
	}
	if err := eng.Restore(ctx, tenant); err != nil {
		log.Printf("member-svc: annuity restore %s: %v", tenant, err)
	}
}

// jobAutopayCalendarRun handles POST /api/v1/jobs/autopay-calendar-run —
// the daily programmed-withdrawal autopay payout (cron
// SCHED_AUTOPAY_CALENDAR, 06:53). For each due schedule (ACTIVE,
// next_run_on <= today):
//
//  1. PREREQUISITES (fail-closed, platform gaps do NOT count toward the
//     3-failure auto-pause — a platform data/config gap must never pause
//     the retiree's mandate; mirrors the Track D RAIL_UNCONFIGURED
//     policy): the member must exist in the registry, the member's RSA
//     ledger account and the tenant custody-cash account must exist. A
//     gap records the run FAILED with the gap reason and advances the
//     calendar (missed days skip, never catch up).
//  2. SIZING: FIXED_AMOUNT pays the fixed amount; PCT_BALANCE pays
//     pct_mille per-mille of the live RSA balance (Schedule.AmountFor —
//     the draw tracks a shrinking pot, never negative). A zero computed
//     payout or a payout above the balance records FAILED
//     INSUFFICIENT_FUNDS and DOES count toward the auto-pause threshold
//     (an exhausted RSA needs member/staff action).
//  3. POSTING: one double-entry payout entry per due run —
//     Dr member-rsa:{member} / Cr custody-cash — reference
//     autopay-cal:{schedule}|{yyyymm}, then MarkPaid (fail_count
//     resets). The ledger reference is the idempotency anchor: a ref
//     already in the journal (crash between Post and MarkPaid) marks the
//     run PAID without re-posting.
//
// Idempotent re-run safe: RecordRun dedupes per schedule+due-date (the
// PK is the double-payout guard) and due schedules are consumed
// (calendar advanced), so a same-day replay is a no-op (skipped), never
// a duplicate payout.
func (d *deps) jobAutopayCalendarRun(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	eng := annuityEngine()
	annuityEnsureRestored(r.Context(), eng, tenant)

	balances := d.ledger.TrialBalance()
	refs := ledgerReferences(d.ledger, "autopay-cal:")

	due := eng.DueSchedules(tenant, started)
	paid, failed, failedPlatform, skipped, autoPaused := 0, 0, 0, 0, 0
	runs := []map[string]any{}
	for _, s := range due {
		runOn := s.NextRunOn
		entry := map[string]any{
			"schedule_id": s.ID, "member_id": s.MemberID, "kind": s.Kind,
			"run_on": runOn.Format("2006-01-02"),
		}
		// Phase 1: prerequisites. Platform gaps record FAILED without
		// counting toward auto-pause; the calendar advances regardless
		// (missed days skip, never catch up).
		gap := ""
		if _, ok := d.members.Person(s.MemberID); !ok {
			gap = "MEMBER_NOT_FOUND: member " + s.MemberID + " not in the registry"
		} else if _, ok := balances[rsaAccount(s.MemberID)]; !ok {
			gap = "PAYOUT_ACCOUNT_MISSING: no RSA ledger account for member " + s.MemberID
		} else if _, ok := balances["custody-cash"]; !ok {
			gap = "CUSTODY_ACCOUNT_MISSING: tenant custody-cash account is not open"
		}
		if gap != "" {
			run, created, err := eng.RecordRun(tenant, s.ID, runOn, s.AmountFor(0))
			if err != nil {
				httpsrv.WriteError(w, http.StatusInternalServerError, "AUTOPAY_CAL_RUN_FAILED", err)
				return
			}
			if !created {
				skipped++ // replay of a crashed/retried tick
				continue
			}
			if _, _, merr := eng.MarkFailed(tenant, s.ID, runOn, started, gap, false); merr != nil {
				log.Printf("member-svc: autopay-cal mark-failed %s: %v", run.LedgerRef, merr)
			}
			if _, aerr := eng.AdvanceNextRun(tenant, s.ID, started); aerr != nil {
				log.Printf("member-svc: autopay-cal advance %s: %v", s.ID, aerr)
			}
			entry["status"] = string(annuity.RunFailed)
			entry["failure_reason"] = gap
			entry["amount_kobo"] = int64(run.AmountKobo)
			entry["ledger_ref"] = run.LedgerRef
			failedPlatform++
			runs = append(runs, entry)
			continue
		}
		// Phase 2: sizing against the live RSA balance.
		balance := balances[rsaAccount(s.MemberID)]
		amount := s.AmountFor(balance)
		run, created, err := eng.RecordRun(tenant, s.ID, runOn, amount)
		if err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "AUTOPAY_CAL_RUN_FAILED", err)
			return
		}
		if !created {
			skipped++ // idempotent replay of a crashed/retried tick
			continue
		}
		// Advance the calendar regardless of the payout outcome below:
		// missed days are skipped, never caught up — and a crash after
		// this point never re-pays the same due date.
		if _, err := eng.AdvanceNextRun(tenant, s.ID, started); err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "AUTOPAY_CAL_ADVANCE_FAILED", err)
			return
		}
		entry["amount_kobo"] = int64(amount)
		entry["ledger_ref"] = run.LedgerRef
		entry["balance_kobo"] = int64(balance)
		// A zero computed payout or a payout above the balance is a
		// MEMBER-side failure and counts toward the auto-pause threshold.
		if amount <= 0 || amount > balance {
			reason := "INSUFFICIENT_FUNDS: computed payout " + strconv.FormatInt(int64(amount), 10) +
				" kobo against RSA balance " + strconv.FormatInt(int64(balance), 10) + " kobo"
			_, upd, merr := eng.MarkFailed(tenant, s.ID, runOn, started, reason, true)
			if merr != nil {
				log.Printf("member-svc: autopay-cal mark-failed %s: %v", run.LedgerRef, merr)
			}
			entry["status"] = string(annuity.RunFailed)
			entry["failure_reason"] = reason
			if upd.Status == annuity.SchedulePaused {
				autoPaused++
				entry["auto_paused"] = true
			}
			failed++
			runs = append(runs, entry)
			continue
		}
		// Phase 3: the payout posting. Crash recovery: the reference is
		// already in the journal — mark PAID, never re-post.
		if refs[run.LedgerRef] {
			if _, _, merr := eng.MarkPaid(tenant, s.ID, runOn, started); merr != nil {
				log.Printf("member-svc: autopay-cal mark-paid %s: %v", run.LedgerRef, merr)
			}
			entry["status"] = string(annuity.RunPaid)
			entry["recovered"] = true
			paid++
			runs = append(runs, entry)
			continue
		}
		_, perr := d.moneyLedger().Post(tenant, "autopay calendar payout "+s.ID+" "+run.Period, run.LedgerRef,
			[]ledger.Posting{
				{AccountID: rsaAccount(s.MemberID), Debit: amount},
				{AccountID: "custody-cash", Credit: amount},
			})
		if perr != nil {
			// A mid-flight account disappearance is a platform gap (never
			// counted); any other posting failure is counted.
			counted := true
			if errors.Is(perr, ledger.ErrNoAccount) {
				counted = false
			}
			reason := perr.Error()
			_, upd, merr := eng.MarkFailed(tenant, s.ID, runOn, started, reason, counted)
			if merr != nil {
				log.Printf("member-svc: autopay-cal mark-failed %s: %v", run.LedgerRef, merr)
			}
			entry["status"] = string(annuity.RunFailed)
			entry["failure_reason"] = reason
			if counted {
				failed++
				if upd.Status == annuity.SchedulePaused {
					autoPaused++
					entry["auto_paused"] = true
				}
			} else {
				failedPlatform++
			}
			runs = append(runs, entry)
			continue
		}
		if _, _, merr := eng.MarkPaid(tenant, s.ID, runOn, started); merr != nil {
			log.Printf("member-svc: autopay-cal mark-paid %s: %v", run.LedgerRef, merr)
		}
		// The account just paid out: keep the in-tick balance snapshot
		// honest for any later schedule on the same RSA.
		balances[rsaAccount(s.MemberID)] = balance - amount
		balances["custody-cash"] -= amount
		entry["status"] = string(annuity.RunPaid)
		paid++
		runs = append(runs, entry)
		d.audit.Append(audit.Record{TenantID: tenant, Actor: "scheduler",
			Action: "annuity.autopay_payout", EntityType: "withdrawal_schedule_run", EntityID: run.LedgerRef,
			After: map[string]any{
				"schedule_id": s.ID, "member_id": s.MemberID, "kind": s.Kind,
				"amount_kobo": int64(amount), "bank_ref": s.BankRef,
				"run_on": runOn.Format("2006-01-02"),
			}})
	}
	d.writeJob(w, tenant, "autopay-calendar-run", started, map[string]any{
		"as_of":           started,
		"schedules_due":   len(due),
		"paid":            paid,
		"failed":          failed,
		"failed_platform": failedPlatform,
		"auto_paused":     autoPaused,
		"skipped":         skipped,
		"runs":            runs,
	})
}

// --- end Wave 13 Track F: annuity + autopay ---

// ---------------------------------------------------------------------------
// # --- Wave 14 Track B: e-sign expiry sweep ---
// R1 PenCom digitalisation circular (PenCom/INSP/CIR/Surv/2026/927):
// OTP-gated signing sessions (internal/esign, Wave 13 Track A) that stay
// PENDING past their one-time-code window must flip to EXPIRED (terminal)
// instead of lingering signable-forever. Cron SCHED_ESIGN_EXPIRE (daily
// 07:17). The engine's ExpireStale performs the flip AND mirrors every
// expiry into the WORM audit chain (esign.session_expired, actor
// "esign-sweep") — this job is the scheduler trigger and the run summary;
// no money moves. Idempotent: EXPIRED is terminal, so a re-run
// transitions nothing twice and reports expired_count 0.
// ---------------------------------------------------------------------------

// jobESignExpire handles POST /api/v1/jobs/esign-expire — the daily
// expiry sweep of stale e-sign OTP sessions per tenant.
func (d *deps) jobESignExpire(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	if d.esign == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "ESIGN_UNCONFIGURED",
			errors.New("e-sign engine not configured"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	expired := d.esign.ExpireStale(tenant, started)
	entries := []map[string]any{}
	for _, s := range expired {
		entries = append(entries, map[string]any{
			"session_id":   s.ID,
			"subject_type": string(s.SubjectType),
			"subject_id":   s.SubjectID,
			"document_id":  s.DocumentID,
			"otp_ref":      s.OTPRef,
		})
	}
	d.writeJob(w, tenant, "esign-expire", started, map[string]any{
		"as_of":         started,
		"expired_count": len(expired),
		"expired":       entries,
		"audit_mirrors": len(expired),
	})
}

// --- end Wave 14 Track B: e-sign expiry sweep ---

// # --- Wave 15 Track C: ISPO deduction generation ---
// ISPO (Irrevocable Standing Payment Order, internal/ispo +
// db/migrations/0035_ispo.sql): an employer — typically a state
// government such as Ondo State under its amended pension law — signs an
// irrevocable standing order instructing deduction of pension
// contributions AT SOURCE from its allocations (e.g. FAAC), paid
// directly to the pension infrastructure. This job generates the monthly
// EXPECTED deduction rows for every ACTIVE instrument for the period
// (cron SCHED_ISPO_DEDUCTIONS, daily 07:31, generating for the current
// YYYY-MM). No money moves here: FIXED_AMOUNT rows carry the standing
// order amount; SCHEDULE_LINKED rows derive the expected amount from the
// payroll schedule gross via the store-backed PayrollSource — an unwired
// source (no DATABASE_URL) or a payroll miss records expected_kobo=0 with
// a data_gap reason (fail-closed, mirroring the group-life coverage
// honesty rule). Executions (cash at source) post Dr
// faac-clearing:{employer} / Cr contribution-suspense:{employer} via the
// execute route; SHORTFALL rows are the ISPO-provenance arrears flag —
// the actual PRA s.11 penalty accrual stays in jobPenaltiesAccrue over
// recon defaults (the handoff documented in internal/ispo).
// Idempotent: existing rows are never regenerated, so a re-run reports
// skipped_existing and generates nothing twice.
// ---------------------------------------------------------------------------

// jobISPOGenerate handles POST /api/v1/jobs/ispo-generate?period=YYYY-MM
// — the daily generation of EXPECTED ISPO deductions for the tenant's
// ACTIVE instruments (period defaults to the current YYYY-MM).
func (d *deps) jobISPOGenerate(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	if d.ispo == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "ISPO_UNCONFIGURED",
			errors.New("ISPO engine not configured"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	period := strings.TrimSpace(r.URL.Query().Get("period"))
	if period == "" {
		period = started.Format("2006-01")
	}
	ispoEnsureRestored(r.Context(), d.ispo, tenant)
	if d.ledger != nil {
		d.ispo.SetLedger(d.moneyLedger()) // idempotent wiring (tests build deps directly); Wave 19: primary-routed
	}
	res, err := d.ispo.GeneratePeriod(r.Context(), tenant, period)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_PERIOD", err)
		return
	}
	d.writeJob(w, tenant, "ispo-generate", started, map[string]any{
		"period":           res.Period,
		"instruments":      res.Instruments,
		"generated":        res.Generated,
		"skipped_existing": res.SkippedExisting,
		"data_gaps":        res.DataGaps,
		"deductions":       res.Deductions,
	})
}

// ispoEnsureRestored lazily rehydrates a tenant's ISPO register into the
// engine (idempotent per tenant — ispo.Engine.Restore tracks the
// per-tenant flag; a restore failure retries on the next call, fail-loud
// in the logs, never silently skipped). Tenants in the boot list are
// restored at startup (main.go Wave 15 Track C block); this covers the
// rest on first touch.
func ispoEnsureRestored(ctx context.Context, eng *ispo.Engine, tenant string) {
	if eng.Restored(tenant) {
		return
	}
	if err := eng.Restore(ctx, tenant); err != nil {
		log.Printf("member-svc: ispo restore %s: %v", tenant, err)
	}
}

// --- end Wave 15 Track C: ISPO deduction generation ---

// ---------------------------------------------------------------------------
// # --- Wave 16 Track C: TigerBeetle replay parity (AC-05 continuous) ---
// TigerBeetle is being adopted as the main ledger (Wave 16 Tracks A/B)
// with the Postgres journal as shadow/backup; AC-05's
// "ledger-replay-parity" capability becomes a CONTINUOUS guarantee: this
// job replays the tenant's Postgres journal and the live TigerBeetle
// journal account-by-account through tbgate.LedgerParity (ordered replay
// equality) and escalates any divergence to a P1 case exactly like the
// audit-verify job escalates a chain break. While TigerBeetle is not
// wired the job reports mode=postgres-only, status="not configured" and
// exits 200 — parity is only meaningful when TB is live; the skip is
// reported, never silent. Cron SCHED_TB_PARITY (daily 08:13).
// ---------------------------------------------------------------------------

// tbParityMu guards the journal-source seams below. They are
// package-level (mirroring the seclendMonitor/groupLifeEngine singleton
// pattern) so the Wave-3 deps struct stays untouched; main.go wires them
// once Track A's tbledger.Journal exists.
var (
	tbParityMu sync.RWMutex
	// tbParityPG overrides the job's Postgres journal source (durable
	// read via store.LedgerRepo, ledgerparity.RepoSource). Nil = the
	// live write-through projection (d.ledger), which is byte-identical
	// to the durable journal (AttachRepo + boot Restore over LoadAll).
	tbParityPG ledgerparity.PGJournalSource
	// tbParityTB is the live TigerBeetle journal (Track A's
	// tbledger.Journal satisfies ledgerparity.TBJournalSource). Nil =
	// TigerBeetle not configured → the job reports the skip.
	tbParityTB ledgerparity.TBJournalSource
)

// SetPGJournalSource wires the durable Postgres journal read (main.go
// integration point; pass ledgerparity.RepoSource(store.NewLedgerRepo(db))).
// Passing nil restores the default live-projection source.
func SetPGJournalSource(src ledgerparity.PGJournalSource) {
	tbParityMu.Lock()
	defer tbParityMu.Unlock()
	tbParityPG = src
}

// SetTBJournalSource wires the live TigerBeetle journal into the parity
// job — THE integration point for main.go once Track A's
// tbledger.Journal is constructed (it satisfies
// ledgerparity.TBJournalSource). Passing nil returns the job to
// postgres-only skip mode.
func SetTBJournalSource(src ledgerparity.TBJournalSource) {
	tbParityMu.Lock()
	defer tbParityMu.Unlock()
	tbParityTB = src
}

// tbParitySources snapshots the wired sources (read-locked, so a wiring
// flip never tears a run).
func tbParitySources() (pg ledgerparity.PGJournalSource, tb ledgerparity.TBJournalSource) {
	tbParityMu.RLock()
	defer tbParityMu.RUnlock()
	return tbParityPG, tbParityTB
}

// jobTBParity handles POST /api/v1/jobs/tb-parity — the continuous AC-05
// ledger-replay-parity job. It compares the tenant's Postgres journal
// with the TigerBeetle journal via tbgate.LedgerParity per account and
// returns {mode, status, accounts_compared, matched, divergences[]}
// (divergence: account, pg_balance, tb_balance, first_diff_ref — integer
// kobo, debit-normal). Tenant semantics follow every other job route:
// the X-Tenant-ID tenant of the request (the scheduler's SCHED_TENANT_ID
// drives the daily run; multi-tenant deployments run the job per tenant
// in CASEMGMT_TENANTS via the scheduler, matching boot-restore scoping).
// Failure modes:
//   - divergence → 200 with status "diverged" AND a dedup-merged P1
//     compliance case (mirroring audit-verify's escalation — a ledger
//     discrepancy can never go unnoticed);
//   - case-open failure → 500 (fail-loud, like audit-verify);
//   - journal fetch failure → 500 PARITY_FETCH_FAILED (an infra problem,
//     not a money discrepancy — no case);
//   - TigerBeetle unwired → 200 postgres-only "not configured" skip.
//
// The run is a read-only comparison (idempotent by construction); the
// audit-chain record comes from writeJob like every job route.
func (d *deps) jobTBParity(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	pg, tb := tbParitySources()
	if pg == nil {
		pg = ledgerparity.EngineSource(d.ledger)
	}
	rep, err := ledgerparity.Compare(r.Context(), tenant, pg, tb)
	if err != nil && !errors.Is(err, tbgate.ErrParity) {
		// Journal fetch failure: an infrastructure problem, not a money
		// discrepancy — fail the run, never escalate a P1 money case.
		httpsrv.WriteError(w, http.StatusInternalServerError, "PARITY_FETCH_FAILED", err)
		return
	}
	summary := map[string]any{
		"as_of":             started,
		"mode":              rep.Mode,
		"status":            rep.Status,
		"accounts_compared": rep.AccountsCompared,
		"matched":           rep.Matched,
		"divergences":       rep.Divergences,
	}
	if err != nil {
		summary["error"] = err.Error()
		// Escalation, mirroring audit-verify: open (or merge into) the P1
		// compliance case so the divergence is tracked to resolution.
		// MemberID is the synthetic tenant-level dedup bucket — casemgmt's
		// duplicate-merge keys on (tenant, member, type), so repeat runs
		// merge into the open case instead of flooding the queue.
		c, merged, cerr := d.cases.Open(casemgmt.OpenInput{
			TenantID:    tenant,
			Type:        casemgmt.TypeKYCReview, // compliance queue
			MemberID:    "ledger-parity",
			Subject:     "TigerBeetle/Postgres ledger replay parity divergence (AC-05)",
			Description: fmt.Sprintf("ledgerparity.Compare failed: %v; divergences: %+v", err, rep.Divergences),
			Source:      casemgmt.SourceAPI,
			Priority:    casemgmt.P1,
			Tags:        []string{"tb-parity", "ledger", "ac-05", "scheduler"},
			Actor:       "scheduler",
		})
		if cerr != nil {
			// Never swallow the error: the job itself fails loud.
			httpsrv.WriteError(w, http.StatusInternalServerError,
				"COMPLIANCE_CASE_FAILED", fmt.Errorf("ledger parity diverged (%v) and compliance case open failed: %w", err, cerr))
			return
		}
		summary["compliance_case_id"] = c.ID
		summary["compliance_case_merged"] = merged
	}
	d.writeJob(w, tenant, "tb-parity", started, summary)
}

// --- end Wave 16 Track C: TigerBeetle replay parity ---
