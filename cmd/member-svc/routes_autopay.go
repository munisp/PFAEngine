package main

// routes_autopay.go — Wave 13 (Track D): standing micro-debit (autopay)
// plan self-service routes (C1 funded-account activation).
//
// A member (or staff on their behalf) registers a recurring contribution
// mandate: amount (>= ₦100 = 10000 kobo) + frequency (DAILY | WEEKLY |
// MONTHLY, with weekday / monthday as applicable) + collection rail
// (paystack | opay | nip — the same rails as instant top-ups). The
// scheduler-driven autopay-run job (see jobs.go, Wave 13 Track D block)
// executes due plans by creating one instant top-up per due run through
// the rail seam (idempotent ref autopay:{plan}|{yyyymmdd}); settlement
// rides the Wave-10 instant-rail webhook + recon fallback.
//
// Auth: member self-service — staff, or the member managing their OWN
// plans (Wave-6 OwnsRSA on member_id; unknown linkage fails closed).

import (
	"errors"
	"net/http"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/autopay"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/vendors"
)

// autopaySelfOrStaff gates member self-service: staff roles pass; a
// member claim must own the RSA the plan belongs to.
func autopaySelfOrStaff(w http.ResponseWriter, r *http.Request, memberID string) bool {
	if cl := authn.ClaimsOf(r); cl != nil && !cl.HasStaffRole() {
		if !cl.OwnsRSA(memberID) {
			httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
				errors.New("members may only manage their own autopay plans"))
			return false
		}
	}
	return true
}

// autopayKnownRail reports whether name is one of the supported instant
// collection rails. Configuration is resolved at RUN time by the job
// (fail-closed RAIL_UNCONFIGURED there); the route validates only the
// name so a typo never creates an un-runnable plan.
func autopayKnownRail(name string) bool {
	return name == vendors.RailPaystack || name == vendors.RailOPay || name == vendors.RailNIP
}

// autopayPlanError maps engine validation errors to HTTP responses.
func autopayPlanError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, autopay.ErrPlanNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, autopay.ErrTerminal):
		httpsrv.WriteError(w, http.StatusConflict, "PLAN_TERMINAL", err)
	case errors.Is(err, autopay.ErrAmountBelowMinimum),
		errors.Is(err, autopay.ErrBadFrequency),
		errors.Is(err, autopay.ErrBadWeekday),
		errors.Is(err, autopay.ErrBadMonthday),
		errors.Is(err, autopay.ErrMemberRequired):
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "BAD_PLAN", err)
	default:
		httpsrv.WriteError(w, http.StatusInternalServerError, "AUTOPAY_FAILED", err)
	}
}

// autopayPlanCreate handles POST /api/v1/members/{id}/autopay-plans —
// register a standing micro-debit mandate (member self-service or staff).
func (d *deps) autopayPlanCreate(w http.ResponseWriter, r *http.Request) {
	memberID := r.PathValue("id")
	var in struct {
		AmountKobo money.Kobo `json:"amount_kobo"`
		Frequency  string     `json:"frequency"`
		Weekday    *int       `json:"weekday,omitempty"`
		Monthday   *int       `json:"monthday,omitempty"`
		Rail       string     `json:"rail"`
		RailRef    string     `json:"rail_ref,omitempty"`
		// DeviceID is the OPTIONAL opaque client device id (Wave 26;
		// X-Device-ID header wins — see device.go). Plan registration is
		// the member-facing moment: the scheduled debit runs themselves
		// are server-side (no client request exists at debit time), so
		// the member-device edge is recorded in the member_device
		// registry (0042), never on the autopay_run row. Fail-open.
		DeviceID string `json:"device_id,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if _, ok := d.members.Person(memberID); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	if !autopaySelfOrStaff(w, r, memberID) {
		return
	}
	if !autopayKnownRail(in.Rail) {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_RAIL",
			errors.New("rail must be one of paystack|opay|nip"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := autopayEngine()
	autopayEnsureRestored(r.Context(), eng, tenant)
	plan, err := eng.CreatePlan(tenant, autopay.CreatePlanInput{
		MemberID: memberID, AmountKobo: in.AmountKobo,
		Frequency: autopay.Frequency(in.Frequency),
		Weekday:   in.Weekday, Monthday: in.Monthday,
		Rail: in.Rail, RailRef: in.RailRef,
	}, time.Now().UTC())
	if err != nil {
		autopayPlanError(w, err)
		return
	}
	// Wave 26: OPTIONAL device capture (fail-open) at the member-facing
	// registration moment — see the DeviceID field comment.
	deviceID := deviceIDFrom(r, in.DeviceID)
	d.registerDevice(r.Context(), tenant, memberID, deviceID)
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
		Action: "autopay.plan_created", EntityType: "autopay_plan", EntityID: plan.ID,
		After: map[string]any{
			"member_id": plan.MemberID, "amount_kobo": int64(plan.AmountKobo),
			"frequency": plan.Frequency, "rail": plan.Rail,
			"next_run_on": plan.NextRunOn.Format("2006-01-02"),
			// Only the capture fact is audited, never the raw id.
			"device_captured": deviceID != "",
		}})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"plan": plan})
}

// autopayPlanList handles GET /api/v1/members/{id}/autopay-plans — the
// member's mandates (member self-service or staff).
func (d *deps) autopayPlanList(w http.ResponseWriter, r *http.Request) {
	memberID := r.PathValue("id")
	if _, ok := d.members.Person(memberID); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	if !autopaySelfOrStaff(w, r, memberID) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := autopayEngine()
	autopayEnsureRestored(r.Context(), eng, tenant)
	plans := eng.Plans(tenant, memberID)
	if plans == nil {
		plans = []autopay.Plan{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"member_id": memberID, "plans": plans,
	})
}

// autopayPlanTransition is the shared core of the pause/resume/cancel
// routes: member self-service (OwnsRSA on the plan's member) or staff.
func (d *deps) autopayPlanTransition(w http.ResponseWriter, r *http.Request, action string) {
	tenant := httpsrv.TenantOf(r)
	eng := autopayEngine()
	autopayEnsureRestored(r.Context(), eng, tenant)
	planID := r.PathValue("planId")
	plan, ok := eng.Plan(tenant, planID)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND",
			errors.New("autopay plan not found"))
		return
	}
	if !autopaySelfOrStaff(w, r, plan.MemberID) {
		return
	}
	var (
		upd         autopay.Plan
		err         error
		auditAction string
	)
	switch action {
	case "pause":
		upd, err = eng.Pause(tenant, planID)
		auditAction = "autopay.plan_paused"
	case "resume":
		upd, err = eng.Resume(tenant, planID, time.Now().UTC())
		auditAction = "autopay.plan_resumed"
	case "cancel":
		upd, err = eng.Cancel(tenant, planID)
		auditAction = "autopay.plan_cancelled"
	default:
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_ACTION",
			errors.New("action must be pause|resume|cancel"))
		return
	}
	if err != nil {
		autopayPlanError(w, err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
		Action: auditAction, EntityType: "autopay_plan", EntityID: planID,
		After: map[string]any{
			"member_id": upd.MemberID, "status": upd.Status,
			"fail_count":  upd.FailCount,
			"next_run_on": upd.NextRunOn.Format("2006-01-02"),
		}})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"plan": upd})
}

// autopayPlanPause handles POST /api/v1/autopay-plans/{planId}/pause.
func (d *deps) autopayPlanPause(w http.ResponseWriter, r *http.Request) {
	d.autopayPlanTransition(w, r, "pause")
}

// autopayPlanResume handles POST /api/v1/autopay-plans/{planId}/resume.
func (d *deps) autopayPlanResume(w http.ResponseWriter, r *http.Request) {
	d.autopayPlanTransition(w, r, "resume")
}

// autopayPlanCancel handles POST /api/v1/autopay-plans/{planId}/cancel.
func (d *deps) autopayPlanCancel(w http.ResponseWriter, r *http.Request) {
	d.autopayPlanTransition(w, r, "cancel")
}
