// Package pcc implements the PenCom Pension Clearance Certificate (PCC)
// evidence-pack + lifecycle engine (Wave 12 Track A).
//
// A PCC attests that an employer has remitted ALL pension contributions
// due and — per PRA 2014 s.4(5) — maintains group life insurance for its
// employees. PenCom requires a PCC issued within the last ONE YEAR for an
// employer to bid on federal government contracts; the certificate is
// valid one year from issue (expires_at = issued_at + 1 year). The PFA
// produces the certificate evidence pack from its own records: this
// engine generates that pack from the platform's remittance/penalty data
// (via the ArrearsSource seam) and a group-life verification (via the
// GroupLifeChecker seam), then drives the staff review lifecycle under
// dual control (reviewer != submitter, mirroring the onboarding
// maker-checker pattern):
//
//	DRAFT --RefreshEvidence--> EVIDENCE_READY --Submit--> SUBMITTED
//	SUBMITTED --Review(APPROVE)--> ISSUED --Expire(past expires_at)--> EXPIRED
//	SUBMITTED --Review(REJECT)--> REJECTED
//
// Immutability: an ISSUED application is the certificate of record — the
// engine exposes no update path that mutates an ISSUED row (only the
// Expire transition touches it, flipping status to EXPIRED); the Postgres
// repo mirrors that guard in its upsert. The evidence pack is frozen at
// Submit (a SUBMITTED application can no longer be refreshed).
//
// Fail-closed verification: with no ArrearsSource or GroupLifeChecker
// wired, RefreshEvidence reports contributions_clear=false /
// group_life_valid=false and records an explicit "unverified (...)"
// finding in the pack — an unwired seam can never silently produce a
// clean bill.
//
// Durability (NFR-10): the engine keeps its fast in-memory maps and
// writes through to a Repo on every mutation (best-effort — failures are
// reported to persist.OnError, never fatal to the hot path); Restore
// rehydrates per tenant at boot with DB-wins-per-id semantics.
package pcc

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// Status is the PCC application lifecycle.
type Status string

const (
	// StatusDraft — application created; no evidence pack generated yet.
	StatusDraft Status = "DRAFT"
	// StatusEvidenceReady — evidence pack generated and current.
	StatusEvidenceReady Status = "EVIDENCE_READY"
	// StatusSubmitted — maker submitted the pack for review (frozen).
	StatusSubmitted Status = "SUBMITTED"
	// StatusIssued — checker approved; certificate of record. Valid one
	// year from issue (PenCom PCC validity).
	StatusIssued Status = "ISSUED"
	// StatusRejected — checker rejected (terminal; frees the
	// employer/year slot for a fresh application).
	StatusRejected Status = "REJECTED"
	// StatusExpired — issued certificate past its one-year validity
	// (terminal; the employer needs a fresh application).
	StatusExpired Status = "EXPIRED"
)

// Domain errors (mapped onto HTTP statuses by cmd/employer-portal).
var (
	ErrNotFound          = errors.New("pcc: application not found")
	ErrEmployerNotFound  = errors.New("pcc: employer not found")
	ErrActiveExists      = errors.New("pcc: an active application already exists for this employer and period year")
	ErrInvalidYear       = errors.New("pcc: invalid period year")
	ErrEvidenceRequired  = errors.New("pcc: evidence pack must be refreshed before submission")
	ErrNotReviewable     = errors.New("pcc: application is not awaiting review")
	ErrActorRequired     = errors.New("pcc: actor identity required")
	ErrReviewerRequired  = errors.New("pcc: reviewer identity required")
	ErrMakerChecker      = errors.New("pcc: reviewer must differ from the submitter (dual control)")
	ErrReasonRequired    = errors.New("pcc: rejection reason required")
	ErrNotExpirable      = errors.New("pcc: only an ISSUED application can expire")
	ErrEvidenceImmutable = errors.New("pcc: evidence is frozen once submitted")
)

// MinPeriodYear bounds period_year below — the Contributory Pension
// Scheme (and the PCC regime) starts with the PRA 2004/2014.
const MinPeriodYear = 2004

// ArrearsPosition is one outstanding late-remittance penalty charge
// against an employer (PRA 2014 s.11(3),(6),(7) arrears engine output —
// an unpaid "penalty:" ledger charge). Outstanding arrears mean the
// remittance record is NOT clean, blocking PCC issuance.
type ArrearsPosition struct {
	Reference   string     `json:"reference"` // ledger reference (penalty:...)
	Period      string     `json:"period"`    // YYYY-MM remittance period
	Outstanding money.Kobo `json:"outstanding_kobo"`
}

// ArrearsSource is the "contributions current" seam: it reports the
// employer's outstanding penalty arrears from the ledger penalty refs
// (the same "penalty:" reference family cmd/member-svc's
// jobPenaltiesAccrue posts idempotently). Wired at the service edge —
// employer-portal has no direct ledger handle, so Wave 12 leaves this
// unwired in the route wiring and RefreshEvidence fails closed
// ("unverified") until the lead wires a ledger-backed implementation.
type ArrearsSource interface {
	// OutstandingArrears returns the employer's unpaid penalty charges as
	// of `at`; an empty slice means a clean remittance record.
	OutstandingArrears(ctx context.Context, tenantID, employerID string, at time.Time) ([]ArrearsPosition, error)
}

// GroupLifeChecker is the PRA 2014 s.4(5) seam: it verifies the employer
// maintains a valid group life insurance policy. Track B owns the
// internal/grouplife implementation; wire it via SetGroupLifeChecker.
type GroupLifeChecker interface {
	// GroupLifeValid reports whether the employer's group life cover is
	// valid at `at`; detail carries a human-readable verification note
	// (e.g. policy number / expiry) recorded into the evidence pack.
	GroupLifeValid(ctx context.Context, tenantID, employerID string, at time.Time) (valid bool, detail string, err error)
}

// EmployerLookup validates that the employer exists before an
// application is opened. Nil lookup skips the check (the routes 404
// unknown employers first).
type EmployerLookup interface {
	EmployerExists(ctx context.Context, tenantID, employerID string) bool
}

// EmployerLookupFunc adapts a function to EmployerLookup.
type EmployerLookupFunc func(ctx context.Context, tenantID, employerID string) bool

// EmployerExists implements EmployerLookup.
func (f EmployerLookupFunc) EmployerExists(ctx context.Context, tenantID, employerID string) bool {
	return f(ctx, tenantID, employerID)
}

// RemittanceEvidence is the "contributions current" section of the pack:
// the employer's outstanding penalty arrears position distilled from the
// ledger penalty refs.
type RemittanceEvidence struct {
	Source                    string     `json:"source"` // "penalty-ledger" | "unwired"
	OutstandingPenaltyCharges int        `json:"outstanding_penalty_charges"`
	PenaltiesOutstandingKobo  money.Kobo `json:"penalties_outstanding_kobo"`
	PeriodsWithArrears        int        `json:"periods_with_arrears"` // distinct YYYY-MM periods
	Clear                     bool       `json:"clear"`                // no outstanding arrears = clean record
}

// GroupLifeEvidence is the PRA 2014 s.4(5) section of the pack.
type GroupLifeEvidence struct {
	Source string `json:"source"` // "group-life-registry" | "unwired"
	Valid  bool   `json:"valid"`
	Detail string `json:"detail,omitempty"`
}

// Evidence is the generated PCC evidence pack — the JSON payload served
// to staff and (Wave 12 scope note) the machine-readable pack itself; a
// rendered PDF pack is out of scope this wave.
type Evidence struct {
	GeneratedAt time.Time          `json:"generated_at"`
	PeriodYear  int                `json:"period_year"`
	Remittance  RemittanceEvidence `json:"remittance"`
	GroupLife   GroupLifeEvidence  `json:"group_life"`
	Findings    []string           `json:"findings,omitempty"` // verification notes incl. "unverified (...)"
}

// Application is one PCC application (the pcc_application row).
type Application struct {
	TenantID   string `json:"tenant_id"`
	ID         string `json:"id"`
	EmployerID string `json:"employer_id"`
	PeriodYear int    `json:"period_year"`
	Status     Status `json:"status"`
	// Denormalised pack headlines (the full pack is Evidence).
	ContributionsClear   bool       `json:"contributions_clear"`
	GroupLifeValid       bool       `json:"group_life_valid"`
	PenaltiesOutstanding money.Kobo `json:"penalties_outstanding_kobo"`
	Evidence             *Evidence  `json:"evidence,omitempty"`
	// Dual control: maker (submitter) and checker (reviewer) differ.
	SubmittedBy string     `json:"submitted_by,omitempty"`
	SubmittedAt *time.Time `json:"submitted_at,omitempty"`
	ReviewedBy  string     `json:"reviewed_by,omitempty"`
	ReviewedAt  *time.Time `json:"reviewed_at,omitempty"`
	// Certificate of record (ISSUED only): cert_ref PCC-{tenant}-{year}-{seq},
	// expires_at = issued_at + 1 year (PenCom PCC validity).
	CertRef   string     `json:"cert_ref,omitempty"`
	IssuedAt  *time.Time `json:"issued_at,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Notes     string     `json:"notes,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// Repo is the durable store contract for PCC applications
// (db/migrations/0024_pcc.sql; the Postgres implementation is
// internal/store.PCCRepo). All methods are ctx-first; a nil concrete
// repo is a safe no-op (platform nil-safe repo convention).
type Repo interface {
	// Save upserts one application keyed (tenant, id). The Postgres
	// implementation guards the upsert so ISSUED rows are immutable
	// except for the ISSUED -> EXPIRED transition.
	Save(ctx context.Context, app Application) error
	// Get returns one application; found=false when absent.
	Get(ctx context.Context, tenantID, id string) (Application, bool, error)
	// LoadAll lists a tenant's applications for boot restore, oldest first.
	LoadAll(ctx context.Context, tenantID string) ([]Application, error)
}

// Event topics published on the backbone (nil-safe via SetBus).
const (
	TopicSubmitted = "pcc.submitted"
	TopicIssued    = "pcc.issued"
	TopicRejected  = "pcc.rejected"
	TopicExpired   = "pcc.expired"
)

// Engine is the PCC application engine: in-memory maps with best-effort
// write-through to a durable Repo, per-tenant DB-wins Restore, audit
// records on the lifecycle transitions and nil-safe event publication.
type Engine struct {
	mu        sync.Mutex
	apps      map[string]map[string]*Application // tenant -> id -> app
	seq       map[string]int                     // tenant -> app id sequence
	certSeq   map[string]int                     // tenant|year -> issued-cert sequence
	restored  map[string]bool                    // tenants rehydrated from the repo
	repo      Repo
	audit     *audit.Store // nil-safe
	bus       events.Publisher
	lookup    EmployerLookup
	arrears   ArrearsSource
	groupLife GroupLifeChecker
	now       func() time.Time // testable clock
}

// NewEngine returns an empty engine. audit may be nil (audit emission is
// skipped); repo may be nil (in-memory mode).
func NewEngine(a *audit.Store, repo Repo) *Engine {
	return &Engine{
		apps:     map[string]map[string]*Application{},
		seq:      map[string]int{},
		certSeq:  map[string]int{},
		restored: map[string]bool{},
		audit:    a,
		repo:     repo,
		now:      func() time.Time { return time.Now().UTC() },
	}
}

// SetBus attaches the event backbone (nil-safe no-op).
func (e *Engine) SetBus(b events.Publisher) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.bus = b
}

// SetEmployerLookup wires the employer-existence seam (nil skips it).
func (e *Engine) SetEmployerLookup(l EmployerLookup) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lookup = l
}

// SetArrearsSource wires the "contributions current" seam.
func (e *Engine) SetArrearsSource(s ArrearsSource) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.arrears = s
}

// SetGroupLifeChecker wires the PRA s.4(5) group-life seam.
func (e *Engine) SetGroupLifeChecker(c GroupLifeChecker) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.groupLife = c
}

// SetClock overrides the clock (tests only).
func (e *Engine) SetClock(now func() time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = now
}

// seams returns the current seam set (snapshot under lock).
func (e *Engine) seams() (lookup EmployerLookup, arrears ArrearsSource, gl GroupLifeChecker) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lookup, e.arrears, e.groupLife
}

func (e *Engine) tenantApps(tenant string) map[string]*Application {
	m, ok := e.apps[tenant]
	if !ok {
		m = map[string]*Application{}
		e.apps[tenant] = m
	}
	return m
}

func validYear(year int, now time.Time) bool {
	return year >= MinPeriodYear && year <= now.Year()+1
}

// NewApplication opens a DRAFT PCC application for an employer and
// period year. One ACTIVE application per employer per year is enforced
// (ErrActiveExists); the employer-existence seam, when wired, gates
// creation (ErrEmployerNotFound).
func (e *Engine) NewApplication(ctx context.Context, tenantID, employerID string, year int, actor string) (Application, error) {
	lookup, _, _ := e.seams()
	if lookup != nil && !lookup.EmployerExists(ctx, tenantID, employerID) {
		return Application{}, ErrEmployerNotFound
	}
	now := e.now()
	if !validYear(year, now) {
		return Application{}, ErrInvalidYear
	}
	e.mu.Lock()
	m := e.tenantApps(tenantID)
	for _, a := range m {
		if a.EmployerID == employerID && a.PeriodYear == year &&
			a.Status != StatusRejected && a.Status != StatusExpired {
			cur := *a
			e.mu.Unlock()
			return cur, ErrActiveExists
		}
	}
	e.seq[tenantID]++
	app := &Application{
		TenantID:   tenantID,
		ID:         fmt.Sprintf("pcc-%d", e.seq[tenantID]),
		EmployerID: employerID,
		PeriodYear: year,
		Status:     StatusDraft,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	m[app.ID] = app
	out := *app
	e.mu.Unlock()
	e.writeThrough(out)
	return out, nil
}

// RefreshEvidence (re)generates the evidence pack from the wired seams:
// contributions_clear is recomputed from the employer's outstanding
// ledger penalty arrears (no arrears = clean remittance record) and
// group_life_valid from the GroupLifeChecker. Fail-closed: an unwired or
// erroring seam reports false and records an "unverified (...)" finding.
// Only DRAFT/EVIDENCE_READY applications may be refreshed — the pack is
// frozen at Submit (ErrEvidenceImmutable) and ISSUED rows are immutable.
func (e *Engine) RefreshEvidence(ctx context.Context, tenantID, id string) (Application, error) {
	e.mu.Lock()
	app, ok := e.apps[tenantID][id]
	e.mu.Unlock()
	if !ok {
		return Application{}, ErrNotFound
	}
	if app.Status != StatusDraft && app.Status != StatusEvidenceReady {
		return *app, ErrEvidenceImmutable
	}
	_, arrears, gl := e.seams()
	now := e.now()
	ev := Evidence{GeneratedAt: now, PeriodYear: app.PeriodYear}

	// Remittance section: outstanding penalty arrears from the ledger refs.
	switch {
	case arrears == nil:
		ev.Remittance = RemittanceEvidence{Source: "unwired"}
		ev.Findings = append(ev.Findings, "remittance record unverified (arrears source not wired)")
	default:
		positions, err := arrears.OutstandingArrears(ctx, app.TenantID, app.EmployerID, now)
		if err != nil {
			ev.Remittance = RemittanceEvidence{Source: "penalty-ledger"}
			ev.Findings = append(ev.Findings, fmt.Sprintf("remittance record unverified (arrears query failed: %v)", err))
			break
		}
		rem := RemittanceEvidence{Source: "penalty-ledger", OutstandingPenaltyCharges: len(positions)}
		periods := map[string]bool{}
		for _, p := range positions {
			rem.PenaltiesOutstandingKobo += p.Outstanding
			if p.Period != "" {
				periods[p.Period] = true
			}
		}
		rem.PeriodsWithArrears = len(periods)
		rem.Clear = rem.PenaltiesOutstandingKobo == 0 && len(positions) == 0
		ev.Remittance = rem
		if !rem.Clear {
			ev.Findings = append(ev.Findings, fmt.Sprintf("%d outstanding penalty charge(s) totalling %d kobo across %d period(s)",
				rem.OutstandingPenaltyCharges, int64(rem.PenaltiesOutstandingKobo), rem.PeriodsWithArrears))
		}
	}

	// Group life section: PRA 2014 s.4(5).
	switch {
	case gl == nil:
		ev.GroupLife = GroupLifeEvidence{Source: "unwired"}
		ev.Findings = append(ev.Findings, "group life cover unverified (checker not wired)")
	default:
		valid, detail, err := gl.GroupLifeValid(ctx, app.TenantID, app.EmployerID, now)
		switch {
		case err != nil:
			ev.GroupLife = GroupLifeEvidence{Source: "group-life-registry"}
			ev.Findings = append(ev.Findings, fmt.Sprintf("group life cover unverified (checker failed: %v)", err))
		default:
			ev.GroupLife = GroupLifeEvidence{Source: "group-life-registry", Valid: valid, Detail: detail}
			if !valid {
				ev.Findings = append(ev.Findings, "no valid group life cover on record (PRA 2014 s.4(5))")
			}
		}
	}

	e.mu.Lock()
	app, ok = e.apps[tenantID][id]
	if !ok {
		e.mu.Unlock()
		return Application{}, ErrNotFound
	}
	if app.Status != StatusDraft && app.Status != StatusEvidenceReady {
		out := *app
		e.mu.Unlock()
		return out, ErrEvidenceImmutable
	}
	app.Evidence = &ev
	app.ContributionsClear = ev.Remittance.Clear
	app.GroupLifeValid = ev.GroupLife.Valid
	app.PenaltiesOutstanding = ev.Remittance.PenaltiesOutstandingKobo
	app.Status = StatusEvidenceReady
	app.UpdatedAt = now
	out := *app
	e.mu.Unlock()
	e.writeThrough(out)
	return out, nil
}

// Submit moves EVIDENCE_READY -> SUBMITTED under the maker's identity;
// the pack freezes. Audit + pcc.submitted event.
func (e *Engine) Submit(tenantID, id, actor string) (Application, error) {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return Application{}, ErrActorRequired
	}
	e.mu.Lock()
	app, ok := e.apps[tenantID][id]
	if !ok {
		e.mu.Unlock()
		return Application{}, ErrNotFound
	}
	if app.Status == StatusDraft {
		e.mu.Unlock()
		return *app, ErrEvidenceRequired
	}
	if app.Status != StatusEvidenceReady {
		out := *app
		e.mu.Unlock()
		return out, ErrNotReviewable
	}
	now := e.now()
	app.Status = StatusSubmitted
	app.SubmittedBy = actor
	app.SubmittedAt = &now
	app.UpdatedAt = now
	out := *app
	e.mu.Unlock()
	e.appendAudit(audit.Record{TenantID: tenantID, Actor: actor,
		Action: "pcc.submitted", EntityType: "pcc_application", EntityID: id,
		After: map[string]any{"employer_id": out.EmployerID, "period_year": out.PeriodYear,
			"contributions_clear": out.ContributionsClear, "group_life_valid": out.GroupLifeValid}})
	e.publish(TopicSubmitted, out, actor)
	e.writeThrough(out)
	return out, nil
}

// Review applies the checker's decision under dual control: the reviewer
// must differ from the submitter (ErrMakerChecker). APPROVE issues the
// certificate — cert_ref PCC-{tenant}-{year}-{seq} (caller may supply an
// explicit ref), issued_at now, expires_at = issued_at + 1 year (PenCom
// PCC validity) — and the row becomes immutable. REJECT requires a
// reason and is terminal, freeing the employer/year slot.
func (e *Engine) Review(tenantID, id, reviewer string, approve bool, reason, certRef string) (Application, error) {
	reviewer = strings.TrimSpace(reviewer)
	if reviewer == "" {
		return Application{}, ErrReviewerRequired
	}
	reason = strings.TrimSpace(reason)
	if !approve && reason == "" {
		return Application{}, ErrReasonRequired
	}
	e.mu.Lock()
	app, ok := e.apps[tenantID][id]
	if !ok {
		e.mu.Unlock()
		return Application{}, ErrNotFound
	}
	if reviewer == app.SubmittedBy {
		e.mu.Unlock()
		return *app, ErrMakerChecker
	}
	if app.Status != StatusSubmitted {
		out := *app
		e.mu.Unlock()
		return out, ErrNotReviewable
	}
	now := e.now()
	app.ReviewedBy = reviewer
	app.ReviewedAt = &now
	app.UpdatedAt = now
	var topic, action string
	if approve {
		key := fmt.Sprintf("%s|%d", tenantID, app.PeriodYear)
		e.certSeq[key]++
		if strings.TrimSpace(certRef) != "" {
			app.CertRef = strings.TrimSpace(certRef)
		} else {
			app.CertRef = fmt.Sprintf("PCC-%s-%d-%d", tenantID, app.PeriodYear, e.certSeq[key])
		}
		app.Status = StatusIssued
		app.IssuedAt = &now
		exp := now.AddDate(1, 0, 0) // PCC valid ONE YEAR from issue
		app.ExpiresAt = &exp
		if reason != "" {
			app.Notes = reason
		}
		topic, action = TopicIssued, "pcc.issued"
	} else {
		app.Status = StatusRejected
		app.Notes = reason
		topic, action = TopicRejected, "pcc.rejected"
	}
	out := *app
	e.mu.Unlock()
	e.appendAudit(audit.Record{TenantID: tenantID, Actor: reviewer,
		Action: action, EntityType: "pcc_application", EntityID: id,
		After: map[string]any{"employer_id": out.EmployerID, "period_year": out.PeriodYear,
			"submitted_by": out.SubmittedBy, "cert_ref": out.CertRef, "expires_at": out.ExpiresAt, "reason": reason}})
	e.publish(topic, out, reviewer)
	e.writeThrough(out)
	return out, nil
}

// Expire flips ISSUED -> EXPIRED once the certificate is past its
// one-year validity. expired=false (and no state change) when the
// certificate is still valid at `at`; ErrNotExpirable for any other
// status. Audit + pcc.expired event on the transition.
func (e *Engine) Expire(tenantID, id string, at time.Time) (Application, bool, error) {
	e.mu.Lock()
	app, ok := e.apps[tenantID][id]
	if !ok {
		e.mu.Unlock()
		return Application{}, false, ErrNotFound
	}
	if app.Status != StatusIssued {
		out := *app
		e.mu.Unlock()
		return out, false, ErrNotExpirable
	}
	if app.ExpiresAt == nil || !at.After(*app.ExpiresAt) {
		out := *app
		e.mu.Unlock()
		return out, false, nil
	}
	app.Status = StatusExpired
	app.UpdatedAt = at
	out := *app
	e.mu.Unlock()
	e.appendAudit(audit.Record{TenantID: tenantID, Actor: "pcc-engine",
		Action: "pcc.expired", EntityType: "pcc_application", EntityID: id,
		After: map[string]any{"employer_id": out.EmployerID, "period_year": out.PeriodYear,
			"cert_ref": out.CertRef, "expires_at": out.ExpiresAt}})
	e.publish(TopicExpired, out, "pcc-engine")
	e.writeThrough(out)
	return out, true, nil
}

// Get returns one application.
func (e *Engine) Get(tenantID, id string) (Application, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	app, ok := e.apps[tenantID][id]
	if !ok {
		return Application{}, false
	}
	return *app, true
}

// List returns an employer's applications, newest period year first then
// by id (empty employerID lists the whole tenant). List is a pure read:
// expiry is an explicit transition (Expire), so the recorded status is
// the truth until Expire runs.
func (e *Engine) List(tenantID, employerID string) []Application {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Application
	for _, a := range e.apps[tenantID] {
		if employerID == "" || a.EmployerID == employerID {
			out = append(out, *a)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PeriodYear != out[j].PeriodYear {
			return out[i].PeriodYear > out[j].PeriodYear
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// AttachRepo wires the durable write-through repo. Nil-safe: a nil repo
// disables persistence (in-memory mode).
func (e *Engine) AttachRepo(r Repo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.repo = r
}

// repoSnapshot returns the attached repo (nil when in-memory only).
func (e *Engine) repoSnapshot() Repo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.repo
}

// writeThrough persists one application best-effort in the platform's
// persist.OnError style: a repo failure is reported, never fatal to the
// hot path. A nil repo is a no-op.
func (e *Engine) writeThrough(app Application) {
	repo := e.repoSnapshot()
	if repo == nil {
		return
	}
	if err := repo.Save(context.Background(), app); err != nil {
		persist.OnError(err)
	}
}

// Restore rehydrates the tenant's applications from the durable repo
// with DB-wins-per-id semantics: rows the DB holds replace any in-memory
// entry under the same id, while in-memory entries the DB does not know
// are kept (never persisted). Idempotent per tenant — safe to call on
// every request; failures are reported via persist.OnError and leave the
// in-memory state untouched (fail-open to memory).
func (e *Engine) Restore(ctx context.Context, tenantID string) error {
	e.mu.Lock()
	if e.restored[tenantID] {
		e.mu.Unlock()
		return nil
	}
	repo := e.repo
	e.mu.Unlock()
	if repo == nil {
		return nil
	}
	rows, err := repo.LoadAll(ctx, tenantID)
	if err != nil {
		persist.OnError(err)
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.tenantApps(tenantID)
	for _, row := range rows {
		row := row
		m[row.ID] = &row
		// Keep the id/cert sequences ahead of anything the DB knows so
		// post-restore ids and cert refs never collide.
		var n int
		if _, err := fmt.Sscanf(row.ID, "pcc-%d", &n); err == nil && n > e.seq[tenantID] {
			e.seq[tenantID] = n
		}
		if row.CertRef != "" {
			key := fmt.Sprintf("%s|%d", tenantID, row.PeriodYear)
			var cn int
			if _, err := fmt.Sscanf(row.CertRef, fmt.Sprintf("PCC-%s-%d-%%d", tenantID, row.PeriodYear), &cn); err == nil && cn > e.certSeq[key] {
				e.certSeq[key] = cn
			}
		}
	}
	e.restored[tenantID] = true
	return nil
}

// appendAudit records a lifecycle event on the audit chain (nil-safe).
func (e *Engine) appendAudit(r audit.Record) {
	if e.audit != nil {
		e.audit.Append(r)
	}
}

// publish fires one backbone event (nil bus = no-op).
func (e *Engine) publish(topic string, app Application, actor string) {
	e.mu.Lock()
	bus := e.bus
	e.mu.Unlock()
	if bus == nil {
		return
	}
	bus.Publish(events.New(topic, app.TenantID, app.ID, actor, map[string]any{
		"application_id": app.ID, "employer_id": app.EmployerID,
		"period_year": app.PeriodYear, "status": string(app.Status),
		"cert_ref": app.CertRef, "expires_at": app.ExpiresAt,
	}))
}
