package main

// routes_accrued.go — Wave 15 Track B: accrued-rights actuarial valuation
// routes (staff). Employees who worked under the Defined Benefits scheme
// before CPS adoption carry ACCRUED PENSION RIGHTS the employer must fund
// (federally a COBRA bond; states via the RBBRFA — Track A's funded ratio
// consumes the Outstanding seam).
//
// THE MODEL IS AN ASSUMED-MODEL: params are per-run inputs and every
// response carries actuarial_review_required=true — the numbers are
// bond-documentation inputs pending actuary sign-off, never actuarial
// advice. The dual-control lifecycle COMPUTED -> REVIEWED -> SUBMITTED is
// engine-enforced (reviewer != computer); only SUBMITTED is terminal and
// feeds Outstanding. The batch rows are explicit member inputs (staged
// from the Wave 10 legacy ingestion books), never direct member-engine
// reads — the valuation is exactly reproducible from its stored payload.
//
// Auth: all routes are staff-only (requireStaff on the verified claims);
// the reviewer/submitter/computer identity is the verified claims actor
// (authn.ActorOf), never a caller-supplied header.

import (
	"context"
	"encoding/csv"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/accrued"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/store"
)

// accruedEngine lazily builds the process-singleton accrued-rights engine
// (mirroring the annuityEngine pattern, which keeps the Wave-3 deps
// struct untouched). Postgres write-through attaches when DATABASE_URL is
// set; the engine is in-memory otherwise (dev/test). The routes below
// share the same engine, and the DB is the shared state between replicas
// — both Restore DB-wins.
var (
	accruedOnce sync.Once
	accruedVal  *accrued.Engine
)

func accruedEngine() *accrued.Engine {
	accruedOnce.Do(func() {
		accruedVal = accrued.NewEngine()
		if dsn := httpsrv.Getenv("DATABASE_URL", ""); dsn != "" {
			db, err := store.Open(context.Background(), dsn)
			if err != nil {
				log.Printf("member-svc: accrued store open failed (in-memory engine): %v", err)
				return
			}
			accruedVal.AttachRepo(store.NewAccruedRepo(db))
			log.Printf("member-svc: accrued valuations persist to Postgres (0034_accrued)")
		}
	})
	return accruedVal
}

// accruedEnsureRestored lazily rehydrates a tenant's runs and rights into
// the engine (idempotent per tenant; a restore failure retries on the
// next touch — fail-loud in the logs, never silently skipped).
func accruedEnsureRestored(ctx context.Context, eng *accrued.Engine, tenant string) {
	if eng.Restored(tenant) {
		return
	}
	if err := eng.Restore(ctx, tenant); err != nil {
		log.Printf("member-svc: accrued restore %s: %v", tenant, err)
	}
}

// accruedActor is the verified caller identity stamped on lifecycle
// transitions (dual control compares it against the computer). Falls
// back to "staff" for the dev-mode header bridge with no X-Actor.
func accruedActor(r *http.Request) string {
	if actor := strings.TrimSpace(authn.ActorOf(r)); actor != "" {
		return actor
	}
	return "staff"
}

// accruedError maps engine errors to HTTP responses.
func accruedError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, accrued.ErrRunNotFound), errors.Is(err, accrued.ErrRightNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, accrued.ErrRunTerminal),
		errors.Is(err, accrued.ErrNotReviewed),
		errors.Is(err, accrued.ErrNotSubmitted):
		httpsrv.WriteError(w, http.StatusConflict, "BAD_STATE", err)
	case errors.Is(err, accrued.ErrBadAccrualRate),
		errors.Is(err, accrued.ErrBadEscalation),
		errors.Is(err, accrued.ErrBadDiscount),
		errors.Is(err, accrued.ErrNetNonPositive),
		errors.Is(err, accrued.ErrBadRetirementAge),
		errors.Is(err, accrued.ErrBadLifeExpectancy),
		errors.Is(err, accrued.ErrEmployerRequired),
		errors.Is(err, accrued.ErrNoRows),
		errors.Is(err, accrued.ErrMemberRefRequired),
		errors.Is(err, accrued.ErrDuplicateMemberRef),
		errors.Is(err, accrued.ErrBadDates),
		errors.Is(err, accrued.ErrBadSalary),
		errors.Is(err, accrued.ErrDualControl),
		errors.Is(err, accrued.ErrBadRedeemAmount),
		errors.Is(err, accrued.ErrOverRedeem):
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "BAD_VALUATION", err)
	default:
		httpsrv.WriteError(w, http.StatusInternalServerError, "ACCRUED_FAILED", err)
	}
}

// accruedDate parses a YYYY-MM-DD batch date.
func accruedDate(s string) (time.Time, error) {
	return time.Parse("2006-01-02", strings.TrimSpace(s))
}

// accruedValuationCreate handles POST /api/v1/accrued/valuations — staff
// submit one employer's valuation batch (params + explicit member rows,
// staged from the legacy ingestion books). The engine validates the whole
// batch all-or-nothing, computes every member's accrued right with the
// deterministic ASSUMED-MODEL factor math, and records the run COMPUTED.
func (d *deps) accruedValuationCreate(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		EmployerID string `json:"employer_id"`
		Notes      string `json:"notes,omitempty"`
		Params     struct {
			AccrualRateMille    int64 `json:"accrual_rate_mille"`
			SalaryEscalationBps int64 `json:"salary_escalation_bps"`
			DiscountBps         int64 `json:"discount_bps"`
			RetirementAge       int   `json:"retirement_age"`
			LifeExpectancyYears int   `json:"life_expectancy_years"`
		} `json:"params"`
		Rows []struct {
			MemberRef                string     `json:"member_ref"`
			DOB                      string     `json:"dob"`
			HireDate                 string     `json:"hire_date"`
			TransitionDate           string     `json:"transition_date"`
			TerminalAnnualSalaryKobo money.Kobo `json:"terminal_annual_salary_kobo"`
		} `json:"rows"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	params := accrued.Params{
		AccrualRateMille:    in.Params.AccrualRateMille,
		SalaryEscalationBps: in.Params.SalaryEscalationBps,
		DiscountBps:         in.Params.DiscountBps,
		RetirementAge:       in.Params.RetirementAge,
		LifeExpectancyYears: in.Params.LifeExpectancyYears,
	}
	rows := make([]accrued.Row, 0, len(in.Rows))
	for _, rin := range in.Rows {
		dob, err := accruedDate(rin.DOB)
		if err != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
				errors.New("dob must be YYYY-MM-DD"))
			return
		}
		hire, err := accruedDate(rin.HireDate)
		if err != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
				errors.New("hire_date must be YYYY-MM-DD"))
			return
		}
		transition, err := accruedDate(rin.TransitionDate)
		if err != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
				errors.New("transition_date must be YYYY-MM-DD"))
			return
		}
		rows = append(rows, accrued.Row{
			MemberRef: rin.MemberRef, DOB: dob, HireDate: hire,
			TransitionDate: transition, TerminalAnnualSalaryKobo: rin.TerminalAnnualSalaryKobo,
		})
	}
	tenant := httpsrv.TenantOf(r)
	eng := accruedEngine()
	accruedEnsureRestored(r.Context(), eng, tenant)
	run, rights, err := eng.RunValuation(tenant, strings.TrimSpace(in.EmployerID),
		params, rows, accruedActor(r), time.Now().UTC())
	if err != nil {
		accruedError(w, err)
		return
	}
	if notes := strings.TrimSpace(in.Notes); notes != "" {
		run.Notes = notes // response echo only; notes persist on the run row
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
		Action: "accrued.valuation_computed", EntityType: "accrued_valuation_run", EntityID: run.ID,
		After: map[string]any{
			"employer_id": run.EmployerID, "members": run.Members,
			"total_accrued_kobo": int64(run.TotalAccruedKobo),
			"computed_by":        run.ComputedBy,
		}})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{
		"run": run, "rights": rights,
		"actuarial_review_required": true,
	})
}

// accruedValuationList handles GET /api/v1/accrued/valuations — the staff
// register of the tenant's valuation runs, oldest first.
func (d *deps) accruedValuationList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := accruedEngine()
	accruedEnsureRestored(r.Context(), eng, tenant)
	runs := eng.Runs(tenant)
	if runs == nil {
		runs = []accrued.Run{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"runs": runs, "actuarial_review_required": true,
	})
}

// accruedValuationGet handles GET /api/v1/accrued/valuations/{id} — one
// run with its per-member rows.
func (d *deps) accruedValuationGet(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := accruedEngine()
	accruedEnsureRestored(r.Context(), eng, tenant)
	run, ok := eng.Run(tenant, r.PathValue("id"))
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND",
			errors.New("accrued valuation run not found"))
		return
	}
	rights := eng.Rights(tenant, run.ID)
	if rights == nil {
		rights = []accrued.Right{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"run": run, "rights": rights,
		"actuarial_review_required": true,
	})
}

// accruedValuationReview handles
// POST /api/v1/accrued/valuations/{id}/review — the dual-control sign-off:
// COMPUTED -> REVIEWED, reviewer != computer (engine-enforced maker-
// checker). Idempotent on an already-REVIEWED run.
func (d *deps) accruedValuationReview(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := accruedEngine()
	accruedEnsureRestored(r.Context(), eng, tenant)
	run, err := eng.ReviewRun(tenant, r.PathValue("id"), accruedActor(r), time.Now().UTC())
	if err != nil {
		accruedError(w, err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
		Action: "accrued.valuation_reviewed", EntityType: "accrued_valuation_run", EntityID: run.ID,
		After: map[string]any{
			"employer_id": run.EmployerID, "status": run.Status,
			"computed_by": run.ComputedBy, "reviewed_by": run.ReviewedBy,
		}})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"run": run, "actuarial_review_required": true,
	})
}

// accruedValuationSubmit handles
// POST /api/v1/accrued/valuations/{id}/submit — REVIEWED -> SUBMITTED
// (terminal; the version sent for bond documentation and the only status
// Outstanding counts). Idempotent on an already-SUBMITTED run.
func (d *deps) accruedValuationSubmit(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := accruedEngine()
	accruedEnsureRestored(r.Context(), eng, tenant)
	run, err := eng.SubmitRun(tenant, r.PathValue("id"), time.Now().UTC())
	if err != nil {
		accruedError(w, err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
		Action: "accrued.valuation_submitted", EntityType: "accrued_valuation_run", EntityID: run.ID,
		After: map[string]any{
			"employer_id": run.EmployerID, "status": run.Status,
			"total_accrued_kobo": int64(run.TotalAccruedKobo),
		}})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"run": run, "actuarial_review_required": true,
	})
}

// accruedValuationRedeem handles
// POST /api/v1/accrued/valuations/{id}/redeem — the redemption hook: when
// a redemption happens against a grant, the member's accrued right is
// marked redeemed so the RBBRFA Outstanding seam nets down. Only
// SUBMITTED runs accept redemptions; the cumulative redeemed amount can
// never exceed the member's accrued right (fail-closed 422).
func (d *deps) accruedValuationRedeem(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		MemberRef  string     `json:"member_ref"`
		AmountKobo money.Kobo `json:"amount_kobo"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := accruedEngine()
	accruedEnsureRestored(r.Context(), eng, tenant)
	right, err := eng.Redeem(tenant, r.PathValue("id"),
		strings.TrimSpace(in.MemberRef), in.AmountKobo)
	if err != nil {
		accruedError(w, err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
		Action: "accrued.right_redeemed", EntityType: "accrued_right",
		EntityID: right.RunID + "/" + right.MemberRef,
		After: map[string]any{
			"member_ref": right.MemberRef, "redeemed_kobo": int64(right.RedeemedKobo),
			"remaining_kobo": int64(right.Remaining()),
		}})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"right": right, "actuarial_review_required": true,
	})
}

// accruedOutstanding handles
// GET /api/v1/accrued/outstanding?employer_id= — the RBBRFA funded-ratio
// liability seam (Track A's LiabilitySource): the sum over the employer's
// SUBMITTED runs of un-redeemed accrued balances. Fails closed honestly:
// 404 when the employer has no submitted run at all (never a silent zero
// liability).
func (d *deps) accruedOutstanding(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	employer := strings.TrimSpace(r.URL.Query().Get("employer_id"))
	if employer == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("employer_id query parameter is required"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := accruedEngine()
	accruedEnsureRestored(r.Context(), eng, tenant)
	kobo, ok := eng.Outstanding(tenant, employer)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NO_SUBMITTED_RUN",
			errors.New("employer has no submitted accrued-rights valuation"))
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"employer_id": employer, "outstanding_kobo": kobo,
		"actuarial_review_required": true,
	})
}

// accruedValuationExport handles
// GET /api/v1/accrued/valuations/{id}/export — the bond-documentation
// CSV: one row per member with the inputs, derived service years,
// computed accrued right, redeemed kobo, and the integer per-mille
// factors (×1000; see internal/accrued/factors.go).
func (d *deps) accruedValuationExport(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := accruedEngine()
	accruedEnsureRestored(r.Context(), eng, tenant)
	run, ok := eng.Run(tenant, r.PathValue("id"))
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND",
			errors.New("accrued valuation run not found"))
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition",
		`attachment; filename="accrued-`+run.ID+`.csv"`)
	w.WriteHeader(http.StatusOK)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{
		"member_ref", "dob", "hire_date", "transition_date",
		"service_years_mille", "terminal_annual_salary_kobo",
		"annual_pension_kobo", "accrued_kobo", "redeemed_kobo",
		"annuity_factor_mille", "escalation_factor_mille", "discount_factor_mille",
	})
	const dateFmt = "2006-01-02"
	for _, right := range eng.Rights(tenant, run.ID) {
		_ = cw.Write([]string{
			right.MemberRef,
			right.DOB.Format(dateFmt),
			right.HireDate.Format(dateFmt),
			right.TransitionDate.Format(dateFmt),
			strconv.FormatInt(right.ServiceYearsMille, 10),
			strconv.FormatInt(int64(right.TerminalAnnualSalaryKobo), 10),
			strconv.FormatInt(int64(right.AnnualPensionKobo), 10),
			strconv.FormatInt(int64(right.AccruedKobo), 10),
			strconv.FormatInt(int64(right.RedeemedKobo), 10),
			strconv.FormatInt(right.Factors.AnnuityFactorMille, 10),
			strconv.FormatInt(right.Factors.EscalationFactorMille, 10),
			strconv.FormatInt(right.Factors.DiscountFactorMille, 10),
		})
	}
	cw.Flush()
}
