package main

// # --- Wave 15 Track C: ISPO ---
// Irrevocable Standing Payment Order staff routes (engine: internal/ispo;
// durability: internal/store.ISPORepo, db/migrations/0035_ispo.sql).
// An ISPO is an employer-signed irrevocable standing order deducting
// pension contributions AT SOURCE from the employer's allocations (e.g.
// FAAC) — adopted by e.g. Ondo State under its amended pension law.
//
// Surface: the instrument register (one ACTIVE per employer —
// registration atomically REVOKES/supersedes the prior; suspend/revoke
// lifecycle), monthly deduction execution (ledger-posted Dr
// faac-clearing:{employer} / Cr contribution-suspense:{employer},
// idempotent ref ispo:{employer}|{period}|{instrument}), the
// dual-controlled waiver (waver != registrar, reason required — the PCC
// maker-checker rule), and the employer compliance report whose
// SHORTFALL rows flag ISPO-provenance arrears for the existing PRA s.11
// penalty accrual path (jobPenaltiesAccrue over recon defaults — the
// handoff documented in internal/ispo; internal/penalty is untouched).
//
// Auth: every route is staff-only (requireStaff). The registrar identity
// (dual control) comes from the verified claims via actorOf — X-Actor is
// honoured only via the AUTH_DEV_MODE dev bridge.

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ispo"
	"github.com/munisp/pfaengine/internal/money"
)

var errISPOUnconfigured = errors.New("ISPO engine not configured")

// ispoEngine returns the wired engine or fails the request closed.
func (d *deps) ispoEngine(w http.ResponseWriter) *ispo.Engine {
	if d.ispo == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "ISPO_UNCONFIGURED", errISPOUnconfigured)
		return nil
	}
	if d.ledger != nil {
		d.ispo.SetLedger(d.moneyLedger()) // idempotent wiring (tests build deps directly); Wave 19: primary-routed
	}
	return d.ispo
}

// ispoWriteError maps engine errors onto HTTP statuses.
func ispoWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ispo.ErrInstrumentNotFound), errors.Is(err, ispo.ErrDeductionNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, ispo.ErrDualControl):
		httpsrv.WriteError(w, http.StatusConflict, "DUAL_CONTROL", err)
	case errors.Is(err, ispo.ErrNotActive), errors.Is(err, ispo.ErrTerminal):
		httpsrv.WriteError(w, http.StatusConflict, "CONFLICT", err)
	case errors.Is(err, ispo.ErrBadPeriod):
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_PERIOD", err)
	default:
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "ISPO_REJECTED", err)
	}
}

// ispoAudit mirrors one staff action into the WORM audit chain
// (best-effort; the route effect is the engine transition).
func (d *deps) ispoAudit(tenant, actor, action, entityID string, after any) {
	d.audit.Append(audit.Record{
		TenantID: tenant, Actor: actor, Action: action,
		EntityType: "ispo", EntityID: entityID, After: after,
	})
}

// ispoRegisterInstrument handles POST /api/v1/ispo/instruments — register
// a new ACTIVE standing order {employer_id, issuer_ref, kind,
// amount_kobo?, payroll_schedule_ref?, signed_on, effective_from};
// supersedes (revokes) the employer's prior ACTIVE instrument.
func (d *deps) ispoRegisterInstrument(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.ispoEngine(w)
	if eng == nil {
		return
	}
	var in struct {
		EmployerID         string `json:"employer_id"`
		IssuerRef          string `json:"issuer_ref"`
		Kind               string `json:"kind"`
		AmountKobo         *int64 `json:"amount_kobo"`
		PayrollScheduleRef string `json:"payroll_schedule_ref"`
		SignedOn           string `json:"signed_on"`      // YYYY-MM-DD
		EffectiveFrom      string `json:"effective_from"` // YYYY-MM-DD
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	signed, err := time.Parse("2006-01-02", strings.TrimSpace(in.SignedOn))
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_DATE", errors.New("signed_on must be YYYY-MM-DD"))
		return
	}
	effective, err := time.Parse("2006-01-02", strings.TrimSpace(in.EffectiveFrom))
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_DATE", errors.New("effective_from must be YYYY-MM-DD"))
		return
	}
	var amount *money.Kobo
	if in.AmountKobo != nil {
		k := money.Kobo(*in.AmountKobo)
		amount = &k
	}
	tenant := httpsrv.TenantOf(r)
	actor := actorOf(r)
	ispoEnsureRestored(r.Context(), eng, tenant)
	inst, superseded, err := eng.RegisterInstrument(tenant, ispo.RegisterInstrumentInput{
		EmployerID: in.EmployerID, IssuerRef: in.IssuerRef, Kind: ispo.Kind(strings.ToUpper(strings.TrimSpace(in.Kind))),
		AmountKobo: amount, PayrollScheduleRef: in.PayrollScheduleRef,
		SignedOn: signed, EffectiveFrom: effective, RegisteredBy: actor,
	})
	if err != nil {
		ispoWriteError(w, err)
		return
	}
	d.ispoAudit(tenant, actor, "ispo.instrument_registered", inst.ID, map[string]any{
		"instrument": inst, "superseded": superseded,
	})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{
		"instrument": inst, "superseded": superseded,
	})
}

// ispoListInstruments handles GET /api/v1/ispo/instruments?employer_id= —
// the register view (newest-first; employer_id optional).
func (d *deps) ispoListInstruments(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.ispoEngine(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	ispoEnsureRestored(r.Context(), eng, tenant)
	insts := eng.Instruments(tenant, strings.TrimSpace(r.URL.Query().Get("employer_id")))
	if insts == nil {
		insts = []ispo.Instrument{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"instruments": insts})
}

// ispoSuspendInstrument handles POST /api/v1/ispo/instruments/{id}/suspend.
func (d *deps) ispoSuspendInstrument(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.ispoEngine(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	ispoEnsureRestored(r.Context(), eng, tenant)
	inst, err := eng.Suspend(tenant, r.PathValue("id"))
	if err != nil {
		ispoWriteError(w, err)
		return
	}
	d.ispoAudit(tenant, actorOf(r), "ispo.instrument_suspended", inst.ID, inst)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"instrument": inst})
}

// ispoRevokeInstrument handles POST /api/v1/ispo/instruments/{id}/revoke
// (terminal).
func (d *deps) ispoRevokeInstrument(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.ispoEngine(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	ispoEnsureRestored(r.Context(), eng, tenant)
	inst, err := eng.Revoke(tenant, r.PathValue("id"))
	if err != nil {
		ispoWriteError(w, err)
		return
	}
	d.ispoAudit(tenant, actorOf(r), "ispo.instrument_revoked", inst.ID, inst)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"instrument": inst})
}

// ispoExecuteDeduction handles POST
// /api/v1/ispo/deductions/{instrumentId}/{period}/execute {amount_kobo} —
// record the cash deducted at source; posts Dr faac-clearing / Cr
// contribution-suspense with the idempotent ref. Zero or late execution
// flags a SHORTFALL (ISPO-provenance arrears; penalty accrual stays in
// the jobPenaltiesAccrue path).
func (d *deps) ispoExecuteDeduction(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.ispoEngine(w)
	if eng == nil {
		return
	}
	var in struct {
		AmountKobo int64 `json:"amount_kobo"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	instrumentID, period := r.PathValue("instrumentId"), r.PathValue("period")
	ispoEnsureRestored(r.Context(), eng, tenant)
	ded, err := eng.RecordExecution(tenant, instrumentID, period, money.Kobo(in.AmountKobo), time.Now().UTC())
	if err != nil {
		ispoWriteError(w, err)
		return
	}
	action := "ispo.deduction_executed"
	if ded.Status == ispo.Shortfall {
		action = "ispo.deduction_shortfall"
	}
	d.ispoAudit(tenant, actorOf(r), action, instrumentID+"|"+period, ded)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"deduction": ded})
}

// ispoWaiveDeduction handles POST
// /api/v1/ispo/deductions/{instrumentId}/{period}/waive {reason} — staff
// waiver under dual control (waver != registrar).
func (d *deps) ispoWaiveDeduction(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.ispoEngine(w)
	if eng == nil {
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	instrumentID, period := r.PathValue("instrumentId"), r.PathValue("period")
	actor := actorOf(r)
	ispoEnsureRestored(r.Context(), eng, tenant)
	ded, err := eng.Waive(tenant, instrumentID, period, actor, in.Reason)
	if err != nil {
		ispoWriteError(w, err)
		return
	}
	d.ispoAudit(tenant, actor, "ispo.deduction_waived", instrumentID+"|"+period, ded)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"deduction": ded})
}

// ispoComplianceReport handles GET
// /api/v1/ispo/compliance?employer_id=&from=&to= — the employer's ISPO
// compliance summary over the inclusive period range.
func (d *deps) ispoComplianceReport(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.ispoEngine(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	employerID := strings.TrimSpace(r.URL.Query().Get("employer_id"))
	if employerID == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("employer_id is required"))
		return
	}
	ispoEnsureRestored(r.Context(), eng, tenant)
	rep, err := eng.ComplianceReport(tenant, employerID,
		strings.TrimSpace(r.URL.Query().Get("from")), strings.TrimSpace(r.URL.Query().Get("to")))
	if err != nil {
		ispoWriteError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"report": rep})
}

// --- end Wave 15 Track C: ISPO ---
