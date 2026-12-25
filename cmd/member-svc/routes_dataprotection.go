package main

// Wave 13 (Track C): NDPA 2023 + GAID 2025 data-protection register and
// PenCom Revised ICT Guidelines / PPP Guidelines VAPT evidence pack —
// staff handlers. The engine (internal/dataprotection) keeps the in-memory
// register with Postgres write-through (internal/store.DPRepo,
// db/migrations/0028_dataprotection.sql); every state change mirrors into
// the WORM audit chain via the engine audit hook wired in main.go. GET
// /api/v1/compliance/pack is the consolidated board/PenCom evidence pack.
//
// All routes are staff-gated (compliance surface). Date fields accept
// YYYY-MM-DD or RFC3339.

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/dataprotection"
	"github.com/munisp/pfaengine/internal/httpsrv"
)

// dpEngine returns the data-protection register, lazily creating a
// per-deps in-memory engine (with the audit hook) when the Wave-13 wiring
// did not run — that keeps newTestDeps-built servers working without the
// DATABASE_URL boot path.
func (d *deps) dpEngine() *dataprotection.Engine {
	if d.dp != nil {
		return d.dp
	}
	d.dpMu.Lock()
	defer d.dpMu.Unlock()
	if d.dpFallback == nil {
		d.dpFallback = dataprotection.NewEngine()
		if d.audit != nil {
			aud := d.audit
			d.dpFallback.SetAuditHook(func(ev dataprotection.AuditEvent) {
				aud.Append(audit.Record{
					TenantID: ev.TenantID, Actor: ev.Actor, Action: ev.Action,
					EntityType: ev.EntityType, EntityID: ev.EntityID, After: ev.After,
				})
			})
		}
	}
	return d.dpFallback
}

// dpError maps engine errors onto HTTP status codes.
func dpError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, dataprotection.ErrNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, dataprotection.ErrBadTransition):
		httpsrv.WriteError(w, http.StatusConflict, "CONFLICT", err)
	case errors.Is(err, dataprotection.ErrBadInput), errors.Is(err, dataprotection.ErrActorRequired):
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
	default:
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
	}
}

// parseDateFlex accepts YYYY-MM-DD or RFC3339; an empty string yields the
// zero time (callers decide whether the field is mandatory).
func parseDateFlex(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid date %q (want YYYY-MM-DD or RFC3339)", s)
}

// ---- DPO appointment record (NDPA 2023 s.32) ------------------------------

func (d *deps) dpoAppoint(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		Name        string `json:"name"`
		Email       string `json:"email"`
		Phone       string `json:"phone"`
		AppointedAt string `json:"appointed_at"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	appointed, err := parseDateFlex(in.AppointedAt)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	dpo, err := d.dpEngine().AppointDPO(httpsrv.TenantOf(r), actorOf(r), dataprotection.DPOInput{
		Name: in.Name, Email: in.Email, Phone: in.Phone, AppointedAt: appointed,
	})
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, dpo)
}

func (d *deps) dpoList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.dpEngine()
	tenant := httpsrv.TenantOf(r)
	history := eng.DPOs(tenant)
	if history == nil {
		history = []dataprotection.DPO{}
	}
	out := map[string]any{"history": history}
	if active, ok := eng.ActiveDPO(tenant); ok {
		out["dpo"] = active
	}
	httpsrv.WriteJSON(w, http.StatusOK, out)
}

// ---- DPIA register (NDPA 2023 s.28) ---------------------------------------

func (d *deps) dpiaRegister(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		Title       string `json:"title"`
		Purpose     string `json:"purpose"`
		Risk        string `json:"risk"`
		Mitigations string `json:"mitigations"`
		ReviewDue   string `json:"review_due"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	reviewDue, err := parseDateFlex(in.ReviewDue)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	dpia, err := d.dpEngine().RegisterDPIA(httpsrv.TenantOf(r), actorOf(r), dataprotection.DPIAInput{
		Title: in.Title, Purpose: in.Purpose, Risk: dataprotection.RiskRating(strings.ToUpper(in.Risk)),
		Mitigations: in.Mitigations, ReviewDue: reviewDue,
	})
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, dpia)
}

func (d *deps) dpiaList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	out := d.dpEngine().DPIAs(httpsrv.TenantOf(r))
	if out == nil {
		out = []dataprotection.DPIA{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"dpias": out})
}

func (d *deps) dpiaApprove(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	dpia, err := d.dpEngine().ApproveDPIA(httpsrv.TenantOf(r), actorOf(r), r.PathValue("id"), time.Now().UTC())
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, dpia)
}

// ---- Processor agreements register (NDPA 2023 s.29) -----------------------

func (d *deps) processorRegister(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		Vendor    string `json:"vendor"`
		Purpose   string `json:"purpose"`
		SignedOn  string `json:"signed_on"`
		ExpiresOn string `json:"expires_on"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	signed, err := parseDateFlex(in.SignedOn)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	expires, err := parseDateFlex(in.ExpiresOn)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	p, err := d.dpEngine().RegisterProcessor(httpsrv.TenantOf(r), actorOf(r), dataprotection.ProcessorInput{
		Vendor: in.Vendor, Purpose: in.Purpose, SignedOn: signed, ExpiresOn: expires,
	})
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, p)
}

func (d *deps) processorList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	out := d.dpEngine().Processors(httpsrv.TenantOf(r))
	if out == nil {
		out = []dataprotection.ProcessorAgreement{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"processors": out})
}

// ---- Annual NDPC compliance audit returns (GAID 2025, due 31 March) -------

// auditReturnView enriches a return with its derived deadline flags.
type auditReturnView struct {
	dataprotection.AuditReturn
	DueDate time.Time `json:"due_date"`
	Overdue bool      `json:"overdue"`
	DueSoon bool      `json:"due_soon"`
}

func auditReturnViews(returns []dataprotection.AuditReturn, at time.Time) []auditReturnView {
	out := make([]auditReturnView, 0, len(returns))
	for _, a := range returns {
		overdue := a.Overdue(at)
		out = append(out, auditReturnView{
			AuditReturn: a, DueDate: a.DueDate(), Overdue: overdue,
			DueSoon: !overdue && a.DueWithin(at, 30*24*time.Hour),
		})
	}
	return out
}

func (d *deps) auditReturnOpen(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		Year int `json:"year"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	a, err := d.dpEngine().EnsureAuditReturn(httpsrv.TenantOf(r), actorOf(r), in.Year)
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, a)
}

func (d *deps) auditReturnList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	returns := auditReturnViews(d.dpEngine().AuditReturns(httpsrv.TenantOf(r)), time.Now().UTC())
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"returns": returns})
}

func (d *deps) auditReturnSubmit(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	year, err := strconv.Atoi(r.PathValue("year"))
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", fmt.Errorf("invalid year %q", r.PathValue("year")))
		return
	}
	var in struct {
		Ref string `json:"ref"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	a, err := d.dpEngine().SubmitAuditReturn(httpsrv.TenantOf(r), actorOf(r), year, in.Ref, time.Now().UTC())
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, a)
}

// ---- Personal-data breach workflow (NDPA 2023 s.40) ------------------------

func (d *deps) breachOpen(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		DetectedAt    string `json:"detected_at"`
		Description   string `json:"description"`
		AffectedCount int    `json:"affected_count"`
		Severity      string `json:"severity"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	detected, err := parseDateFlex(in.DetectedAt)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	b, err := d.dpEngine().OpenBreach(httpsrv.TenantOf(r), actorOf(r), dataprotection.BreachInput{
		DetectedAt: detected, Description: in.Description,
		AffectedCount: in.AffectedCount, Severity: dataprotection.BreachSeverity(strings.ToUpper(in.Severity)),
	})
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, b)
}

func (d *deps) breachList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	out := d.dpEngine().Breaches(httpsrv.TenantOf(r))
	if out == nil {
		out = []dataprotection.Breach{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"breaches": out})
}

func (d *deps) breachNotifyNDPC(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	b, err := d.dpEngine().NotifyNDPC(httpsrv.TenantOf(r), actorOf(r), r.PathValue("id"), time.Now().UTC())
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, b)
}

func (d *deps) breachNotifySubjects(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	b, err := d.dpEngine().NotifySubjects(httpsrv.TenantOf(r), actorOf(r), r.PathValue("id"), time.Now().UTC())
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, b)
}

func (d *deps) breachClose(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	b, err := d.dpEngine().CloseBreach(httpsrv.TenantOf(r), actorOf(r), r.PathValue("id"), time.Now().UTC())
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, b)
}

// ---- VAPT engagements (Revised ICT Guidelines + PPP Guidelines) ------------

func (d *deps) vaptRegister(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		Vendor           string `json:"vendor"`
		Scope            string `json:"scope"`
		StartedOn        string `json:"started_on"`
		CompletedOn      string `json:"completed_on"`
		FindingsCritical int    `json:"findings_critical"`
		FindingsHigh     int    `json:"findings_high"`
		FindingsMedium   int    `json:"findings_medium"`
		FindingsLow      int    `json:"findings_low"`
		ReportRef        string `json:"report_ref"`
		RetestDue        string `json:"retest_due"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	started, err := parseDateFlex(in.StartedOn)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	completed, err := parseDateFlex(in.CompletedOn)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	retest, err := parseDateFlex(in.RetestDue)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	vin := dataprotection.VAPTInput{
		Vendor: in.Vendor, Scope: in.Scope, StartedOn: started,
		FindingsCritical: in.FindingsCritical, FindingsHigh: in.FindingsHigh,
		FindingsMedium: in.FindingsMedium, FindingsLow: in.FindingsLow,
		ReportRef: in.ReportRef,
	}
	if !completed.IsZero() {
		vin.CompletedOn = &completed
	}
	if !retest.IsZero() {
		vin.RetestDue = &retest
	}
	v, err := d.dpEngine().RegisterVAPT(httpsrv.TenantOf(r), actorOf(r), vin)
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, v)
}

func (d *deps) vaptList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	out := d.dpEngine().VAPTs(httpsrv.TenantOf(r))
	if out == nil {
		out = []dataprotection.VAPTEngagement{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"engagements": out})
}

func (d *deps) vaptReportPencom(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	v, err := d.dpEngine().ReportPencom(httpsrv.TenantOf(r), actorOf(r), r.PathValue("id"), time.Now().UTC())
	if err != nil {
		dpError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, v)
}

// ---- Consolidated compliance pack (board / PenCom surface) -----------------

func (d *deps) compliancePack(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, d.dpEngine().Pack(httpsrv.TenantOf(r), time.Now().UTC()))
}
