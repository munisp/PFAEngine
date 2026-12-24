// seclend.go implements the PenCom securities-lending & repo circular
// (September 2025) controls on top of the s.9 borrowing exception
// (Transaction.Repo / Transaction.SecLending):
//
//	(a) Board-approved Securities Lending & Repo Policy: submission to
//	    PenCom within 90 days of board approval + annual review tracking
//	    (Policy / PolicyBreaches); overdue deadlines surface as compliance
//	    Breach records that the audit chain (NFR-05) captures.
//	(b) Repos are restricted to designated highly liquid government
//	    securities (SecurityAllowlist / ValidateRepo).
//	(c) Cash-collateral reinvestment: every instrument matures in <= 90
//	    days AND the portfolio weighted-average maturity (WAM) is <= 60
//	    days, computed with integer day math that rounds UP (fail-closed).
//	(d) Government-securities trades only with registered PDMMs /
//	    authorised dealers (PDMMRegistry), plus daily mark-to-market
//	    confirmation and rate-reasonability checks (Monitor / AssessMTM).
//	(e) On an MTM breach the PFA refunds the affected RSA >= 300% of the
//	    price differential; the engine emits a RefundInstruction record —
//	    it NEVER posts to the ledger itself (wiring point documented on
//	    RefundInstruction).
//
// All money is integer kobo, all rates basis points (DA-03).
package investment

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// Compliance rule identifiers added by the Sep-2025 circular.
const (
	RulePolicySubmissionOverdue = "SECLEND_POLICY_SUBMISSION_OVERDUE"
	RulePolicyReviewOverdue     = "SECLEND_POLICY_REVIEW_OVERDUE"
	RuleRepoIneligibleSecurity  = "REPO_INELIGIBLE_SECURITY"
	RuleNonPDMMCounterparty     = "NON_PDMM_COUNTERPARTY"
	RuleReinvestmentMaturity    = "REINVESTMENT_MATURITY_OVER_90D"
	RuleReinvestmentWAM         = "REINVESTMENT_WAM_OVER_60D"
	RuleMTMBreach               = "MTM_RATE_BREACH"
)

// ---------- (a) Board-approved policy tracker ----------

// PolicySubmissionWindowDays is the circular's deadline for submitting the
// board-approved Securities Lending & Repo Policy to PenCom.
const PolicySubmissionWindowDays = 90

// PolicyReviewPeriodYears is the annual review cadence for the policy.
const PolicyReviewPeriodYears = 1

// Policy tracks the board-approved Securities Lending & Repo Policy: the
// PenCom submission deadline (approval + 90 days) and the annual review
// cadence. The zero value is meaningless; build with NewPolicy.
type Policy struct {
	TenantID        string     `json:"tenant_id"`
	BoardApprovedAt time.Time  `json:"board_approved_at"`
	SubmittedAt     *time.Time `json:"submitted_at,omitempty"`
	LastReviewAt    *time.Time `json:"last_review_at,omitempty"`
}

// NewPolicy records board approval of the Securities Lending & Repo Policy.
func NewPolicy(tenantID string, boardApprovedAt time.Time) Policy {
	return Policy{TenantID: tenantID, BoardApprovedAt: boardApprovedAt}
}

// SubmissionDue is the PenCom submission deadline (approval + 90 days).
func (p Policy) SubmissionDue() time.Time {
	return p.BoardApprovedAt.AddDate(0, 0, PolicySubmissionWindowDays)
}

// ReviewDue is the next annual review deadline: one year after the last
// review, or one year after board approval when never reviewed.
func (p Policy) ReviewDue() time.Time {
	base := p.BoardApprovedAt
	if p.LastReviewAt != nil {
		base = *p.LastReviewAt
	}
	return base.AddDate(PolicyReviewPeriodYears, 0, 0)
}

// RecordSubmission marks the policy submitted to PenCom.
func (p *Policy) RecordSubmission(at time.Time) { p.SubmittedAt = &at }

// RecordReview marks the annual board review completed.
func (p *Policy) RecordReview(at time.Time) { p.LastReviewAt = &at }

// PolicyBreaches returns the compliance flags for overdue obligations:
// submission outstanding past the 90-day deadline (or submitted late), and
// annual review overdue. The audit sink persists every Breach the caller
// emits (NFR-05 / NFR-21).
func (p Policy) PolicyBreaches(now time.Time) []Breach {
	var out []Breach
	due := p.SubmissionDue()
	switch {
	case p.SubmittedAt == nil && now.After(due):
		out = append(out, Breach{Rule: RulePolicySubmissionOverdue,
			Detail: fmt.Sprintf("tenant %s: securities lending & repo policy unsubmitted past %s (board approved %s)",
				p.TenantID, due.Format("2006-01-02"), p.BoardApprovedAt.Format("2006-01-02"))})
	case p.SubmittedAt != nil && p.SubmittedAt.After(due):
		out = append(out, Breach{Rule: RulePolicySubmissionOverdue,
			Detail: fmt.Sprintf("tenant %s: policy submitted late (%s; due %s)",
				p.TenantID, p.SubmittedAt.Format("2006-01-02"), due.Format("2006-01-02"))})
	}
	if rd := p.ReviewDue(); now.After(rd) {
		out = append(out, Breach{Rule: RulePolicyReviewOverdue,
			Detail: fmt.Sprintf("tenant %s: annual policy review overdue (due %s)", p.TenantID, rd.Format("2006-01-02"))})
	}
	return out
}

// ---------- (b) Repo eligibility: liquid government securities only ----------

var ErrRepoIneligibleSecurity = errors.New("investment: repo security is not a designated liquid government security")

// SecurityAllowlist is the registry of designated highly liquid government
// securities (by instrument ID / ISIN) eligible as repo collateral. Ops
// maintains the list from the circular's designation; nothing outside the
// list may underlie a repo.
type SecurityAllowlist struct {
	mu  sync.RWMutex
	set map[string]bool
}

// NewSecurityAllowlist builds an allowlist from the designated instruments.
func NewSecurityAllowlist(ids ...string) *SecurityAllowlist {
	a := &SecurityAllowlist{set: map[string]bool{}}
	a.Allow(ids...)
	return a
}

// Allow designates instruments as repo-eligible.
func (a *SecurityAllowlist) Allow(ids ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, id := range ids {
		if id != "" {
			a.set[id] = true
		}
	}
}

// Revoke removes an instrument (e.g. an illiquid issue being designated).
func (a *SecurityAllowlist) Revoke(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.set, id)
}

// Allows reports whether the instrument is designated repo-eligible.
func (a *SecurityAllowlist) Allows(id string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.set[id]
}

// ValidateRepo enforces circular rule (b): a repo may only be written
// against a designated liquid government security.
func ValidateRepo(securityID string, a *SecurityAllowlist) error {
	if a == nil || !a.Allows(securityID) {
		return fmt.Errorf("%w (security %s)", ErrRepoIneligibleSecurity, securityID)
	}
	return nil
}

// ---------- (c) Cash-collateral reinvestment limits ----------

const (
	// MaxReinvestmentMaturityDays caps each reinvestment instrument's
	// maturity at 90 days.
	MaxReinvestmentMaturityDays = 90
	// MaxReinvestmentWAMDays caps the reinvestment portfolio's weighted
	// average maturity at 60 days.
	MaxReinvestmentWAMDays = 60
)

var (
	ErrReinvestmentMaturity = errors.New("investment: cash-collateral reinvestment instrument exceeds 90-day maturity")
	ErrReinvestmentWAM      = errors.New("investment: cash-collateral reinvestment WAM exceeds 60 days")
)

// Reinvestment is one instrument bought with repo / sec-lending cash
// collateral. MaturityDays is the whole days from purchase to maturity.
type Reinvestment struct {
	InstrumentID string     `json:"instrument_id"`
	Value        money.Kobo `json:"value_kobo"`
	MaturityDays int        `json:"maturity_days"`
}

// WAMDays computes the portfolio weighted-average maturity in whole days.
// It rounds UP (ceiling): a true WAM of 60.4 days is reported as 61, so a
// fractional WAM can never be rounded down into compliance (fail-closed).
// Non-positive positions are ignored; an empty portfolio has WAM 0.
func WAMDays(positions []Reinvestment) int64 {
	var total, weighted int64
	for _, p := range positions {
		if p.Value <= 0 || p.MaturityDays < 0 {
			continue
		}
		v := int64(p.Value)
		total += v
		weighted += v * int64(p.MaturityDays)
	}
	if total <= 0 {
		return 0
	}
	return (weighted + total - 1) / total // ceiling division
}

// ValidateReinvestment enforces circular rule (c): every instrument must
// mature within 90 days and the portfolio WAM must be <= 60 days.
func ValidateReinvestment(positions []Reinvestment) error {
	for _, p := range positions {
		if p.Value <= 0 {
			continue
		}
		if p.MaturityDays > MaxReinvestmentMaturityDays {
			return fmt.Errorf("%w (instrument %s matures in %d days)",
				ErrReinvestmentMaturity, p.InstrumentID, p.MaturityDays)
		}
	}
	if wam := WAMDays(positions); wam > MaxReinvestmentWAMDays {
		return fmt.Errorf("%w (wam %d days)", ErrReinvestmentWAM, wam)
	}
	return nil
}

// ---------- (d) PDMM counterparty registry ----------

var ErrNonPDMMCounterparty = errors.New("investment: counterparty is not a registered PDMM / authorised dealer")

// PDMMRegistry is the registry of Primary Dealer Market Makers and other
// authorised dealers. Government-securities trades (including repos) may
// only be executed with registered counterparties.
type PDMMRegistry struct {
	mu  sync.RWMutex
	set map[string]bool
}

// NewPDMMRegistry builds a registry from the registered PDMM IDs.
func NewPDMMRegistry(ids ...string) *PDMMRegistry {
	r := &PDMMRegistry{set: map[string]bool{}}
	r.Register(ids...)
	return r
}

// Register adds PDMMs / authorised dealers.
func (r *PDMMRegistry) Register(ids ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		if id != "" {
			r.set[id] = true
		}
	}
}

// Deregister removes a counterparty (licence withdrawn).
func (r *PDMMRegistry) Deregister(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.set, id)
}

// IsPDMM reports whether the counterparty is registered.
func (r *PDMMRegistry) IsPDMM(id string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.set[id]
}

// ValidateCounterparty enforces circular rule (d): government-securities
// trades only with registered PDMMs / authorised dealers.
func (r *PDMMRegistry) ValidateCounterparty(id string) error {
	if r == nil || !r.IsPDMM(id) {
		return fmt.Errorf("%w (counterparty %s)", ErrNonPDMMCounterparty, id)
	}
	return nil
}

// ---------- (d)+(e) Daily MTM confirmation, rate reasonability, refund ----------

// RefundMultiplePct is the circular rule (e) minimum compensation: the PFA
// refunds the affected RSA at least 300% of the price differential.
const RefundMultiplePct = 300

// MTMConfirmation is the daily mark-to-market confirmation for one repo /
// sec-lending agreement: the price and rate the fund transacted at versus
// the independent daily mark, plus the rate-reasonability inputs.
// ConfirmationID is the caller-supplied idempotency key (Wave 9 refund
// wiring): when set, Monitor.Record treats a repeated submission of the
// same ID as an idempotent replay (returning the original outcome without
// appending a duplicate), and the refund instruction it emits carries the
// deterministic ID "rfnd-<ConfirmationID>" so the ledger posting layer
// keys its idempotency reference on it (seclend-refund:{tenant}|{id}).
type MTMConfirmation struct {
	ConfirmationID string     `json:"confirmation_id,omitempty"`
	AgreementID    string     `json:"agreement_id"`
	RSAID          string     `json:"rsa_id"` // affected RSA (empty = fund-level)
	Counterparty   string     `json:"counterparty"`
	TradePrice     money.Kobo `json:"trade_price_kobo"`  // price the fund dealt at
	MarketPrice    money.Kobo `json:"market_price_kobo"` // independent daily mark
	TradeRateBps   int64      `json:"trade_rate_bps"`
	MarketRateBps  int64      `json:"market_rate_bps"`
	ConfirmedAt    time.Time  `json:"confirmed_at"`
}

// PriceDifferential is the amount the fund was disadvantaged: the positive
// gap between the independent mark and the dealt price (max(0, mark-deal)).
func (c MTMConfirmation) PriceDifferential() money.Kobo {
	if d := c.MarketPrice - c.TradePrice; d > 0 {
		return d
	}
	return 0
}

// RateDeviationBps is the absolute rate gap between deal and market (bps).
func (c MTMConfirmation) RateDeviationBps() int64 {
	d := c.TradeRateBps - c.MarketRateBps
	if d < 0 {
		return -d
	}
	return d
}

// RefundInstruction is the circular rule (e) compensation record emitted on
// an MTM breach: the PFA must refund the affected RSA at least 300% of the
// price differential. The engine NEVER posts to the ledger itself; the
// record is handed to the caller.
//
// WIRING POINT (for service layer): cmd/investment-svc (or the route that
// calls Monitor.Record) must forward non-nil refund instructions to
// internal/ledger as a PFA-payable → RSA credit double-entry, and mirror
// the record into the audit chain (NFR-05). The engine stays ledger-free.
type RefundInstruction struct {
	ID               string     `json:"id"`
	TenantID         string     `json:"tenant_id"`
	AgreementID      string     `json:"agreement_id"`
	RSAID            string     `json:"rsa_id"`
	Differential     money.Kobo `json:"differential_kobo"`
	RefundPct        int64      `json:"refund_pct"` // RefundMultiplePct
	Amount           money.Kobo `json:"amount_kobo"`
	RateDeviationBps int64      `json:"rate_deviation_bps"`
	Reason           string     `json:"reason"`
	CreatedAt        time.Time  `json:"created_at"`
}

// AssessMTM evaluates one daily confirmation against the price and rate
// tolerances (bps). It returns the refund instruction and true when the
// confirmation breaches either tolerance; the instruction amount is
// max(0, differential) x 300% (exact integer kobo: 300/100 = x3). A pure
// rate breach with no price differential still yields an instruction with
// a zero amount so the breach is never silent.
func AssessMTM(tenantID, instructionID string, c MTMConfirmation, priceTolBps, rateTolBps int64) (RefundInstruction, bool) {
	diff := c.PriceDifferential()
	dev := c.RateDeviationBps()
	priceBreach := diff > money.MulKobo(c.MarketPrice, priceTolBps, 10000)
	rateBreach := dev > rateTolBps
	if !priceBreach && !rateBreach {
		return RefundInstruction{}, false
	}
	ri := RefundInstruction{
		ID:               instructionID,
		TenantID:         tenantID,
		AgreementID:      c.AgreementID,
		RSAID:            c.RSAID,
		Differential:     diff,
		RefundPct:        RefundMultiplePct,
		Amount:           money.MulKobo(diff, RefundMultiplePct, 100),
		RateDeviationBps: dev,
		CreatedAt:        c.ConfirmedAt,
	}
	switch {
	case priceBreach && rateBreach:
		ri.Reason = fmt.Sprintf("price differential %s and rate deviation %d bps both breach tolerance",
			diff.Naira(), dev)
	case priceBreach:
		ri.Reason = fmt.Sprintf("price differential %s exceeds %d bps of mark", diff.Naira(), priceTolBps)
	default:
		ri.Reason = fmt.Sprintf("rate deviation %d bps exceeds %d bps tolerance", dev, rateTolBps)
	}
	return ri, true
}

// Monitor records daily MTM confirmations and assesses each one against
// the configured price/rate tolerances, emitting a RefundInstruction on
// every breach (circular rules (d) and (e)). It is in-memory; callers
// persist the emitted records (audit chain) and post refunds (ledger).
type Monitor struct {
	mu            sync.Mutex
	priceTolBps   int64
	rateTolBps    int64
	seq           int
	confirmations []MTMConfirmation
	refunds       []RefundInstruction
	// seen maps a caller-supplied ConfirmationID to the refund outcome
	// index (into refunds), or -1 when the confirmation did not breach.
	// It powers idempotent replay of daily job re-submissions (Wave 9).
	seen map[string]int
}

// NewMonitor builds a Monitor with the price and rate tolerances (bps).
func NewMonitor(priceTolBps, rateTolBps int64) *Monitor {
	return &Monitor{priceTolBps: priceTolBps, rateTolBps: rateTolBps, seen: map[string]int{}}
}

// Record stores the daily confirmation and assesses it. On breach it
// appends a RefundInstruction and returns it with breached=true. The
// refund is NOT posted to any ledger — see RefundInstruction for the
// wiring point.
//
// Idempotency (Wave 9 refund wiring): a confirmation carrying a
// ConfirmationID is deduplicated — a replay returns the ORIGINAL outcome
// (the same RefundInstruction, or breached=false) without appending
// duplicates, so a re-run of the daily job never double-emits. Breach
// instruction IDs are "rfnd-<ConfirmationID>" when the caller keys the
// confirmation, else sequential rfnd-000001….
func (m *Monitor) Record(tenantID string, c MTMConfirmation) (ri RefundInstruction, breached bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c.ConfirmationID != "" {
		if idx, ok := m.seen[c.ConfirmationID]; ok {
			if idx < 0 {
				return RefundInstruction{}, false
			}
			return m.refunds[idx], true // idempotent replay
		}
	}
	id := fmt.Sprintf("rfnd-%06d", m.seq+1)
	if c.ConfirmationID != "" {
		id = "rfnd-" + c.ConfirmationID
	}
	m.confirmations = append(m.confirmations, c)
	ri, breached = AssessMTM(tenantID, id, c, m.priceTolBps, m.rateTolBps)
	if c.ConfirmationID != "" {
		m.seen[c.ConfirmationID] = -1
	}
	if breached {
		m.seq++
		m.refunds = append(m.refunds, ri)
		if c.ConfirmationID != "" {
			m.seen[c.ConfirmationID] = len(m.refunds) - 1
		}
	}
	return ri, breached
}

// Confirmations returns every recorded daily MTM confirmation.
func (m *Monitor) Confirmations() []MTMConfirmation {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]MTMConfirmation(nil), m.confirmations...)
}

// Refunds returns every refund instruction emitted for breached
// confirmations, oldest first.
func (m *Monitor) Refunds() []RefundInstruction {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]RefundInstruction(nil), m.refunds...)
}
