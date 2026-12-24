// cssa.go implements the PenCom shared-services circular (September
// 2025): LPFO intra-group shared services (ICT, information security, HR,
// marketing, ...) must be governed by arm's-length, board-approved CSSA
// (Centralised Shared Services Arrangement) policies. This file adds
// lightweight policy tracking on top of the filing calendar, following
// the seclend policy-tracker pattern (internal/investment/seclend.go):
//
//   - RegisterCSSA records one board-approved policy: service category
//     and the intra-group counterparty entity the service is received
//     from / provided to.
//   - Every policy carries an ANNUAL board-review obligation, tracked as
//     an ordinary regfile deadline (FilingCSSAReview) so DueSoon/List
//     surface it alongside every other obligation.
//   - An overdue annual review is a compliance breach: CSSABreaches
//     returns Breach-style records the service layer MUST mirror into
//     the audit chain (NFR-05) — see AuditActionCSSAReviewOverdue. The
//     engine itself stays audit-free, exactly like investment.Policy.
//
// Policies rehydrate from boot snapshots (kind "regfile.cssa"); the
// review deadline filings rehydrate with the rest of the calendar.
package regfile

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
)

// RuleCSSAReviewOverdue is the compliance rule identifier for an overdue
// annual CSSA policy review.
const RuleCSSAReviewOverdue = "CSSA_POLICY_REVIEW_OVERDUE"

// AuditActionCSSAReviewOverdue is the audit action the service layer
// should append (actor "system", entity_type "cssa_policy") for every
// breach CSSABreaches returns — the engine is audit-free by design
// (same contract as internal/investment PolicyBreaches).
const AuditActionCSSAReviewOverdue = "cssa.policy_review_overdue"

// CSSAReviewPeriodYears is the annual review cadence for CSSA policies.
const CSSAReviewPeriodYears = 1

var (
	ErrBadCSSACategory     = errors.New("regfile: invalid CSSA service category")
	ErrBadCSSACounterparty = errors.New("regfile: CSSA counterparty entity is required")
	ErrNoCSSAPolicy        = errors.New("regfile: CSSA policy not found")
)

// CSSACategory classifies the intra-group shared service.
type CSSACategory string

const (
	CSSACategoryICT       CSSACategory = "ICT"
	CSSACategoryInfoSec   CSSACategory = "INFOSEC"
	CSSACategoryHR        CSSACategory = "HR"
	CSSACategoryMarketing CSSACategory = "MARKETING"
	CSSACategoryFinance   CSSACategory = "FINANCE"
	CSSACategoryLegal     CSSACategory = "LEGAL"
	CSSACategoryOther     CSSACategory = "OTHER"
)

// Valid reports whether c is a recognised service category.
func (c CSSACategory) Valid() bool {
	switch c {
	case CSSACategoryICT, CSSACategoryInfoSec, CSSACategoryHR,
		CSSACategoryMarketing, CSSACategoryFinance, CSSACategoryLegal,
		CSSACategoryOther:
		return true
	}
	return false
}

// CSSAPolicy is one board-approved intra-group shared-services policy.
type CSSAPolicy struct {
	ID              string       `json:"id"`
	TenantID        string       `json:"tenant_id"`
	Category        CSSACategory `json:"category"`
	Counterparty    string       `json:"counterparty"` // intra-group LPFO entity
	BoardApprovedAt time.Time    `json:"board_approved_at"`
	LastReviewAt    *time.Time   `json:"last_review_at,omitempty"`
}

// ReviewDue is the next annual review deadline: one year after the last
// review, or one year after board approval when never reviewed (same
// convention as the seclend policy tracker).
func (p CSSAPolicy) ReviewDue() time.Time {
	base := p.BoardApprovedAt
	if p.LastReviewAt != nil {
		base = *p.LastReviewAt
	}
	return base.AddDate(CSSAReviewPeriodYears, 0, 0)
}

// CSSABreach is one compliance flag for an overdue CSSA obligation. The
// caller persists it to the audit chain (see AuditActionCSSAReviewOverdue).
type CSSABreach struct {
	Rule     string    `json:"rule"`
	PolicyID string    `json:"policy_id"`
	Detail   string    `json:"detail"`
	Due      time.Time `json:"due"`
}

// kindCSSA is the snapshot kind owned by the CSSA registry.
const kindCSSA = "regfile.cssa"

// RegisterCSSA records one board-approved CSSA policy and schedules its
// first annual review deadline as a filing (FilingCSSAReview, period =
// policy ID). Category must be recognised and the intra-group
// counterparty entity is mandatory — an arm's-length policy without a
// named counterparty is meaningless.
func (e *Engine) RegisterCSSA(tenantID string, category CSSACategory, counterparty string, boardApprovedAt time.Time) (CSSAPolicy, Filing, error) {
	if !category.Valid() {
		return CSSAPolicy{}, Filing{}, ErrBadCSSACategory
	}
	if counterparty == "" {
		return CSSAPolicy{}, Filing{}, ErrBadCSSACounterparty
	}
	e.mu.Lock()
	e.seq++
	p := &CSSAPolicy{
		ID: fmt.Sprintf("cssa-%06d", e.seq), TenantID: tenantID,
		Category: category, Counterparty: counterparty,
		BoardApprovedAt: boardApprovedAt,
	}
	e.cssa[tenantID+"|"+p.ID] = p
	cp := *p
	due := p.ReviewDue()
	e.mu.Unlock()
	persist.Save(e.sink, kindCSSA, tenantID, p.ID, cp)
	f := e.Schedule(tenantID, FilingCSSAReview, p.ID, due)
	return cp, f, nil
}

// RecordCSSAReview marks the annual board review of a policy completed:
// LastReviewAt advances, any open review filing for the policy is closed
// (the review IS the fulfilment — overdue instances were already flagged
// by CSSABreaches), and the next annual deadline is scheduled.
func (e *Engine) RecordCSSAReview(tenantID, policyID string, at time.Time) (CSSAPolicy, Filing, error) {
	e.mu.Lock()
	p, ok := e.cssa[tenantID+"|"+policyID]
	if !ok {
		e.mu.Unlock()
		return CSSAPolicy{}, Filing{}, ErrNoCSSAPolicy
	}
	p.LastReviewAt = &at
	// Close any open review filings for this policy.
	for _, f := range e.filings {
		if f.TenantID == tenantID && f.Kind == FilingCSSAReview &&
			f.Period == policyID && f.Status != StatusFiled {
			f.Status = StatusFiled
			f.FiledAt = &at
			persist.Save(e.sink, kindFiling, tenantID, f.ID, *f)
		}
	}
	cp := *p
	due := p.ReviewDue()
	e.mu.Unlock()
	persist.Save(e.sink, kindCSSA, tenantID, policyID, cp)
	next := e.Schedule(tenantID, FilingCSSAReview, policyID, due)
	return cp, next, nil
}

// CSSABreaches returns a compliance breach for every tenant policy whose
// annual review is overdue at `now`. Each returned breach should be
// mirrored into the audit chain by the caller (AuditActionCSSAReviewOverdue).
func (e *Engine) CSSABreaches(tenantID string, now time.Time) []CSSABreach {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []CSSABreach
	for _, p := range e.cssa {
		if p.TenantID != tenantID {
			continue
		}
		if due := p.ReviewDue(); now.After(due) {
			out = append(out, CSSABreach{
				Rule:     RuleCSSAReviewOverdue,
				PolicyID: p.ID,
				Detail: fmt.Sprintf("tenant %s: CSSA %s policy with %s overdue annual review (due %s, board approved %s)",
					p.TenantID, p.Category, p.Counterparty,
					due.Format("2006-01-02"), p.BoardApprovedAt.Format("2006-01-02")),
				Due: due,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PolicyID < out[j].PolicyID })
	return out
}

// CSSAPolicies lists a tenant's CSSA policies in stable ID order.
func (e *Engine) CSSAPolicies(tenantID string) []CSSAPolicy {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []CSSAPolicy
	for _, p := range e.cssa {
		if p.TenantID == tenantID {
			out = append(out, *p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
