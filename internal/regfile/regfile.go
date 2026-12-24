// Package regfile implements the PenCom regulatory-filing calendar:
// recurring obligations (monthly contribution schedules, quarterly
// returns, annual audited statements) with due-date tracking,
// auto-generated submission payloads and a lateness penalty guard
// (2% per month on unremitted contributions per PRA s.11) so the PFA
// never misses a filing.
package regfile

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// FilingKind classifies an obligation.
type FilingKind string

const (
	FilingMonthlySchedule FilingKind = "MONTHLY_SCHEDULE" // contribution schedule
	FilingQuarterlyReturn FilingKind = "QUARTERLY_RETURN"
	FilingAnnualStatement FilingKind = "ANNUAL_STATEMENT"
	// PenCom securities-lending & repo circular (Sep 2025): the
	// board-approved Securities Lending & Repo Policy must reach PenCom
	// within 90 days of approval, and is reviewed annually. Due dates are
	// computed by internal/investment (Policy.SubmissionDue/ReviewDue) and
	// tracked here as ordinary obligations (DueSoon/Late flags give the
	// compliance surface).
	FilingSecLendPolicySubmission FilingKind = "SECLEND_POLICY_SUBMISSION"
	FilingSecLendPolicyReview     FilingKind = "SECLEND_POLICY_REVIEW"
	// PenCom shared-services circular (Sep 2025): each intra-group CSSA
	// policy (cssa.go) carries an annual board-review obligation, tracked
	// here as an ordinary filing. Period is the owning policy's ID.
	FilingCSSAReview FilingKind = "CSSA_POLICY_REVIEW"
)

// Status is the filing lifecycle.
type Status string

const (
	StatusPending   Status = "PENDING"
	StatusGenerated Status = "GENERATED"
	StatusFiled     Status = "FILED"
	StatusLate      Status = "LATE"
)

var (
	ErrNoFiling      = errors.New("regfile: filing not found")
	ErrBadTransition = errors.New("regfile: invalid filing transition")
)

// Filing is one obligation instance.
type Filing struct {
	ID       string     `json:"id"`
	TenantID string     `json:"tenant_id"`
	Kind     FilingKind `json:"kind"`
	Period   string     `json:"period"` // YYYY-MM or YYYY-Qn
	DueDate  time.Time  `json:"due_date"`
	Status   Status     `json:"status"`
	Payload  string     `json:"payload"` // generated return body
	FiledAt  *time.Time `json:"filed_at,omitempty"`
	Penalty  money.Kobo `json:"penalty_kobo"` // accrued lateness penalty
}

// PenaltyMonthlyBps is the PRA s.11 lateness penalty: 2% per month.
const PenaltyMonthlyBps = 200

// Engine manages the calendar and the CSSA policy registry (cssa.go).
type Engine struct {
	mu      sync.Mutex
	filings map[string]*Filing
	cssa    map[string]*CSSAPolicy
	seq     int
	sink    persist.Sink
}

func NewEngine() *Engine {
	return &Engine{filings: map[string]*Filing{}, cssa: map[string]*CSSAPolicy{}}
}

// Schedule registers a filing obligation.
func (e *Engine) Schedule(tenantID string, kind FilingKind, period string, due time.Time) Filing {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seq++
	f := &Filing{ID: fmt.Sprintf("rf-%06d", e.seq), TenantID: tenantID, Kind: kind,
		Period: period, DueDate: due, Status: StatusPending}
	e.filings[tenantID+"|"+f.ID] = f
	persist.Save(e.sink, kindFiling, tenantID, f.ID, f)
	return *f
}

// ScheduleSecLendPolicy registers the two obligations created when the
// board approves the Securities Lending & Repo Policy (PenCom Sep-2025
// circular): submission to PenCom within 90 days of approval, and the
// annual review. Due dates come from internal/investment
// (Policy.SubmissionDue / Policy.ReviewDue); period is the policy label
// (e.g. "2025-board-approval"). Returns (submission, review) filings.
func (e *Engine) ScheduleSecLendPolicy(tenantID, period string, submissionDue, reviewDue time.Time) (Filing, Filing) {
	sub := e.Schedule(tenantID, FilingSecLendPolicySubmission, period, submissionDue)
	rev := e.Schedule(tenantID, FilingSecLendPolicyReview, period, reviewDue)
	return sub, rev
}

// Generate produces the submission payload (PENDING/LATE → GENERATED).
func (e *Engine) Generate(tenantID, id, payload string, at time.Time) (Filing, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, ok := e.filings[tenantID+"|"+id]
	if !ok {
		return Filing{}, ErrNoFiling
	}
	if f.Status == StatusFiled {
		return Filing{}, ErrBadTransition
	}
	f.Payload = payload
	if at.After(f.DueDate) {
		f.Status = StatusLate
	} else {
		f.Status = StatusGenerated
	}
	persist.Save(e.sink, kindFiling, tenantID, f.ID, f)
	return *f, nil
}

// File marks a filing submitted; late filings accrue the s.11 penalty on
// the outstanding amount (2% per started month late).
func (e *Engine) File(tenantID, id string, outstanding money.Kobo, at time.Time) (Filing, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	f, ok := e.filings[tenantID+"|"+id]
	if !ok {
		return Filing{}, ErrNoFiling
	}
	if f.Status == StatusPending || f.Status == StatusFiled {
		return Filing{}, ErrBadTransition
	}
	if at.After(f.DueDate) && outstanding > 0 {
		monthsLate := int64(at.Sub(f.DueDate).Hours()/(24*30)) + 1
		f.Penalty = outstanding * money.Kobo(PenaltyMonthlyBps*monthsLate) / 10000
	}
	f.Status = StatusFiled
	f.FiledAt = &at
	persist.Save(e.sink, kindFiling, tenantID, f.ID, f)
	return *f, nil
}

// DueSoon lists non-filed filings due within the horizon.
func (e *Engine) DueSoon(tenantID string, at time.Time, horizon time.Duration) []Filing {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Filing
	for _, f := range e.filings {
		if f.TenantID == tenantID && f.Status != StatusFiled && f.DueDate.Sub(at) <= horizon {
			out = append(out, *f)
		}
	}
	return out
}

// List lists a tenant's filings.
func (e *Engine) List(tenantID string) []Filing {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Filing
	for _, f := range e.filings {
		if f.TenantID == tenantID {
			out = append(out, *f)
		}
	}
	return out
}
