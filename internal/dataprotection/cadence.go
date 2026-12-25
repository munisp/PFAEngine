package dataprotection

// cadence.go — audit-return filing, breach workflow, VAPT evidence pack,
// the annual-cadence flags and the consolidated compliance pack.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Annual NDPC compliance audit returns (due 31 March of the following year)
// ---------------------------------------------------------------------------

// EnsureAuditReturn returns the tenant's audit return for the year,
// creating the (unsubmitted) row when missing — idempotent. The audit
// hook fires only on first creation.
func (e *Engine) EnsureAuditReturn(tenant, actor string, year int) (AuditReturn, error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return AuditReturn{}, fmt.Errorf("%w: tenant is required", ErrBadInput)
	}
	if year < 2023 || year > 2200 {
		return AuditReturn{}, fmt.Errorf("%w: year %d out of range", ErrBadInput, year)
	}
	e.mu.Lock()
	m := e.returns[tenant]
	if m == nil {
		m = map[int]AuditReturn{}
		e.returns[tenant] = m
	}
	if a, ok := m[year]; ok {
		e.mu.Unlock()
		return a, nil
	}
	now := time.Now().UTC()
	a := AuditReturn{
		TenantID: tenant, ID: fmt.Sprintf("ar-%04d", year), Year: year,
		CreatedAt: now, UpdatedAt: now,
	}
	m[year] = a
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveAuditReturn(context.Background(), a) })
	e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.audit_return_opened",
		EntityType: "dp_audit_return", EntityID: a.ID, After: a})
	return a, nil
}

// SubmitAuditReturn records the NDPC filing of the year's return: the
// filing reference (NDPC receipt/acknowledgement) is mandatory —
// fail-closed, never a mock success. Idempotent: re-submitting the same
// reference is a no-op returning the current row.
func (e *Engine) SubmitAuditReturn(tenant, actor string, year int, ref string, at time.Time) (AuditReturn, error) {
	if err := validActor(actor); err != nil {
		return AuditReturn{}, err
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return AuditReturn{}, fmt.Errorf("%w: NDPC filing reference is required", ErrBadInput)
	}
	if _, err := e.EnsureAuditReturn(tenant, actor, year); err != nil {
		return AuditReturn{}, err
	}
	var out AuditReturn
	noop := false
	err := e.mutateReturn(tenant, year, func(a AuditReturn) (AuditReturn, error) {
		if a.Submitted {
			if a.Ref == ref {
				noop = true
				return a, nil
			}
			return a, fmt.Errorf("%w: return for %d already submitted (ref %s)", ErrBadTransition, year, a.Ref)
		}
		t := at.UTC()
		a.Submitted = true
		a.SubmittedAt = &t
		a.Ref = ref
		return a, nil
	})
	if err != nil {
		return AuditReturn{}, err
	}
	out = e.mustReturn(tenant, year)
	if !noop {
		e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.audit_return_submitted",
			EntityType: "dp_audit_return", EntityID: out.ID, After: out})
	}
	return out, nil
}

func (e *Engine) mutateReturn(tenant string, year int, fn func(AuditReturn) (AuditReturn, error)) error {
	e.mu.Lock()
	m := e.returns[tenant]
	a, ok := m[year]
	if !ok {
		e.mu.Unlock()
		return ErrNotFound
	}
	upd, err := fn(a)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	upd.UpdatedAt = time.Now().UTC()
	m[year] = upd
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveAuditReturn(context.Background(), upd) })
	return nil
}

func (e *Engine) mustReturn(tenant string, year int) AuditReturn {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.returns[tenant][year]
}

// AuditReturns lists the tenant's audit returns, year ascending.
func (e *Engine) AuditReturns(tenant string) []AuditReturn {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []AuditReturn
	for _, a := range e.returns[tenant] {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Year < out[j].Year })
	return out
}

// AuditReturnsDue lists unsubmitted returns whose filing deadline falls
// within horizon of at, or is already past (the annual-reminder sweep).
func (e *Engine) AuditReturnsDue(tenant string, at time.Time, horizon time.Duration) []AuditReturn {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []AuditReturn
	for _, a := range e.returns[tenant] {
		if a.DueWithin(at, horizon) {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Year < out[j].Year })
	return out
}

// ---------------------------------------------------------------------------
// Personal-data breach workflow (NDPA 2023 s.40)
// ---------------------------------------------------------------------------

// BreachInput carries the operator-supplied breach fields.
type BreachInput struct {
	DetectedAt    time.Time
	Description   string
	AffectedCount int
	Severity      BreachSeverity
}

// OpenBreach records a newly detected personal-data breach (status OPEN).
// The 72-hour NDPC-notification deadline runs from DetectedAt
// (Breach.NDPCNotifyDeadline).
func (e *Engine) OpenBreach(tenant, actor string, in BreachInput) (Breach, error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return Breach{}, fmt.Errorf("%w: tenant is required", ErrBadInput)
	}
	if err := validActor(actor); err != nil {
		return Breach{}, err
	}
	if strings.TrimSpace(in.Description) == "" {
		return Breach{}, fmt.Errorf("%w: breach description is required", ErrBadInput)
	}
	if !validSeverity(in.Severity) {
		return Breach{}, fmt.Errorf("%w: severity must be LOW, MEDIUM, HIGH or CRITICAL", ErrBadInput)
	}
	if in.AffectedCount < 0 {
		return Breach{}, fmt.Errorf("%w: affected_count must be >= 0", ErrBadInput)
	}
	detected := in.DetectedAt
	if detected.IsZero() {
		detected = time.Now().UTC()
	}
	now := time.Now().UTC()
	b := Breach{
		TenantID: tenant, DetectedAt: detected.UTC(),
		Description: strings.TrimSpace(in.Description), AffectedCount: in.AffectedCount,
		Severity: in.Severity, Status: BreachOpen, CreatedAt: now, UpdatedAt: now,
	}
	e.mu.Lock()
	b.ID = e.nextID(tenant, "br")
	m := e.breaches[tenant]
	if m == nil {
		m = map[string]Breach{}
		e.breaches[tenant] = m
	}
	m[b.ID] = b
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveBreach(context.Background(), b) })
	e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.breach_opened",
		EntityType: "dp_breach", EntityID: b.ID, After: b})
	return b, nil
}

func (e *Engine) mutateBreach(tenant, id string, fn func(Breach) (Breach, error)) error {
	e.mu.Lock()
	m := e.breaches[tenant]
	b, ok := m[id]
	if !ok {
		e.mu.Unlock()
		return ErrNotFound
	}
	upd, err := fn(b)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	upd.UpdatedAt = time.Now().UTC()
	m[id] = upd
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveBreach(context.Background(), upd) })
	return nil
}

// NotifyNDPC records that the NDPC was notified of the breach at `at`
// (NDPA 2023 s.40 — within 72 hours of the controller becoming aware).
// The breach moves OPEN→CONTAINED: the regulator notification evidences
// the breach is under formal containment management. Idempotent when
// already notified.
func (e *Engine) NotifyNDPC(tenant, actor, id string, at time.Time) (Breach, error) {
	if err := validActor(actor); err != nil {
		return Breach{}, err
	}
	noop := false
	err := e.mutateBreach(tenant, id, func(b Breach) (Breach, error) {
		if b.Status == BreachClosed {
			return b, fmt.Errorf("%w: breach is CLOSED", ErrBadTransition)
		}
		if b.NDPCNotifiedAt != nil {
			noop = true
			return b, nil
		}
		t := at.UTC()
		b.NDPCNotifiedAt = &t
		b.Status = BreachContained
		return b, nil
	})
	if err != nil {
		return Breach{}, err
	}
	out := e.mustBreach(tenant, id)
	if !noop {
		e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.breach_ndpc_notified",
			EntityType: "dp_breach", EntityID: id, After: out})
	}
	return out, nil
}

// NotifySubjects records that the affected data subjects were notified at
// `at` (NDPA 2023 s.40 high-risk test). Idempotent when already notified.
func (e *Engine) NotifySubjects(tenant, actor, id string, at time.Time) (Breach, error) {
	if err := validActor(actor); err != nil {
		return Breach{}, err
	}
	noop := false
	err := e.mutateBreach(tenant, id, func(b Breach) (Breach, error) {
		if b.Status == BreachClosed {
			return b, fmt.Errorf("%w: breach is CLOSED", ErrBadTransition)
		}
		if b.SubjectsNotifiedAt != nil {
			noop = true
			return b, nil
		}
		t := at.UTC()
		b.SubjectsNotifiedAt = &t
		return b, nil
	})
	if err != nil {
		return Breach{}, err
	}
	out := e.mustBreach(tenant, id)
	if !noop {
		e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.breach_subjects_notified",
			EntityType: "dp_breach", EntityID: id, After: out})
	}
	return out, nil
}

// CloseBreach closes the breach workflow. Fail-closed: the NDPC must have
// been notified, and — for HIGH/CRITICAL severity — the affected data
// subjects too (NDPA 2023 s.40). Idempotent on an already-CLOSED breach.
func (e *Engine) CloseBreach(tenant, actor, id string, at time.Time) (Breach, error) {
	if err := validActor(actor); err != nil {
		return Breach{}, err
	}
	_ = at
	noop := false
	err := e.mutateBreach(tenant, id, func(b Breach) (Breach, error) {
		if b.Status == BreachClosed {
			noop = true
			return b, nil
		}
		if b.NDPCNotifiedAt == nil {
			return b, fmt.Errorf("%w: NDPC must be notified before closure (NDPA s.40)", ErrBadTransition)
		}
		if (b.Severity == SeverityHigh || b.Severity == SeverityCritical) && b.SubjectsNotifiedAt == nil {
			return b, fmt.Errorf("%w: HIGH/CRITICAL breach requires affected-subject notification before closure", ErrBadTransition)
		}
		b.Status = BreachClosed
		return b, nil
	})
	if err != nil {
		return Breach{}, err
	}
	out := e.mustBreach(tenant, id)
	if !noop {
		e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.breach_closed",
			EntityType: "dp_breach", EntityID: id, After: out})
	}
	return out, nil
}

func (e *Engine) mustBreach(tenant, id string) Breach {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.breaches[tenant][id]
}

// Breaches lists the tenant's breach register, newest-first.
func (e *Engine) Breaches(tenant string) []Breach {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Breach
	for _, b := range e.breaches[tenant] {
		out = append(out, b)
	}
	sortNewest(out, func(b Breach) time.Time { return b.CreatedAt }, func(b Breach) string { return b.ID })
	return out
}

// ---------------------------------------------------------------------------
// VAPT engagements (PenCom Revised ICT Guidelines + PPP Guidelines)
// ---------------------------------------------------------------------------

// VAPTInput carries the operator-supplied VAPT engagement fields.
type VAPTInput struct {
	Vendor           string
	Scope            string
	StartedOn        time.Time  // date-only
	CompletedOn      *time.Time // nil while the engagement runs
	FindingsCritical int
	FindingsHigh     int
	FindingsMedium   int
	FindingsLow      int
	ReportRef        string
	RetestDue        *time.Time // findings-retest log marker
}

// RegisterVAPT records one independent external VAPT engagement (the
// Revised ICT Guidelines require an ANNUAL independent external test).
func (e *Engine) RegisterVAPT(tenant, actor string, in VAPTInput) (VAPTEngagement, error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return VAPTEngagement{}, fmt.Errorf("%w: tenant is required", ErrBadInput)
	}
	if err := validActor(actor); err != nil {
		return VAPTEngagement{}, err
	}
	if strings.TrimSpace(in.Vendor) == "" || strings.TrimSpace(in.Scope) == "" {
		return VAPTEngagement{}, fmt.Errorf("%w: VAPT vendor and scope are required", ErrBadInput)
	}
	if in.StartedOn.IsZero() {
		return VAPTEngagement{}, fmt.Errorf("%w: started_on is required", ErrBadInput)
	}
	if in.CompletedOn != nil && dayOf(*in.CompletedOn).Before(dayOf(in.StartedOn)) {
		return VAPTEngagement{}, fmt.Errorf("%w: completed_on must not precede started_on", ErrBadInput)
	}
	if in.FindingsCritical < 0 || in.FindingsHigh < 0 || in.FindingsMedium < 0 || in.FindingsLow < 0 {
		return VAPTEngagement{}, fmt.Errorf("%w: findings counts must be >= 0", ErrBadInput)
	}
	now := time.Now().UTC()
	v := VAPTEngagement{
		TenantID: tenant, Vendor: strings.TrimSpace(in.Vendor),
		Scope: strings.TrimSpace(in.Scope), StartedOn: dayOf(in.StartedOn),
		CompletedOn: in.CompletedOn, FindingsCritical: in.FindingsCritical,
		FindingsHigh: in.FindingsHigh, FindingsMedium: in.FindingsMedium,
		FindingsLow: in.FindingsLow, ReportRef: strings.TrimSpace(in.ReportRef),
		RetestDue: in.RetestDue, CreatedAt: now, UpdatedAt: now,
	}
	if v.CompletedOn != nil {
		d := dayOf(*v.CompletedOn)
		v.CompletedOn = &d
	}
	e.mu.Lock()
	v.ID = e.nextID(tenant, "vapt")
	m := e.vapt[tenant]
	if m == nil {
		m = map[string]VAPTEngagement{}
		e.vapt[tenant] = m
	}
	m[v.ID] = v
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveVAPT(context.Background(), v) })
	e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.vapt_registered",
		EntityType: "dp_vapt", EntityID: v.ID, After: v})
	return v, nil
}

// ReportPencom records that the engagement's security-status report was
// submitted to PenCom at `at` (the Revised ICT Guidelines submission
// tracking). Fail-closed: only a COMPLETED engagement can be reported.
// Idempotent when already reported.
func (e *Engine) ReportPencom(tenant, actor, id string, at time.Time) (VAPTEngagement, error) {
	if err := validActor(actor); err != nil {
		return VAPTEngagement{}, err
	}
	noop := false
	err := e.mutateVAPT(tenant, id, func(v VAPTEngagement) (VAPTEngagement, error) {
		if !v.Completed() {
			return v, fmt.Errorf("%w: engagement not completed — no report to submit", ErrBadTransition)
		}
		if v.PencomReportedAt != nil {
			noop = true
			return v, nil
		}
		t := at.UTC()
		v.PencomReportedAt = &t
		return v, nil
	})
	if err != nil {
		return VAPTEngagement{}, err
	}
	out := e.mustVAPT(tenant, id)
	if !noop {
		e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.vapt_pencom_reported",
			EntityType: "dp_vapt", EntityID: id, After: out})
	}
	return out, nil
}

func (e *Engine) mutateVAPT(tenant, id string, fn func(VAPTEngagement) (VAPTEngagement, error)) error {
	e.mu.Lock()
	m := e.vapt[tenant]
	v, ok := m[id]
	if !ok {
		e.mu.Unlock()
		return ErrNotFound
	}
	upd, err := fn(v)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	upd.UpdatedAt = time.Now().UTC()
	m[id] = upd
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveVAPT(context.Background(), upd) })
	return nil
}

func (e *Engine) mustVAPT(tenant, id string) VAPTEngagement {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.vapt[tenant][id]
}

// VAPTs lists the tenant's VAPT engagements, newest-first.
func (e *Engine) VAPTs(tenant string) []VAPTEngagement {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []VAPTEngagement
	for _, v := range e.vapt[tenant] {
		out = append(out, v)
	}
	sortNewest(out, func(v VAPTEngagement) time.Time { return v.CreatedAt }, func(v VAPTEngagement) string { return v.ID })
	return out
}

// LastCompletedVAPT returns the tenant's most recently COMPLETED VAPT
// engagement (found=false when none has completed yet).
func (e *Engine) LastCompletedVAPT(tenant string) (VAPTEngagement, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var best *VAPTEngagement
	for _, v := range e.vapt[tenant] {
		if !v.Completed() {
			continue
		}
		if best == nil || v.CompletedOn.After(*best.CompletedOn) ||
			(v.CompletedOn.Equal(*best.CompletedOn) && v.ID > best.ID) {
			cp := v
			best = &cp
		}
	}
	if best == nil {
		return VAPTEngagement{}, false
	}
	return *best, true
}

// VAPTOverdue reports whether the annual VAPT cadence is breached at `at`:
// more than VAPTCadenceMonths (12) since the last completed engagement —
// or no completed engagement at all (never=true). The returned engagement
// is the last completed one (zero value when never=true).
func (e *Engine) VAPTOverdue(tenant string, at time.Time) (last VAPTEngagement, overdue, never bool) {
	last, ok := e.LastCompletedVAPT(tenant)
	if !ok {
		return VAPTEngagement{}, true, true
	}
	return last, last.CompletedOn.AddDate(0, VAPTCadenceMonths, 0).Before(dayOf(at)), false
}

// ---------------------------------------------------------------------------
// Compliance pack (board / PenCom evidence surface)
// ---------------------------------------------------------------------------

// AuditReturnStatus is the pack's view of the current filing year's
// annual NDPC audit return.
type AuditReturnStatus struct {
	Year      int       `json:"year"`
	ReturnID  string    `json:"return_id"`
	Submitted bool      `json:"submitted"`
	Ref       string    `json:"ref,omitempty"`
	DueDate   time.Time `json:"due_date"`
	DueSoon   bool      `json:"due_soon"` // unsubmitted, due within 30 days
	Overdue   bool      `json:"overdue"`  // unsubmitted past 31 March
	Opened    bool      `json:"opened"`   // false when no row exists for the year yet
}

// VAPTStatus is the pack's annual-cadence view of the VAPT obligation.
type VAPTStatus struct {
	EngagementID     string     `json:"engagement_id,omitempty"`
	Vendor           string     `json:"vendor,omitempty"`
	LastCompleted    *time.Time `json:"last_completed,omitempty"`
	CadenceDueBy     *time.Time `json:"cadence_due_by,omitempty"` // last_completed + 12 months
	AnnualOverdue    bool       `json:"annual_overdue"`           // >12 months since last completed (or never)
	NeverCompleted   bool       `json:"never_completed"`
	PencomReported   bool       `json:"pencom_reported"`
	OpenEngagements  int        `json:"open_engagements"` // started but not completed
	FindingsCritical int        `json:"findings_critical"`
	FindingsHigh     int        `json:"findings_high"`
}

// Pack is the consolidated NDPA + VAPT compliance evidence pack — the
// board / PenCom surface (GET /api/v1/compliance/pack).
type Pack struct {
	TenantID    string    `json:"tenant_id"`
	GeneratedAt time.Time `json:"generated_at"`
	// DPO is the ACTIVE appointment record (nil when none appointed).
	DPO               *DPO `json:"dpo,omitempty"`
	DPIACount         int  `json:"dpia_count"`
	DPIAApproved      int  `json:"dpia_approved"`
	DPIAReviewOverdue int  `json:"dpia_review_overdue"`
	// OpenBreaches counts OPEN + CONTAINED; the open records ride along.
	OpenBreaches      int               `json:"open_breaches"`
	Breaches          []Breach          `json:"breaches,omitempty"`
	NDPCNoticesLate   int               `json:"ndpc_notices_late"` // open breaches past the 72h NDPA deadline
	ProcessorsTotal   int               `json:"processors_total"`
	ProcessorsExpired int               `json:"processors_expired"`
	AuditReturn       AuditReturnStatus `json:"audit_return"`
	VAPT              VAPTStatus        `json:"vapt"`
}

// Pack assembles the tenant's consolidated compliance evidence pack at
// `at`. The audit-return window is the return for year at.Year()-1 (due
// 31 March of at.Year()).
func (e *Engine) Pack(tenant string, at time.Time) Pack {
	at = at.UTC()
	p := Pack{TenantID: tenant, GeneratedAt: at}
	if d, ok := e.ActiveDPO(tenant); ok {
		p.DPO = &d
	}
	for _, d := range e.DPIAs(tenant) {
		p.DPIACount++
		if d.Status == DPIAApproved {
			p.DPIAApproved++
		}
		if d.ReviewOverdue(at) {
			p.DPIAReviewOverdue++
		}
	}
	for _, b := range e.Breaches(tenant) {
		if b.Status == BreachClosed {
			continue
		}
		p.OpenBreaches++
		if b.NDPCNotifyLate(at) {
			p.NDPCNoticesLate++
		}
		p.Breaches = append(p.Breaches, b)
	}
	for _, pa := range e.Processors(tenant) {
		p.ProcessorsTotal++
		if pa.Expired(at) {
			p.ProcessorsExpired++
		}
	}
	year := at.Year() - 1
	st := AuditReturnStatus{Year: year, DueDate: AuditReturnDueDate(year)}
	if a, ok := e.returnFor(tenant, year); ok {
		st.Opened = true
		st.ReturnID = a.ID
		st.Submitted = a.Submitted
		st.Ref = a.Ref
		st.Overdue = a.Overdue(at)
		st.DueSoon = !st.Overdue && a.DueWithin(at, 30*24*time.Hour)
	} else {
		// No row yet: the obligation still exists — derive the flags.
		st.Overdue = at.After(st.DueDate)
		st.DueSoon = !st.Overdue && !dayOf(st.DueDate).After(dayOf(at).Add(30*24*time.Hour))
	}
	p.AuditReturn = st
	last, overdue, never := e.VAPTOverdue(tenant, at)
	vs := VAPTStatus{AnnualOverdue: overdue, NeverCompleted: never}
	if !never {
		vs.EngagementID = last.ID
		vs.Vendor = last.Vendor
		lc := *last.CompletedOn
		vs.LastCompleted = &lc
		due := lc.AddDate(0, VAPTCadenceMonths, 0)
		vs.CadenceDueBy = &due
		vs.PencomReported = last.PencomReportedAt != nil
		vs.FindingsCritical = last.FindingsCritical
		vs.FindingsHigh = last.FindingsHigh
	}
	for _, v := range e.VAPTs(tenant) {
		if !v.Completed() {
			vs.OpenEngagements++
		}
	}
	p.VAPT = vs
	return p
}

func (e *Engine) returnFor(tenant string, year int) (AuditReturn, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, ok := e.returns[tenant][year]
	return a, ok
}

// ---------------------------------------------------------------------------
// sorting helpers
// ---------------------------------------------------------------------------

// sortNewest orders newest-first by (created_at, id) — the register view
// and deterministic tests.
func sortNewest[T any](xs []T, created func(T) time.Time, id func(T) string) {
	sort.Slice(xs, func(i, j int) bool {
		ci, cj := created(xs[i]), created(xs[j])
		if ci.Equal(cj) {
			return id(xs[i]) > id(xs[j])
		}
		return ci.After(cj)
	})
}
