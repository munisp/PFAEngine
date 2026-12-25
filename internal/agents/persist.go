package agents

// persist.go — Wave 10 (NFR-10) durability for the APA KPI engine. The
// engine keeps its fast in-memory state and writes through to a Repo on
// every mutation; on boot Restore folds the durable rows back in with
// DB-wins semantics (the durable store replaces the tenant's volatile
// activity/assessment/commission state, then the in-memory engine is
// authoritative again). The KPI ladder semantics and multipliers are
// untouched — this file only adds persistence, the routable activity
// entry point and the restore contract.
//
// Write-through is best-effort in the platform's persist.OnError style: a
// repo failure is reported, never fatal to the hot path. The concrete
// Postgres implementation is internal/store.AgentRepo
// (db/migrations/0021_apa_persistence.sql).

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// ErrBadActivityKind rejects an activity kind outside the KPI vocabulary
// (CONTRIBUTION / CONTINGENCY_WITHDRAWAL / ENROLMENT).
var ErrBadActivityKind = errors.New("agents: activity kind must be CONTRIBUTION, CONTINGENCY_WITHDRAWAL or ENROLMENT")

// Repo is the durable store contract for APA KPI state: the activity log,
// the per-(agent, period) assessments and the WORM commission entries the
// assessments mint. All methods are per-tenant scoped; a nil concrete
// repo is a safe no-op (platform nil-safe repo convention).
type Repo interface {
	// SaveActivity appends one activity row. Idempotent by (tenant,
	// agent, ref) when Ref is set, and by (tenant, id) always.
	SaveActivity(ctx context.Context, a Activity) error
	// LoadActivities lists a tenant's activity rows; agentID and period
	// (calendar quarter "YYYY-Qn") are optional filters ("" = all).
	LoadActivities(ctx context.Context, tenantID, agentID, period string) ([]Activity, error)
	// SaveAssessment upserts one assessment; the (tenant, agent, period)
	// unique key makes a repeat write a no-op (a period's bonus never
	// persists twice).
	SaveAssessment(ctx context.Context, a KPIAssessment) error
	// LoadAssessments lists a tenant's assessments; agentID and period
	// are optional filters.
	LoadAssessments(ctx context.Context, tenantID, agentID, period string) ([]KPIAssessment, error)
	// SaveCommission appends one WORM commission row (kind included;
	// "" = legacy flat origination).
	SaveCommission(ctx context.Context, c Commission) error
	// ListCommissions lists a tenant's commission ledger (kind
	// included); agentID and period are optional filters.
	ListCommissions(ctx context.Context, tenantID, agentID, period string) ([]Commission, error)
}

// AttachRepo wires the durable write-through repo. Nil-safe: a nil repo
// disables persistence (in-memory mode, e.g. DATABASE_URL unset).
func (e *Engine) AttachRepo(r Repo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.repo = r
}

// SetRepo is an alias for AttachRepo, mirroring the member registry's
// SetRepo wiring in cmd/member-svc.
func (e *Engine) SetRepo(r Repo) { e.AttachRepo(r) }

// repoSnapshot returns the attached repo (nil when in-memory only).
func (e *Engine) repoSnapshot() Repo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.repo
}

// RecordActivity is the routable KPI-activity entry point (Wave 10): one
// call validates, appends and write-through-persists an activity row.
//
//   - ENROLMENT records the agent→member attribution link the AUM
//     attribution (aum.go) reads; no amount or prior-enrolment required.
//   - CONTRIBUTION requires a positive amount and a member the agent
//     mobilised (via Enrol or an ENROLMENT activity) — KPI activity must
//     attach to the agent's own book, same rule as RecordContribution.
//   - CONTINGENCY_WITHDRAWAL carries no amount; same book rule.
//
// Idempotent by ref: a repeat call with a non-empty ref already recorded
// for the (tenant, agent) pair returns the original row.
func (e *Engine) RecordActivity(tenantID, agentID, memberID string, kind ActivityKind, amount money.Kobo, ref string, at time.Time) (Activity, error) {
	return e.recordActivity(tenantID, agentID, memberID, kind, amount, ref, Bundle{}, at)
}

// recordActivity is the shared core of RecordActivity and
// RecordActivityWithBundle (Wave 13): bundle is the optional insurance-
// bundle metadata attachment (zero Bundle{} = none).
func (e *Engine) recordActivity(tenantID, agentID, memberID string, kind ActivityKind, amount money.Kobo, ref string, bundle Bundle, at time.Time) (Activity, error) {
	e.mu.Lock()
	if _, ok := e.agents[tenantID+"|"+agentID]; !ok {
		e.mu.Unlock()
		return Activity{}, ErrNoAgent
	}
	if ref != "" {
		for _, a := range e.activities {
			if a.TenantID == tenantID && a.AgentID == agentID && a.Ref == ref {
				e.mu.Unlock()
				return a, nil
			}
		}
	}
	switch kind {
	case ActivityEnrolment:
		// Attribution link only; no amount/book requirement.
	case ActivityContribution:
		if amount <= 0 {
			e.mu.Unlock()
			return Activity{}, ErrBadAmount
		}
		if !e.mobilisedLocked(tenantID, agentID, memberID) &&
			!e.enrolmentActivityLocked(tenantID, agentID, memberID) {
			e.mu.Unlock()
			return Activity{}, ErrNotMobilised
		}
	case ActivityContingencyWithdrawal:
		if !e.mobilisedLocked(tenantID, agentID, memberID) &&
			!e.enrolmentActivityLocked(tenantID, agentID, memberID) {
			e.mu.Unlock()
			return Activity{}, ErrNotMobilised
		}
	default:
		e.mu.Unlock()
		return Activity{}, ErrBadActivityKind
	}
	e.seq++
	a := Activity{ID: fmt.Sprintf("aga-%06d", e.seq), TenantID: tenantID, AgentID: agentID,
		RSAID: memberID, Kind: kind, Amount: amount, At: at, Ref: ref,
		BundleCode: bundle.Code, BundlePremiumKobo: bundle.PremiumKobo}
	e.activities = append(e.activities, a)
	repo := e.repo
	e.mu.Unlock()
	if repo != nil {
		if err := repo.SaveActivity(context.Background(), a); err != nil {
			persist.OnError(err)
		}
	}
	return a, nil
}

// enrolmentActivityLocked reports whether the agent mobilised memberID via
// an ENROLMENT activity row (the AUM-attribution link).
func (e *Engine) enrolmentActivityLocked(tenantID, agentID, memberID string) bool {
	for _, a := range e.activities {
		if a.TenantID == tenantID && a.AgentID == agentID &&
			a.Kind == ActivityEnrolment && a.RSAID == memberID {
			return true
		}
	}
	return false
}

// Assess runs AssessKPI and writes the result (and the bonus commission
// entry it minted, when any) through to the durable repo. Engine semantics
// are unchanged: a repeat assessment for the (agent, period) pair returns
// the stored assessment with ErrKPIAssessed.
func (e *Engine) Assess(tenantID, agentID, period string, managementFees money.Kobo, at time.Time) (KPIAssessment, error) {
	a, err := e.AssessKPI(tenantID, agentID, period, managementFees, at)
	if err != nil {
		return a, err
	}
	repo := e.repoSnapshot()
	if repo != nil {
		if err := repo.SaveAssessment(context.Background(), a); err != nil {
			persist.OnError(err)
		}
		// The assessment's bonus WORM commission row is persisted too —
		// the durable ledger stays the single source of truth for money.
		if a.BonusCommissionID != "" {
			if c, ok := e.commissionByID(a.BonusCommissionID); ok {
				if err := repo.SaveCommission(context.Background(), c); err != nil {
					persist.OnError(err)
				}
			}
		}
	}
	return a, nil
}

// commissionByID returns a copy of one commission-ledger entry.
func (e *Engine) commissionByID(id string) (Commission, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.commissions {
		if c.ID == id {
			return c, true
		}
	}
	return Commission{}, false
}

// Agents lists a tenant's accredited agents in ID (accreditation) order.
func (e *Engine) Agents(tenantID string) []Agent {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Agent
	for _, a := range e.agents {
		if a.TenantID == tenantID {
			out = append(out, *a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Restore rehydrates the tenant's APA KPI state from the durable repo at
// boot with DB-wins semantics: the tenant's volatile activities,
// assessments and commissions are dropped and replaced by the durable
// rows (the in-memory engine is authoritative again post-restore). Agents
// and enrolments rehydrate separately (rehydrate.go from the innovate
// store) and are NOT touched here. A nil repo is a no-op.
func (e *Engine) Restore(ctx context.Context, tenantID string) error {
	repo := e.repoSnapshot()
	if repo == nil {
		return nil
	}
	acts, err := repo.LoadActivities(ctx, tenantID, "", "")
	if err != nil {
		return err
	}
	comms, err := repo.ListCommissions(ctx, tenantID, "", "")
	if err != nil {
		return err
	}
	asms, err := repo.LoadAssessments(ctx, tenantID, "", "")
	if err != nil {
		return err
	}
	e.mu.Lock()
	keptActs := e.activities[:0]
	for _, a := range e.activities {
		if a.TenantID != tenantID {
			keptActs = append(keptActs, a)
		}
	}
	e.activities = keptActs
	keptComms := e.commissions[:0]
	for _, c := range e.commissions {
		if c.TenantID != tenantID {
			keptComms = append(keptComms, c)
		}
	}
	e.commissions = keptComms
	for k := range e.assessments {
		if e.assessments[k].TenantID == tenantID {
			delete(e.assessments, k)
		}
	}
	e.mu.Unlock()
	// Fold the durable rows in via the idempotent Load* rehydration path
	// (rehydrate.go), which also advances the shared ID sequence.
	for _, a := range acts {
		e.LoadActivity(a)
	}
	for _, c := range comms {
		e.LoadCommission(c)
	}
	for _, a := range asms {
		e.LoadKPIAssessment(a)
	}
	return nil
}
