package main

// Wave-3 scheduler trigger surface: staff-gated operational job routes the
// cmd/scheduler service calls on cron ticks. Every job returns
// {job, started_at, summary}, is idempotent per cron tick, and records its
// run in the audit chain (SC-02) — no job ever skips errors silently.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/blobstore"
	"github.com/munisp/pfaengine/internal/casemgmt"
	"github.com/munisp/pfaengine/internal/fcy"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/penalty"
	"github.com/munisp/pfaengine/internal/reporting"
	"github.com/munisp/pfaengine/internal/statement"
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
		for _, p := range e.Postings {
			if p.AccountID == custody {
				amount = int64(p.Debit)
				if p.Credit > 0 {
					amount = int64(p.Credit)
				}
			}
		}
		switch {
		case strings.HasPrefix(e.Memo, "FCY contribution "):
			events = append(events, reporting.FCYUSDEvent{
				Kind: reporting.FCYUSDContribution, AmountCents: amount,
				NFIUReportable: fcy.NFIUReportable(fcy.Cents(amount)),
			})
		case strings.HasPrefix(e.Memo, "FCY retirement withdrawal "):
			events = append(events, reporting.FCYUSDEvent{
				Kind: reporting.FCYUSDRetirementWithdrawal, AmountCents: amount,
				TaxCents: matchTax(memberID, amount),
			})
		case strings.HasPrefix(e.Memo, "FCY withdrawal "):
			events = append(events, reporting.FCYUSDEvent{
				Kind: reporting.FCYUSDWithdrawal, AmountCents: amount,
				TaxCents: matchTax(memberID, amount),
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
