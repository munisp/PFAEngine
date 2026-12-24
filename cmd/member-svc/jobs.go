package main

// Wave-3 scheduler trigger surface: staff-gated operational job routes the
// cmd/scheduler service calls on cron ticks. Every job returns
// {job, started_at, summary}, is idempotent per cron tick, and records its
// run in the audit chain (SC-02) — no job ever skips errors silently.

import (
	"bytes"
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
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/penalty"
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
func (d *deps) jobRetireeCampaign(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	// Durable enhancement: enqueue LivenessCampaignWorkflow for this
	// campaign run (deterministic ID liveness-campaign:{tenant}:{date}
	// dedupes same-day re-ticks). Temporal is never a hard dependency on
	// this money-adjacent path: the direct in-process campaign below is
	// the system of record and ALWAYS runs (it is the only path when
	// TEMPORAL_HOST_PORT is unset); an enqueue failure is logged and
	// annotated, never fatal.
	workflowID := ""
	if st := campaignStarter(); st != nil {
		if id, err := st.StartLivenessCampaign(r.Context(), tenant, started); err != nil {
			log.Printf("member-svc: retiree-campaign workflow enqueue failed (direct campaign continues): %v", err)
		} else {
			workflowID = id
		}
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
	summary := map[string]any{
		"as_of":            started,
		"due_soon_count":   len(dueSoon),
		"suspended_count":  len(suspended),
		"due_soon":         dueSoon,
		"suspended":        suspended,
		"nok_notify_count": len(nok),
		"nok_notify":       nok,
	}
	if workflowID != "" {
		summary["workflow_id"] = workflowID
	}
	d.writeJob(w, tenant, "retiree-campaign", started, summary)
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
