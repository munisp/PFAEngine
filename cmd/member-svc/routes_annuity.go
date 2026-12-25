package main

// routes_annuity.go — Wave 13 (Track F): the C3 retirement-income
// marketplace — (a) the ANNUITY MARKETPLACE quote register + member-facing
// comparison and (b) the PROGRAMMED-WITHDRAWAL AUTOPAY payout schedules.
//
// Staff maintain the insurer quote register (insurer, NAICOM licence,
// monthly income per ₦1m of purchase price by age band / sex / guarantee
// period, effectiveness window). Members (OwnsRSA) or staff run the
// COMPARISON: given a purchase price + age + sex, the engine ranks the
// ACTIVE quotes in force and returns monthly income estimates with the
// spread vs best — always flagged illustrative_only with the mandatory
// disclaimer (indicative offers, never binding rates).
//
// Members (OwnsRSA) or staff opt a retiree into an automatic monthly
// drawdown payout calendar: FIXED_AMOUNT (amount_kobo) or PCT_BALANCE
// (pct_mille per-mille of the RSA balance), paid on monthday (1–28) to a
// bank reference. The scheduler-driven autopay-calendar-run job (cron
// SCHED_AUTOPAY_CALENDAR, 06:53; see the Wave 13 Track F block in
// jobs.go) executes due schedules through the payout ledger path
// (idempotent ref autopay-cal:{schedule}|{yyyymm}).
//
// Auth: quote register is staff-only; comparison + schedules are member
// self-service (Wave-6 OwnsRSA on member_id; unknown linkage fails
// closed) or staff.

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/annuity"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
)

// annuitySelfOrStaff gates member self-service: staff roles pass; a
// member claim must own the RSA the schedule/comparison belongs to.
func annuitySelfOrStaff(w http.ResponseWriter, r *http.Request, memberID string) bool {
	if cl := authn.ClaimsOf(r); cl != nil && !cl.HasStaffRole() {
		if !cl.OwnsRSA(memberID) {
			httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
				errors.New("members may only manage their own annuity comparison and withdrawal schedules"))
			return false
		}
	}
	return true
}

// annuityQuoteError maps register engine errors to HTTP responses.
func annuityQuoteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, annuity.ErrQuoteNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, annuity.ErrBadAgeBand),
		errors.Is(err, annuity.ErrBadSex),
		errors.Is(err, annuity.ErrLicenceRequired),
		errors.Is(err, annuity.ErrIncomeNonPositive),
		errors.Is(err, annuity.ErrBadEffectiveWindow),
		errors.Is(err, annuity.ErrPurchaseNonPositive),
		errors.Is(err, annuity.ErrBadMemberAge):
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "BAD_QUOTE", err)
	default:
		httpsrv.WriteError(w, http.StatusInternalServerError, "ANNUITY_FAILED", err)
	}
}

// annuityScheduleError maps schedule engine errors to HTTP responses.
func annuityScheduleError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, annuity.ErrScheduleNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, annuity.ErrScheduleTerminal):
		httpsrv.WriteError(w, http.StatusConflict, "SCHEDULE_TERMINAL", err)
	case errors.Is(err, annuity.ErrBadKind),
		errors.Is(err, annuity.ErrBadAmount),
		errors.Is(err, annuity.ErrBadPct),
		errors.Is(err, annuity.ErrBadMonthday),
		errors.Is(err, annuity.ErrBankRefRequired),
		errors.Is(err, annuity.ErrMemberRequired):
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "BAD_SCHEDULE", err)
	default:
		httpsrv.WriteError(w, http.StatusInternalServerError, "ANNUITY_FAILED", err)
	}
}

// annuityQuoteCreate handles POST /api/v1/annuity/quotes — staff register
// an insurer's indicative annuity quote (monthly income per ₦1m purchase
// price for one age band / sex / guarantee bucket over an effectiveness
// window).
func (d *deps) annuityQuoteCreate(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		InsurerName       string     `json:"insurer_name"`
		InsurerLicence    string     `json:"insurer_licence"`
		ProductName       string     `json:"product_name"`
		MinAge            int        `json:"min_age"`
		MaxAge            int        `json:"max_age"`
		Sex               string     `json:"sex"`
		GuaranteeYears    int        `json:"guarantee_years"`
		MonthlyPerMillion money.Kobo `json:"monthly_income_per_million_kobo"`
		EffectiveFrom     string     `json:"effective_from"`
		EffectiveTo       *string    `json:"effective_to,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	from, err := time.Parse("2006-01-02", strings.TrimSpace(in.EffectiveFrom))
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("effective_from must be YYYY-MM-DD"))
		return
	}
	var to *time.Time
	if in.EffectiveTo != nil && strings.TrimSpace(*in.EffectiveTo) != "" {
		t, terr := time.Parse("2006-01-02", strings.TrimSpace(*in.EffectiveTo))
		if terr != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
				errors.New("effective_to must be YYYY-MM-DD"))
			return
		}
		to = &t
	}
	tenant := httpsrv.TenantOf(r)
	eng := annuityEngine()
	annuityEnsureRestored(r.Context(), eng, tenant)
	q, err := eng.RegisterQuote(tenant, annuity.RegisterQuoteInput{
		InsurerName: in.InsurerName, InsurerLicence: in.InsurerLicence,
		ProductName: in.ProductName, MinAge: in.MinAge, MaxAge: in.MaxAge,
		Sex:               annuity.QuoteSex(strings.ToUpper(strings.TrimSpace(in.Sex))),
		GuaranteeYears:    in.GuaranteeYears,
		MonthlyPerMillion: in.MonthlyPerMillion,
		EffectiveFrom:     from, EffectiveTo: to,
	}, time.Now().UTC())
	if err != nil {
		annuityQuoteError(w, err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
		Action: "annuity.quote_registered", EntityType: "annuity_quote", EntityID: q.ID,
		After: map[string]any{
			"insurer_name": q.InsurerName, "insurer_licence": q.InsurerLicence,
			"product_name": q.ProductName, "min_age": q.MinAge, "max_age": q.MaxAge,
			"sex": q.Sex, "guarantee_years": q.GuaranteeYears,
			"monthly_income_per_million_kobo": int64(q.MonthlyPerMillion),
			"effective_from":                  q.EffectiveFrom.Format("2006-01-02"),
		}})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"quote": q})
}

// annuityQuoteList handles GET /api/v1/annuity/quotes — the staff view of
// the register (all statuses, oldest first).
func (d *deps) annuityQuoteList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := annuityEngine()
	annuityEnsureRestored(r.Context(), eng, tenant)
	quotes := eng.Quotes(tenant)
	if quotes == nil {
		quotes = []annuity.AnnuityQuote{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"quotes": quotes})
}

// annuityQuoteWithdraw handles POST /api/v1/annuity/quotes/{id}/withdraw
// — staff pull a quote from the marketplace (terminal WITHDRAWN;
// idempotent, history retained).
func (d *deps) annuityQuoteWithdraw(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := annuityEngine()
	annuityEnsureRestored(r.Context(), eng, tenant)
	q, err := eng.WithdrawQuote(tenant, r.PathValue("id"))
	if err != nil {
		annuityQuoteError(w, err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
		Action: "annuity.quote_withdrawn", EntityType: "annuity_quote", EntityID: q.ID,
		After: map[string]any{"insurer_name": q.InsurerName, "status": q.Status}})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"quote": q})
}

// annuityComparison handles
// GET /api/v1/members/{id}/annuity-comparison?purchase_kobo=&age=&sex=
// — the member-facing C3 marketplace comparison (member OwnsRSA or
// staff). Ranks the ACTIVE quotes in force today that match the age band
// and sex, best monthly income first; the response ALWAYS carries
// illustrative_only=true plus the mandatory disclaimer.
func (d *deps) annuityComparison(w http.ResponseWriter, r *http.Request) {
	memberID := r.PathValue("id")
	if _, ok := d.members.Person(memberID); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	if !annuitySelfOrStaff(w, r, memberID) {
		return
	}
	q := r.URL.Query()
	purchase, err := strconv.ParseInt(strings.TrimSpace(q.Get("purchase_kobo")), 10, 64)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("purchase_kobo must be an integer"))
		return
	}
	age, err := strconv.Atoi(strings.TrimSpace(q.Get("age")))
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("age must be an integer"))
		return
	}
	sex := annuity.QuoteSex(strings.ToUpper(strings.TrimSpace(q.Get("sex"))))
	tenant := httpsrv.TenantOf(r)
	eng := annuityEngine()
	annuityEnsureRestored(r.Context(), eng, tenant)
	cmp, err := eng.Compare(tenant, memberID, money.Kobo(purchase), age, sex, time.Now().UTC())
	if err != nil {
		annuityQuoteError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"comparison": cmp})
}

// withdrawalScheduleCreate handles
// POST /api/v1/members/{id}/withdrawal-schedules — opt the retiree into
// an automatic monthly drawdown payout calendar (member self-service or
// staff).
func (d *deps) withdrawalScheduleCreate(w http.ResponseWriter, r *http.Request) {
	memberID := r.PathValue("id")
	var in struct {
		Kind       string      `json:"kind"`
		AmountKobo *money.Kobo `json:"amount_kobo,omitempty"`
		PctMille   *int        `json:"pct_mille,omitempty"`
		Monthday   int         `json:"monthday"`
		BankRef    string      `json:"bank_ref"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if _, ok := d.members.Person(memberID); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	if !annuitySelfOrStaff(w, r, memberID) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := annuityEngine()
	annuityEnsureRestored(r.Context(), eng, tenant)
	s, err := eng.CreateSchedule(tenant, annuity.CreateScheduleInput{
		MemberID: memberID, Kind: annuity.ScheduleKind(strings.ToUpper(strings.TrimSpace(in.Kind))),
		AmountKobo: in.AmountKobo, PctMille: in.PctMille,
		Monthday: in.Monthday, BankRef: in.BankRef,
	}, time.Now().UTC())
	if err != nil {
		annuityScheduleError(w, err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
		Action: "annuity.schedule_created", EntityType: "withdrawal_schedule", EntityID: s.ID,
		After: map[string]any{
			"member_id": s.MemberID, "kind": s.Kind, "monthday": s.Monthday,
			"bank_ref": s.BankRef, "next_run_on": s.NextRunOn.Format("2006-01-02"),
		}})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"schedule": s})
}

// withdrawalScheduleList handles
// GET /api/v1/members/{id}/withdrawal-schedules — the member's payout
// calendars (member self-service or staff).
func (d *deps) withdrawalScheduleList(w http.ResponseWriter, r *http.Request) {
	memberID := r.PathValue("id")
	if _, ok := d.members.Person(memberID); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	if !annuitySelfOrStaff(w, r, memberID) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := annuityEngine()
	annuityEnsureRestored(r.Context(), eng, tenant)
	schedules := eng.Schedules(tenant, memberID)
	if schedules == nil {
		schedules = []annuity.Schedule{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"member_id": memberID, "schedules": schedules,
	})
}

// withdrawalScheduleTransition is the shared core of the
// pause/resume/cancel routes: member self-service (OwnsRSA on the
// schedule's member) or staff.
func (d *deps) withdrawalScheduleTransition(w http.ResponseWriter, r *http.Request, action string) {
	tenant := httpsrv.TenantOf(r)
	eng := annuityEngine()
	annuityEnsureRestored(r.Context(), eng, tenant)
	scheduleID := r.PathValue("id")
	s, ok := eng.Schedule(tenant, scheduleID)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND",
			errors.New("withdrawal schedule not found"))
		return
	}
	if !annuitySelfOrStaff(w, r, s.MemberID) {
		return
	}
	var (
		upd         annuity.Schedule
		err         error
		auditAction string
	)
	switch action {
	case "pause":
		upd, err = eng.PauseSchedule(tenant, scheduleID)
		auditAction = "annuity.schedule_paused"
	case "resume":
		upd, err = eng.ResumeSchedule(tenant, scheduleID, time.Now().UTC())
		auditAction = "annuity.schedule_resumed"
	case "cancel":
		upd, err = eng.CancelSchedule(tenant, scheduleID)
		auditAction = "annuity.schedule_cancelled"
	default:
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_ACTION",
			errors.New("action must be pause|resume|cancel"))
		return
	}
	if err != nil {
		annuityScheduleError(w, err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
		Action: auditAction, EntityType: "withdrawal_schedule", EntityID: scheduleID,
		After: map[string]any{
			"member_id": upd.MemberID, "status": upd.Status,
			"fail_count":  upd.FailCount,
			"next_run_on": upd.NextRunOn.Format("2006-01-02"),
		}})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"schedule": upd})
}

// withdrawalSchedulePause handles POST /api/v1/withdrawal-schedules/{id}/pause.
func (d *deps) withdrawalSchedulePause(w http.ResponseWriter, r *http.Request) {
	d.withdrawalScheduleTransition(w, r, "pause")
}

// withdrawalScheduleResume handles POST /api/v1/withdrawal-schedules/{id}/resume.
func (d *deps) withdrawalScheduleResume(w http.ResponseWriter, r *http.Request) {
	d.withdrawalScheduleTransition(w, r, "resume")
}

// withdrawalScheduleCancel handles POST /api/v1/withdrawal-schedules/{id}/cancel.
func (d *deps) withdrawalScheduleCancel(w http.ResponseWriter, r *http.Request) {
	d.withdrawalScheduleTransition(w, r, "cancel")
}
