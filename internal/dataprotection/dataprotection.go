// Package dataprotection implements the NDPA 2023 + GAID 2025 data-
// protection compliance register (Wave 13 Track C) and the PenCom Revised
// ICT Guidelines / PPP Guidelines VAPT evidence pack.
//
// PFAs are Data Controllers of Major Importance under the NDPA 2023, so
// the platform must evidence: a Data Protection Officer (DPO) appointment
// record, a DPIA register, the annual NDPC compliance audit return (due
// 31 March of the following year), a personal-data breach-notification
// workflow (NDPC + affected data subjects), and a processor-agreements
// register. The Revised ICT Guidelines (with the PPP Guidelines) add an
// ANNUAL independent external VAPT obligation with security-status
// reporting to PenCom: engagements, findings, retest log and the PenCom
// submission marker are tracked here.
//
// The engine keeps fast in-memory maps and writes through to a Repo
// (internal/store.DPRepo, backed by db/migrations/0028_dataprotection.sql)
// on every mutation — best-effort, persist.OnError style, never fatal to
// the hot path; Restore rehydrates a tenant with DB-wins-per-entity
// semantics. A nil repo is a safe no-op (in-memory mode). Every state
// change fires the audit hook (wired to the WORM audit chain in
// cmd/member-svc).
package dataprotection

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RiskRating is the DPIA residual-risk classification.
type RiskRating string

const (
	RiskLow    RiskRating = "LOW"
	RiskMedium RiskRating = "MEDIUM"
	RiskHigh   RiskRating = "HIGH"
)

// DPIAStatus is the DPIA lifecycle.
type DPIAStatus string

const (
	DPIADraft    DPIAStatus = "DRAFT"
	DPIAApproved DPIAStatus = "APPROVED"
)

// BreachSeverity classifies a personal-data breach. HIGH/CRITICAL breaches
// also require affected data subjects to be notified before closure
// (NDPA 2023 s.40 high-risk test).
type BreachSeverity string

const (
	SeverityLow      BreachSeverity = "LOW"
	SeverityMedium   BreachSeverity = "MEDIUM"
	SeverityHigh     BreachSeverity = "HIGH"
	SeverityCritical BreachSeverity = "CRITICAL"
)

// BreachStatus is the breach-workflow lifecycle.
type BreachStatus string

const (
	BreachOpen      BreachStatus = "OPEN"
	BreachContained BreachStatus = "CONTAINED"
	BreachClosed    BreachStatus = "CLOSED"
)

var (
	// ErrNotFound — no entity under the (tenant, id) pair.
	ErrNotFound = errors.New("dataprotection: not found")
	// ErrBadInput — a mandatory field failed validation.
	ErrBadInput = errors.New("dataprotection: invalid input")
	// ErrBadTransition — the requested state change is not legal from the
	// entity's current state.
	ErrBadTransition = errors.New("dataprotection: invalid state transition")
	// ErrActorRequired — every state change records the staff actor.
	ErrActorRequired = errors.New("dataprotection: actor is required")
)

// validRisk reports whether r is a recognised DPIA risk rating.
func validRisk(r RiskRating) bool {
	switch r {
	case RiskLow, RiskMedium, RiskHigh:
		return true
	}
	return false
}

// validSeverity reports whether s is a recognised breach severity.
func validSeverity(s BreachSeverity) bool {
	switch s {
	case SeverityLow, SeverityMedium, SeverityHigh, SeverityCritical:
		return true
	}
	return false
}

// dayOf truncates a time to its UTC calendar day (all register dates are
// date-only).
func dayOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// DPO is the Data Protection Officer appointment record (NDPA 2023 s.32 —
// a Data Controller of Major Importance must designate a DPO). At most one
// DPO is ACTIVE per tenant; appointing a new DPO retires the prior one
// (history retained).
type DPO struct {
	TenantID    string    `json:"tenant_id"`
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Email       string    `json:"email"`
	Phone       string    `json:"phone"`
	AppointedAt time.Time `json:"appointed_at"`
	Active      bool      `json:"active"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// DPIA is one Data Protection Impact Assessment register entry (NDPA 2023
// s.28 / GAID 2025). A HIGH-risk DPIA cannot be approved without recorded
// mitigations.
type DPIA struct {
	TenantID    string     `json:"tenant_id"`
	ID          string     `json:"id"`
	Title       string     `json:"title"`
	Purpose     string     `json:"purpose"` // processing purpose
	Risk        RiskRating `json:"risk"`
	Mitigations string     `json:"mitigations"`
	Status      DPIAStatus `json:"status"`
	ApprovedBy  string     `json:"approved_by,omitempty"`
	ApprovedAt  *time.Time `json:"approved_at,omitempty"`
	ReviewDue   time.Time  `json:"review_due"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// ReviewOverdue reports whether an APPROVED DPIA is past its review date.
func (d DPIA) ReviewOverdue(at time.Time) bool {
	return d.Status == DPIAApproved && dayOf(d.ReviewDue).Before(dayOf(at))
}

// ProcessorAgreement is one data-processor contract register entry
// (NDPA 2023 s.29 — controller must have a contract with each processor).
type ProcessorAgreement struct {
	TenantID  string    `json:"tenant_id"`
	ID        string    `json:"id"`
	Vendor    string    `json:"vendor"`
	Purpose   string    `json:"purpose"`
	SignedOn  time.Time `json:"signed_on"`
	ExpiresOn time.Time `json:"expires_on"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Expired reports whether the agreement is past its expiry date.
func (p ProcessorAgreement) Expired(at time.Time) bool {
	return dayOf(p.ExpiresOn).Before(dayOf(at))
}

// AuditReturn is the annual NDPC compliance audit return (GAID 2025: a
// Data Controller of Major Importance files an annual data-protection
// compliance audit return, due 31 March of the following year). One row
// per (tenant, year); unsubmitted past the due date is a breach of the
// filing obligation.
type AuditReturn struct {
	TenantID    string     `json:"tenant_id"`
	ID          string     `json:"id"` // ar-<year>
	Year        int        `json:"year"`
	Submitted   bool       `json:"submitted"`
	SubmittedAt *time.Time `json:"submitted_at,omitempty"`
	Ref         string     `json:"ref,omitempty"` // NDPC filing reference
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// AuditReturnDueDate is the statutory filing deadline for a return year:
// 31 March of the following year (end of that UTC day).
func AuditReturnDueDate(year int) time.Time {
	return time.Date(year+1, time.March, 31, 23, 59, 59, 0, time.UTC)
}

// DueDate returns this return's statutory filing deadline.
func (a AuditReturn) DueDate() time.Time { return AuditReturnDueDate(a.Year) }

// Overdue reports whether the return is unsubmitted past its due date.
func (a AuditReturn) Overdue(at time.Time) bool {
	return !a.Submitted && at.After(a.DueDate())
}

// DueWithin reports whether the return is unsubmitted and its due date is
// at or before at+horizon (the reminder window; also true when overdue).
// The comparison is by calendar day so a reminder at the start of day D
// covers a deadline at the END of day D+horizon.
func (a AuditReturn) DueWithin(at time.Time, horizon time.Duration) bool {
	return !a.Submitted && !dayOf(a.DueDate()).After(dayOf(at).Add(horizon))
}

// Breach is one personal-data breach workflow record (NDPA 2023 s.40:
// notify the NDPC within 72 hours of becoming aware; high-risk breaches
// also require notifying the affected data subjects). Notification
// timestamps are recorded by explicit staff actions; the record is
// CLOSED only once the NDPC has been notified and — for HIGH/CRITICAL
// severity — the affected subjects too.
type Breach struct {
	TenantID           string         `json:"tenant_id"`
	ID                 string         `json:"id"`
	DetectedAt         time.Time      `json:"detected_at"`
	Description        string         `json:"description"`
	AffectedCount      int            `json:"affected_count"`
	Severity           BreachSeverity `json:"severity"`
	Status             BreachStatus   `json:"status"`
	NDPCNotifiedAt     *time.Time     `json:"ndpc_notified_at,omitempty"`
	SubjectsNotifiedAt *time.Time     `json:"subjects_notified_at,omitempty"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
}

// NDPCNotifyDeadline is the NDPA s.40 72-hour regulator-notification
// deadline measured from detection.
func (b Breach) NDPCNotifyDeadline() time.Time { return b.DetectedAt.Add(72 * time.Hour) }

// NDPCNotifyLate reports whether the NDPC notification is outstanding past
// the 72-hour deadline (or was sent late).
func (b Breach) NDPCNotifyLate(at time.Time) bool {
	if b.NDPCNotifiedAt != nil {
		return b.NDPCNotifiedAt.After(b.NDPCNotifyDeadline())
	}
	return at.After(b.NDPCNotifyDeadline())
}

// VAPTEngagement is one independent external Vulnerability Assessment &
// Penetration Test evidence record (PenCom Revised ICT Guidelines +
// PPP Guidelines: annual independent external VAPT with security-status
// reporting to PenCom).
type VAPTEngagement struct {
	TenantID         string     `json:"tenant_id"`
	ID               string     `json:"id"`
	Vendor           string     `json:"vendor"` // independent external tester
	Scope            string     `json:"scope"`
	StartedOn        time.Time  `json:"started_on"`
	CompletedOn      *time.Time `json:"completed_on,omitempty"` // NULL while the engagement runs
	FindingsCritical int        `json:"findings_critical"`
	FindingsHigh     int        `json:"findings_high"`
	FindingsMedium   int        `json:"findings_medium"`
	FindingsLow      int        `json:"findings_low"`
	ReportRef        string     `json:"report_ref,omitempty"`
	RetestDue        *time.Time `json:"retest_due,omitempty"` // findings-retest log marker
	PencomReportedAt *time.Time `json:"pencom_reported_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// FindingsTotal is the engagement's total finding count.
func (v VAPTEngagement) FindingsTotal() int {
	return v.FindingsCritical + v.FindingsHigh + v.FindingsMedium + v.FindingsLow
}

// Completed reports whether the engagement has a completion date.
func (v VAPTEngagement) Completed() bool { return v.CompletedOn != nil }

// VAPTCadenceMonths is the annual VAPT cadence (Revised ICT Guidelines):
// a completed independent external VAPT must exist within the last 12
// months.
const VAPTCadenceMonths = 12

// AuditEvent is one engine state-change record for the WORM audit hook.
type AuditEvent struct {
	TenantID   string
	Actor      string
	Action     string // e.g. "dataprotection.dpo_appointed"
	EntityType string // e.g. "dp_dpo"
	EntityID   string
	After      any
}

// AuditHook receives one event per state change (wired to the WORM audit
// chain in cmd/member-svc). Nil disables the hook (events are dropped —
// the route layer never relies on the hook for correctness).
type AuditHook func(AuditEvent)

// Repo is the durable store contract (db/migrations/0028_dataprotection.sql;
// the Postgres implementation is internal/store.DPRepo). All methods are
// ctx-first; a nil concrete repo is a safe no-op (platform nil-safe repo
// convention).
type Repo interface {
	SaveDPO(ctx context.Context, d DPO) error
	SaveDPIA(ctx context.Context, d DPIA) error
	SaveProcessor(ctx context.Context, p ProcessorAgreement) error
	SaveAuditReturn(ctx context.Context, a AuditReturn) error
	SaveBreach(ctx context.Context, b Breach) error
	SaveVAPT(ctx context.Context, v VAPTEngagement) error
	// LoadAll loads every dataprotection entity for one tenant (boot
	// restore), in registration order per table.
	LoadAll(ctx context.Context, tenantID string) (LoadResult, error)
}

// LoadResult carries a tenant's durable register rows for Restore.
type LoadResult struct {
	DPOs         []DPO
	DPIAs        []DPIA
	Processors   []ProcessorAgreement
	AuditReturns []AuditReturn
	Breaches     []Breach
	VAPT         []VAPTEngagement
}

// Engine is the data-protection compliance register. Write-through to the
// attached Repo on every mutation (best-effort — a repo failure is
// reported via persist.OnError, never fatal); Restore rehydrates per
// tenant, DB-wins per entity.
type Engine struct {
	mu         sync.Mutex
	dpos       map[string]map[string]DPO
	dpias      map[string]map[string]DPIA
	processors map[string]map[string]ProcessorAgreement
	returns    map[string]map[int]AuditReturn
	breaches   map[string]map[string]Breach
	vapt       map[string]map[string]VAPTEngagement
	seq        map[string]map[string]int // tenant -> id-prefix -> counter
	restored   map[string]bool
	repo       Repo
	audit      AuditHook
}

// NewEngine returns an empty in-memory register (attach a Repo for
// durability).
func NewEngine() *Engine {
	return &Engine{
		dpos:       map[string]map[string]DPO{},
		dpias:      map[string]map[string]DPIA{},
		processors: map[string]map[string]ProcessorAgreement{},
		returns:    map[string]map[int]AuditReturn{},
		breaches:   map[string]map[string]Breach{},
		vapt:       map[string]map[string]VAPTEngagement{},
		seq:        map[string]map[string]int{},
		restored:   map[string]bool{},
	}
}

// AttachRepo wires the durable write-through repo. Nil-safe: a nil repo
// disables persistence (in-memory mode).
func (e *Engine) AttachRepo(r Repo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.repo = r
}

// SetRepo is an alias for AttachRepo, mirroring the platform wiring style.
func (e *Engine) SetRepo(r Repo) { e.AttachRepo(r) }

// SetAuditHook wires the WORM audit hook (one event per state change).
func (e *Engine) SetAuditHook(h AuditHook) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.audit = h
}

// repoSnapshot returns the attached repo (nil when in-memory only).
func (e *Engine) repoSnapshot() Repo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.repo
}

// auditSnapshot returns the attached audit hook.
func (e *Engine) auditSnapshot() AuditHook {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.audit
}

// emit fires the audit hook outside the engine lock.
func (e *Engine) emit(ev AuditEvent) {
	if h := e.auditSnapshot(); h != nil {
		h(ev)
	}
}

// nextID allocates the next id for a (tenant, prefix) pair — caller holds
// the lock.
func (e *Engine) nextID(tenant, prefix string) string {
	s := e.seq[tenant]
	if s == nil {
		s = map[string]int{}
		e.seq[tenant] = s
	}
	s[prefix]++
	return fmt.Sprintf("%s-%06d", prefix, s[prefix])
}

// bumpSeq advances the (tenant, prefix) counter past the numeric suffix of
// id so restored rows never collide with freshly minted ids.
func (e *Engine) bumpSeq(tenant, prefix, id string) {
	i := len(id)
	for i > 0 && id[i-1] >= '0' && id[i-1] <= '9' {
		i--
	}
	if i == len(id) {
		return
	}
	n, err := strconv.Atoi(id[i:])
	if err != nil {
		return
	}
	s := e.seq[tenant]
	if s == nil {
		s = map[string]int{}
		e.seq[tenant] = s
	}
	if n > s[prefix] {
		s[prefix] = n
	}
}

func validActor(actor string) error {
	if strings.TrimSpace(actor) == "" {
		return ErrActorRequired
	}
	return nil
}

// ---------------------------------------------------------------------------
// DPO appointment record
// ---------------------------------------------------------------------------

// DPOInput carries the operator-supplied DPO fields.
type DPOInput struct {
	Name        string
	Email       string
	Phone       string
	AppointedAt time.Time // zero defaults to now
}

// AppointDPO records the tenant's Data Protection Officer (NDPA 2023
// s.32). Exactly one DPO is ACTIVE per tenant: any prior ACTIVE record is
// retired atomically (history retained — one ACTIVE per tenant is an
// engine invariant backed by the dp_dpo unique partial index).
func (e *Engine) AppointDPO(tenant, actor string, in DPOInput) (DPO, error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return DPO{}, fmt.Errorf("%w: tenant is required", ErrBadInput)
	}
	if err := validActor(actor); err != nil {
		return DPO{}, err
	}
	if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.Email) == "" {
		return DPO{}, fmt.Errorf("%w: DPO name and email are required", ErrBadInput)
	}
	now := time.Now().UTC()
	appointed := in.AppointedAt
	if appointed.IsZero() {
		appointed = now
	}

	e.mu.Lock()
	dpos := e.dpos[tenant]
	if dpos == nil {
		dpos = map[string]DPO{}
		e.dpos[tenant] = dpos
	}
	d := DPO{
		TenantID: tenant, ID: e.nextID(tenant, "dpo"),
		Name: strings.TrimSpace(in.Name), Email: strings.TrimSpace(in.Email),
		Phone: strings.TrimSpace(in.Phone), AppointedAt: appointed.UTC(),
		Active: true, CreatedAt: now, UpdatedAt: now,
	}
	var retired *DPO
	for id, old := range dpos {
		if old.Active {
			old.Active = false
			old.UpdatedAt = now
			dpos[id] = old
			cp := old
			retired = &cp
		}
	}
	dpos[d.ID] = d
	e.mu.Unlock()

	if retired != nil {
		e.writeThrough(func(r Repo) error { return r.SaveDPO(context.Background(), *retired) })
		e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.dpo_retired",
			EntityType: "dp_dpo", EntityID: retired.ID, After: *retired})
	}
	e.writeThrough(func(r Repo) error { return r.SaveDPO(context.Background(), d) })
	e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.dpo_appointed",
		EntityType: "dp_dpo", EntityID: d.ID, After: d})
	return d, nil
}

// ActiveDPO returns the tenant's ACTIVE DPO (found=false when none).
func (e *Engine) ActiveDPO(tenant string) (DPO, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, d := range e.dpos[tenant] {
		if d.Active {
			return d, true
		}
	}
	return DPO{}, false
}

// DPOs lists the tenant's DPO appointment history (active first, then
// newest-first).
func (e *Engine) DPOs(tenant string) []DPO {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []DPO
	for _, d := range e.dpos[tenant] {
		out = append(out, d)
	}
	sortNewest(out, func(d DPO) time.Time { return d.CreatedAt }, func(d DPO) string { return d.ID })
	return out
}

// ---------------------------------------------------------------------------
// DPIA register
// ---------------------------------------------------------------------------

// DPIAInput carries the operator-supplied DPIA fields.
type DPIAInput struct {
	Title       string
	Purpose     string
	Risk        RiskRating
	Mitigations string
	ReviewDue   time.Time // date-only
}

// RegisterDPIA adds a DRAFT DPIA register entry.
func (e *Engine) RegisterDPIA(tenant, actor string, in DPIAInput) (DPIA, error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return DPIA{}, fmt.Errorf("%w: tenant is required", ErrBadInput)
	}
	if err := validActor(actor); err != nil {
		return DPIA{}, err
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Purpose) == "" {
		return DPIA{}, fmt.Errorf("%w: DPIA title and processing purpose are required", ErrBadInput)
	}
	if !validRisk(in.Risk) {
		return DPIA{}, fmt.Errorf("%w: risk must be LOW, MEDIUM or HIGH", ErrBadInput)
	}
	if in.ReviewDue.IsZero() {
		return DPIA{}, fmt.Errorf("%w: review_due is required", ErrBadInput)
	}
	now := time.Now().UTC()
	d := DPIA{
		TenantID: tenant, Title: strings.TrimSpace(in.Title),
		Purpose: strings.TrimSpace(in.Purpose), Risk: in.Risk,
		Mitigations: strings.TrimSpace(in.Mitigations), Status: DPIADraft,
		ReviewDue: dayOf(in.ReviewDue), CreatedAt: now, UpdatedAt: now,
	}
	e.mu.Lock()
	d.ID = e.nextID(tenant, "dpia")
	m := e.dpias[tenant]
	if m == nil {
		m = map[string]DPIA{}
		e.dpias[tenant] = m
	}
	m[d.ID] = d
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveDPIA(context.Background(), d) })
	e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.dpia_registered",
		EntityType: "dp_dpia", EntityID: d.ID, After: d})
	return d, nil
}

// ApproveDPIA marks a DRAFT DPIA approved by the staff actor. A HIGH-risk
// DPIA cannot be approved without recorded mitigations (NDPA s.28 requires
// mitigation of identified high risks).
func (e *Engine) ApproveDPIA(tenant, actor, id string, at time.Time) (DPIA, error) {
	if err := validActor(actor); err != nil {
		return DPIA{}, err
	}
	var out DPIA
	err := e.mutateDPIA(tenant, id, func(d DPIA) (DPIA, error) {
		if d.Status == DPIAApproved {
			return d, fmt.Errorf("%w: DPIA already approved", ErrBadTransition)
		}
		if d.Risk == RiskHigh && strings.TrimSpace(d.Mitigations) == "" {
			return d, fmt.Errorf("%w: HIGH-risk DPIA requires recorded mitigations before approval", ErrBadTransition)
		}
		t := at.UTC()
		d.Status = DPIAApproved
		d.ApprovedBy = strings.TrimSpace(actor)
		d.ApprovedAt = &t
		return d, nil
	})
	if err != nil {
		return DPIA{}, err
	}
	out = e.mustDPIA(tenant, id)
	e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.dpia_approved",
		EntityType: "dp_dpia", EntityID: id, After: out})
	return out, nil
}

func (e *Engine) mutateDPIA(tenant, id string, fn func(DPIA) (DPIA, error)) error {
	e.mu.Lock()
	m := e.dpias[tenant]
	d, ok := m[id]
	if !ok {
		e.mu.Unlock()
		return ErrNotFound
	}
	upd, err := fn(d)
	if err != nil {
		e.mu.Unlock()
		return err
	}
	upd.UpdatedAt = time.Now().UTC()
	m[id] = upd
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveDPIA(context.Background(), upd) })
	return nil
}

func (e *Engine) mustDPIA(tenant, id string) DPIA {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dpias[tenant][id]
}

// DPIAs lists the tenant's DPIA register, newest-first.
func (e *Engine) DPIAs(tenant string) []DPIA {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []DPIA
	for _, d := range e.dpias[tenant] {
		out = append(out, d)
	}
	sortNewest(out, func(d DPIA) time.Time { return d.CreatedAt }, func(d DPIA) string { return d.ID })
	return out
}

// ---------------------------------------------------------------------------
// Processor agreements register
// ---------------------------------------------------------------------------

// ProcessorInput carries the operator-supplied processor-agreement fields.
type ProcessorInput struct {
	Vendor    string
	Purpose   string
	SignedOn  time.Time // date-only
	ExpiresOn time.Time // date-only
}

// RegisterProcessor adds a data-processor agreement to the register
// (NDPA 2023 s.29).
func (e *Engine) RegisterProcessor(tenant, actor string, in ProcessorInput) (ProcessorAgreement, error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return ProcessorAgreement{}, fmt.Errorf("%w: tenant is required", ErrBadInput)
	}
	if err := validActor(actor); err != nil {
		return ProcessorAgreement{}, err
	}
	if strings.TrimSpace(in.Vendor) == "" || strings.TrimSpace(in.Purpose) == "" {
		return ProcessorAgreement{}, fmt.Errorf("%w: vendor and purpose are required", ErrBadInput)
	}
	signed, expires := dayOf(in.SignedOn), dayOf(in.ExpiresOn)
	if in.SignedOn.IsZero() || in.ExpiresOn.IsZero() || !expires.After(signed) {
		return ProcessorAgreement{}, fmt.Errorf("%w: expires_on must be after signed_on", ErrBadInput)
	}
	now := time.Now().UTC()
	p := ProcessorAgreement{
		TenantID: tenant, Vendor: strings.TrimSpace(in.Vendor),
		Purpose: strings.TrimSpace(in.Purpose), SignedOn: signed, ExpiresOn: expires,
		CreatedAt: now, UpdatedAt: now,
	}
	e.mu.Lock()
	p.ID = e.nextID(tenant, "proc")
	m := e.processors[tenant]
	if m == nil {
		m = map[string]ProcessorAgreement{}
		e.processors[tenant] = m
	}
	m[p.ID] = p
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveProcessor(context.Background(), p) })
	e.emit(AuditEvent{TenantID: tenant, Actor: actor, Action: "dataprotection.processor_registered",
		EntityType: "dp_processor", EntityID: p.ID, After: p})
	return p, nil
}

// Processors lists the tenant's processor agreements, newest-first.
func (e *Engine) Processors(tenant string) []ProcessorAgreement {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []ProcessorAgreement
	for _, p := range e.processors[tenant] {
		out = append(out, p)
	}
	sortNewest(out, func(p ProcessorAgreement) time.Time { return p.CreatedAt }, func(p ProcessorAgreement) string { return p.ID })
	return out
}
