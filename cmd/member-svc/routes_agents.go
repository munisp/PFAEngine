package main

// Wave 10 Track A: durable APA (Accredited Pension Agent) KPI surface —
// the activity log, the AUM-attributed assessment run and the assessment
// listing. State persists through store.AgentRepo
// (db/migrations/0021_apa_persistence.sql) and rehydrates on boot
// (agents.Engine.Restore); the KPI ladder itself is unchanged.
//
// Auth: all three routes are staff-gated on the verified claims
// (requireStaff); the AUM hook for the assessment run lives in
// agents_aum.go.

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/agents"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
)

// agentsRecordActivity handles POST /api/v1/agents/{id}/activity — record
// one KPI activity (CONTRIBUTION / CONTINGENCY_WITHDRAWAL / ENROLMENT
// attribution link) on the agent's book. Idempotent by ref: a repeat
// POST with a ref already recorded returns the original row.
// Wave 13 (Track G, C5): the body may carry an optional insurance-bundle
// attachment (bundle_code + bundle_premium_kobo — the Awabah partner
// product code and premium share); it is activity metadata and never
// changes the KPI observation.
func (d *deps) agentsRecordActivity(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		MemberID          string     `json:"member_id"`
		Kind              string     `json:"kind"`
		AmountKobo        money.Kobo `json:"amount_kobo"`
		Ref               string     `json:"ref"`
		BundleCode        string     `json:"bundle_code"`
		BundlePremiumKobo money.Kobo `json:"bundle_premium_kobo"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.Kind == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("kind is required"))
		return
	}
	a, err := d.agents.RecordActivityWithBundle(httpsrv.TenantOf(r), r.PathValue("id"),
		in.MemberID, agents.ActivityKind(strings.ToUpper(in.Kind)), in.AmountKobo, in.Ref,
		agents.Bundle{Code: in.BundleCode, PremiumKobo: in.BundlePremiumKobo}, time.Now())
	if err != nil {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "AGENTS_REJECTED", err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, a)
}

// agentsAssess handles POST /api/v1/agents/{id}/assess — run the KPI
// assessment for one period and persist it via the write-through repo.
// The management-fee base defaults to the AUM attributed to the agent
// (agents_aum.go); an explicit management_fees_kobo overrides it (OPS
// override for externally computed accruals). A repeat assessment of an
// already-assessed (agent, period) pair is a 409 carrying the stored
// assessment — a period's bonus is never paid twice.
func (d *deps) agentsAssess(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		Period             string      `json:"period"`
		ManagementFeesKobo *money.Kobo `json:"management_fees_kobo"`
		FeeAnnualBps       int64       `json:"fee_annual_bps"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.Period == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("period is required"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	agentID := r.PathValue("id")
	mgmtFees := money.Kobo(0)
	if in.ManagementFeesKobo != nil {
		mgmtFees = *in.ManagementFeesKobo
	} else {
		// AUM hook: attribute the ledger's per-member RSA balances to the
		// agent and derive the management-fee base over the period.
		var err error
		mgmtFees, err = d.agentManagementFees(tenant, agentID, in.Period, in.FeeAnnualBps)
		if err != nil {
			httpsrv.WriteError(w, http.StatusUnprocessableEntity, "AGENTS_REJECTED", err)
			return
		}
	}
	a, err := d.agents.Assess(tenant, agentID, in.Period, mgmtFees, time.Now())
	if errors.Is(err, agents.ErrKPIAssessed) {
		httpsrv.WriteJSON(w, http.StatusConflict, a)
		return
	}
	if err != nil {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "AGENTS_REJECTED", err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, a)
}

// agentsListAssessments handles GET /api/v1/agents/assessments — list the
// tenant's KPI assessments with optional ?agent_id= and ?period= filters.
// Reads from the durable repo when attached (DB is authoritative);
// otherwise from the in-memory engine.
func (d *deps) agentsListAssessments(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	agentID := r.URL.Query().Get("agent_id")
	period := r.URL.Query().Get("period")
	if d.agentRepo != nil {
		asms, err := d.agentRepo.LoadAssessments(r.Context(), tenant, agentID, period)
		if err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "AGENTS_LOAD_FAILED", err)
			return
		}
		if asms == nil {
			asms = []agents.KPIAssessment{}
		}
		httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"assessments": asms})
		return
	}
	out := []agents.KPIAssessment{}
	for _, a := range d.agents.Assessments(tenant) {
		if agentID != "" && a.AgentID != agentID {
			continue
		}
		if period != "" && a.Period != period {
			continue
		}
		out = append(out, a)
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"assessments": out})
}
