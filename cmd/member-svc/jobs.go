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
	"github.com/munisp/pfaengine/internal/blobstore"
	"github.com/munisp/pfaengine/internal/casemgmt"
	"github.com/munisp/pfaengine/internal/fcy"
	"github.com/munisp/pfaengine/internal/grouplife"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/investment"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/penalty"
	"github.com/munisp/pfaengine/internal/regfile"
	"github.com/munisp/pfaengine/internal/reporting"
	"github.com/munisp/pfaengine/internal/statement"
	"github.com/munisp/pfaengine/internal/store"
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
			if err := d.ledger.OpenAccount(ledger.Account{
				ID: pfaCompensationPayableID(tenant), TenantID: tenant,
				Name: "PFA seclend compensation payable " + tenant, Type: ledger.Liability, Currency: "NGN",
			}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
				httpsrv.WriteError(w, http.StatusInternalServerError, "REFUND_ACCOUNT_FAILED", err)
				return
			}
			e, err := d.ledger.Post(tenant, "seclend MTM refund "+ri.ID, ref, []ledger.Posting{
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
		if !hadRemittance && !acct.FormalRemittanceSince.IsZero() {
			marked++
		}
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
						if err := d.ledger.OpenAccount(ledger.Account{
							ID: pppConversionSourceID(tenant), TenantID: tenant,
							Name: "PPP to CPS conversion source " + tenant, Type: ledger.Liability, Currency: "NGN",
						}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
							d.microMu.Unlock()
							httpsrv.WriteError(w, http.StatusInternalServerError, "PPP_CONVERSION_POST_FAILED", err)
							return
						}
						if _, err := d.ledger.Post(tenant, "PPP auto-conversion to CPS "+p.ID, ref, []ledger.Posting{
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
			}
		}
		d.microMu.Unlock()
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
