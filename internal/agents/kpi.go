// kpi.go implements the PenCom Accredited Pension Agent (APA) fee
// circular (September 2025) on top of the flat origination commission:
// agent remuneration is KPI-conditioned and carries an annuitized
// performance bonus of up to 40% of the management-based fees earned on
// the contributions the agent mobilised.
//
// Measurement period: the trailing calendar quarter ("YYYY-Qn"). Three
// KPIs are measured per agent per period:
//
//   - Enrolment count: new micro-pension RSAs the agent opened in the
//     period (the informal-sector mobilisation KPI).
//   - Regular-contribution rate: share of the agent's mobilised members
//     (RSAs enrolled up to the end of the period) who made at least one
//     contribution in the period. Rounded DOWN (fail-closed against the
//     agent's claim).
//   - Contingency-withdrawal rate: share of the mobilised base that took
//     a contingency (pre-retirement) withdrawal in the period. Lower is
//     better — the circular treats persistent contingency withdrawals as
//     evidence of missold mobilisation. Rounded UP (fail-closed against
//     the gate), mirroring the WAM ceiling convention in
//     internal/investment/seclend.go.
//
// The enrolment and regular-contribution KPIs set the fee multiplier band
// applied to the agent's base commission rate for the period and the
// performance-bonus percentage of management-based fees:
//
//	Band A (stretch):  >= 100 enrolments, contribution rate >= 70%
//	                    -> 1.25x fee, 40% bonus
//	Band B (standard): >=  25 enrolments, contribution rate >= 40%
//	                    -> 1.00x fee, 20% bonus
//	Band C (floor):    otherwise -> 0.50x fee, no bonus
//
// The contingency-withdrawal rate is a GATE/PENALTY on top of the band
// (lower is better — persistent contingency withdrawals are evidence of
// missold mobilisation):
//
//	rate <= 10%: no penalty (full band bonus)
//	rate >  10%: bonus forfeited for the period (fee multiplier kept)
//	rate >  20%: bonus forfeited AND the fee multiplier is forced to the
//	             0.50x floor regardless of band — volume bought with
//	             early-leaver money is exactly what the circular prices out
//
// The bonus is computed by fees.APABonusAccrual (hard-capped at the
// circular's 40% of management-based fees) and is appended to the WORM
// commission ledger as a NEW entry (KindPerformanceBonus) annexed to the
// period — never a mutation of an existing entry. One assessment per
// (agent, period) is enforced so the bonus can never be paid twice.
//
// DURABILITY NOTE: like the rest of this engine, KPI state rehydrates via
// Load* methods (rehydrate.go) from the innovate store; see
// LoadActivity / LoadKPIAssessment for the boot contract.
package agents

import (
	"errors"
	"fmt"
	"time"

	"github.com/munisp/pfaengine/internal/fees"
	"github.com/munisp/pfaengine/internal/money"
)

var (
	// ErrNotMobilised is returned when KPI activity references an RSA the
	// agent did not enrol (activity must attach to the agent's book).
	ErrNotMobilised = errors.New("agents: RSA was not mobilised by this agent")
	// ErrBadPeriod is returned for an unparseable KPI measurement period.
	ErrBadPeriod = errors.New("agents: KPI period must be a calendar quarter (YYYY-Qn)")
	// ErrKPIAssessed is returned when the (agent, period) pair already has
	// an assessment — the WORM ledger never pays a period's bonus twice.
	ErrKPIAssessed = errors.New("agents: KPI already assessed for this agent and period")
)

// KPI band thresholds (quarterly measurement).
const (
	BandAEnrolments          = 100  // stretch: new RSAs in the quarter
	BandAContributionRateBps = 7000 // >= 70% of mobilised members contributing
	BandBEnrolments          = 25   // standard
	BandBContributionRateBps = 4000 // >= 40%
)

// Withdrawal gate thresholds (contingency-withdrawal rate, bps of the
// mobilised base, rounded UP — fail-closed).
const (
	// BonusGateWithdrawalRateBps: above this the period's performance
	// bonus is forfeited.
	BonusGateWithdrawalRateBps = 1000 // 10%
	// HardGateWithdrawalRateBps: above this the fee multiplier is also
	// forced to the 0.50x floor.
	HardGateWithdrawalRateBps = 2000 // 20%
)

// Fee multipliers (per-ten-thousand scale: 10000 = 1.0x).
const (
	MultiplierBandA int64 = 12500 // 1.25x
	MultiplierBandB int64 = 10000 // 1.00x
	MultiplierBandC int64 = 5000  // 0.50x
)

// Performance-bonus percentage of management-based fees per band. Band A
// is exactly the circular's 40% maximum (fees.MaxAPABonusPct).
const (
	BonusPctBandA int64 = fees.MaxAPABonusPct // 40%
	BonusPctBandB int64 = 20
	BonusPctBandC int64 = 0
)

// KPI bands.
const (
	BandA = "A"
	BandB = "B"
	BandC = "C"
)

// ActivityKind classifies KPI activity-log entries.
type ActivityKind string

const (
	// ActivityContribution is one contribution received on an
	// agent-mobilised RSA (feeds the regular-contribution rate and the
	// mobilised-contribution base the bonus is computed on).
	ActivityContribution ActivityKind = "CONTRIBUTION"
	// ActivityContingencyWithdrawal is one contingency (pre-retirement)
	// withdrawal on an agent-mobilised RSA.
	ActivityContingencyWithdrawal ActivityKind = "CONTINGENCY_WITHDRAWAL"
)

// Activity is one append-only KPI activity-log entry.
type Activity struct {
	ID       string       `json:"id"`
	TenantID string       `json:"tenant_id"`
	AgentID  string       `json:"agent_id"`
	RSAID    string       `json:"rsa_id"`
	Kind     ActivityKind `json:"kind"`
	Amount   money.Kobo   `json:"amount_kobo"` // contribution amount (0 for withdrawals)
	At       time.Time    `json:"at"`
	// Ref is the caller-supplied idempotency key (Wave 10 durability;
	// agent_activity.ref). Empty means no idempotency guarantee.
	Ref string `json:"ref,omitempty"`
	// BundleCode / BundlePremiumKobo carry the Wave 13 (C5) APA
	// insurance-bundle attachment: the partner product code (e.g. the
	// Awabah health/accident/life bundle sold alongside the pension
	// enrolment) and the premium share of this activity in kobo. Empty
	// code = no bundle (additive; pre-Wave-13 rows carry zero values).
	// Durable via ref-encoded metadata in agent_activity.ref — see
	// internal/store/agent_repo.go (no schema change).
	BundleCode        string     `json:"bundle_code,omitempty"`
	BundlePremiumKobo money.Kobo `json:"bundle_premium_kobo,omitempty"`
}

// KPIObservation is the measured KPI picture of one agent for one period.
type KPIObservation struct {
	Enrolments          int        `json:"enrolments"`            // new RSAs opened in the period
	EligibleBase        int        `json:"eligible_base"`         // RSAs mobilised up to period end
	Contributors        int        `json:"contributors"`          // distinct base RSAs contributing in period
	Withdrawals         int        `json:"withdrawals"`           // contingency withdrawals in period
	ContributionRateBps int64      `json:"contribution_rate_bps"` // rounded down
	WithdrawalRateBps   int64      `json:"withdrawal_rate_bps"`   // rounded up (fail-closed)
	MobilisedKobo       money.Kobo `json:"mobilised_kobo"`        // contributions in period
}

// Band returns the KPI band for an observation from the enrolment and
// regular-contribution ladder. The contingency-withdrawal rate is NOT a
// band input — it is a gate/penalty applied by EffectiveMultiplierBps and
// EffectiveBonusPct.
func (o KPIObservation) Band() string {
	switch {
	case o.Enrolments >= BandAEnrolments &&
		o.ContributionRateBps >= BandAContributionRateBps:
		return BandA
	case o.Enrolments >= BandBEnrolments &&
		o.ContributionRateBps >= BandBContributionRateBps:
		return BandB
	default:
		return BandC
	}
}

// BonusGated reports whether the contingency-withdrawal rate forfeits the
// period's performance bonus (> 10%).
func (o KPIObservation) BonusGated() bool {
	return o.WithdrawalRateBps > BonusGateWithdrawalRateBps
}

// HardGated reports whether the contingency-withdrawal rate forces the
// fee multiplier to the 0.50x floor (> 20%).
func (o KPIObservation) HardGated() bool {
	return o.WithdrawalRateBps > HardGateWithdrawalRateBps
}

// EffectiveMultiplierBps returns the fee multiplier after the withdrawal
// penalty: the band multiplier, or the 0.50x floor when hard-gated.
func (o KPIObservation) EffectiveMultiplierBps() int64 {
	if o.HardGated() {
		return MultiplierBandC
	}
	return bandMultiplier(o.Band())
}

// EffectiveBonusPct returns the performance-bonus percentage of
// management-based fees after the withdrawal gate: the band percentage,
// or zero when the rate exceeds the 10% bonus gate.
func (o KPIObservation) EffectiveBonusPct() int64 {
	if o.BonusGated() {
		return 0
	}
	return bandBonusPct(o.Band())
}

// MultiplierBps returns the fee multiplier for the band (1.25x / 1.0x /
// 0.5x on the per-ten-thousand scale).
func bandMultiplier(band string) int64 {
	switch band {
	case BandA:
		return MultiplierBandA
	case BandB:
		return MultiplierBandB
	default:
		return MultiplierBandC
	}
}

// bandBonusPct returns the performance-bonus percentage of
// management-based fees for the band.
func bandBonusPct(band string) int64 {
	switch band {
	case BandA:
		return BonusPctBandA
	case BandB:
		return BonusPctBandB
	default:
		return BonusPctBandC
	}
}

// KPIAssessment is the persisted result of assessing one agent for one
// period: the observation, the band it landed in, the fee multiplier, and
// the annuitized performance bonus (capped at 40% of management-based
// fees by fees.APABonusAccrual).
type KPIAssessment struct {
	ID                 string         `json:"id"`
	TenantID           string         `json:"tenant_id"`
	AgentID            string         `json:"agent_id"`
	Period             string         `json:"period"` // YYYY-Qn
	Observation        KPIObservation `json:"observation"`
	Band               string         `json:"band"`
	MultiplierBps      int64          `json:"multiplier_bps"` // after withdrawal penalty
	BonusGated         bool           `json:"bonus_gated,omitempty"`
	HardGated          bool           `json:"hard_gated,omitempty"`
	ManagementFeesKobo money.Kobo     `json:"management_fees_kobo"`
	BonusPct           int64          `json:"bonus_pct"`
	BonusKobo          money.Kobo     `json:"bonus_kobo"`
	BonusCommissionID  string         `json:"bonus_commission_id,omitempty"`
	AssessedAt         time.Time      `json:"assessed_at"`
	// BundleMix (Wave 13, C5) reports the insurance-bundle mix attached to
	// the agent's activities in the measurement period:
	// {partner product code: {count, premium_kobo}}. Additive and derived —
	// recomputed from the activity log at assessment time (and by
	// store.AgentRepo.LoadAssessments on durable reads), never stored in a
	// dedicated column.
	BundleMix map[string]BundleStat `json:"bundle_mix,omitempty"`
}

// quarterWindow parses "YYYY-Qn" into the half-open window [start, end).
func quarterWindow(period string) (start, end time.Time, err error) {
	var y, q int
	if n, perr := fmt.Sscanf(period, "%d-Q%d", &y, &q); perr != nil || n != 2 ||
		y < 2000 || y > 9999 || q < 1 || q > 4 || len(period) != 7 {
		return time.Time{}, time.Time{}, ErrBadPeriod
	}
	start = time.Date(y, time.Month((q-1)*3+1), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 3, 0), nil
}

// RecordContribution logs one contribution on an agent-mobilised RSA.
// The RSA must have been enrolled by this agent — KPI activity attaches
// to the agent's own book, so a contribution on another agent's (or a
// payroll-originated) RSA cannot inflate this agent's KPIs.
func (e *Engine) RecordContribution(tenantID, agentID, rsaID string, amount money.Kobo, at time.Time) (Activity, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.agents[tenantID+"|"+agentID]; !ok {
		return Activity{}, ErrNoAgent
	}
	if amount <= 0 {
		return Activity{}, ErrBadAmount
	}
	if !e.mobilisedLocked(tenantID, agentID, rsaID) {
		return Activity{}, ErrNotMobilised
	}
	e.seq++
	a := Activity{ID: fmt.Sprintf("aga-%06d", e.seq), TenantID: tenantID, AgentID: agentID,
		RSAID: rsaID, Kind: ActivityContribution, Amount: amount, At: at}
	e.activities = append(e.activities, a)
	return a, nil
}

// RecordContingencyWithdrawal logs one contingency (pre-retirement)
// withdrawal on an agent-mobilised RSA (the circular's lower-is-better
// KPI). Same book-integrity rule as RecordContribution.
func (e *Engine) RecordContingencyWithdrawal(tenantID, agentID, rsaID string, at time.Time) (Activity, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.agents[tenantID+"|"+agentID]; !ok {
		return Activity{}, ErrNoAgent
	}
	if !e.mobilisedLocked(tenantID, agentID, rsaID) {
		return Activity{}, ErrNotMobilised
	}
	e.seq++
	a := Activity{ID: fmt.Sprintf("aga-%06d", e.seq), TenantID: tenantID, AgentID: agentID,
		RSAID: rsaID, Kind: ActivityContingencyWithdrawal, At: at}
	e.activities = append(e.activities, a)
	return a, nil
}

// mobilisedLocked reports whether the agent enrolled rsaID.
func (e *Engine) mobilisedLocked(tenantID, agentID, rsaID string) bool {
	for _, en := range e.enrolments {
		if en.TenantID == tenantID && en.AgentID == agentID && en.RSAID == rsaID {
			return true
		}
	}
	return false
}

// MeasureKPI computes the KPI observation for one agent over the
// (quarterly) measurement period.
func (e *Engine) MeasureKPI(tenantID, agentID, period string) (KPIObservation, error) {
	start, end, err := quarterWindow(period)
	if err != nil {
		return KPIObservation{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.agents[tenantID+"|"+agentID]; !ok {
		return KPIObservation{}, ErrNoAgent
	}
	var o KPIObservation
	base := map[string]bool{}
	for _, en := range e.enrolments {
		if en.TenantID != tenantID || en.AgentID != agentID {
			continue
		}
		if en.At.Before(end) {
			base[en.RSAID] = true
		}
		if !en.At.Before(start) && en.At.Before(end) {
			o.Enrolments++
		}
	}
	o.EligibleBase = len(base)
	contributors := map[string]bool{}
	for _, a := range e.activities {
		if a.TenantID != tenantID || a.AgentID != agentID ||
			a.At.Before(start) || !a.At.Before(end) {
			continue
		}
		switch a.Kind {
		case ActivityContribution:
			if base[a.RSAID] && !contributors[a.RSAID] {
				contributors[a.RSAID] = true
			}
			o.MobilisedKobo += a.Amount
		case ActivityContingencyWithdrawal:
			o.Withdrawals++
		}
	}
	o.Contributors = len(contributors)
	if o.EligibleBase > 0 {
		b := int64(o.EligibleBase)
		// Contribution rate rounds DOWN (fail-closed against the claim);
		// withdrawal rate rounds UP (fail-closed against the gate).
		o.ContributionRateBps = int64(o.Contributors) * 10000 / b
		o.WithdrawalRateBps = (int64(o.Withdrawals)*10000 + b - 1) / b
	}
	return o, nil
}

// AssessKPI measures the agent's KPIs for the period, assigns the band,
// and — when the band earns one — accrues the annuitized performance
// bonus as a NEW WORM commission entry (KindPerformanceBonus) annexed to
// the period. managementFees is the total management-based fee accrued on
// the agent's mobilised contributions over the period (daily accruals via
// fees.AccrueDaily / fees.APAManagementFeesDaily); the bonus is
// fees.APABonusAccrual(managementFees, bandPct), hard-capped at 40%.
//
// One assessment per (agent, period): a repeat call returns the existing
// assessment with ErrKPIAssessed so a period's bonus can never be paid
// twice.
func (e *Engine) AssessKPI(tenantID, agentID, period string, managementFees money.Kobo, at time.Time) (KPIAssessment, error) {
	if managementFees < 0 {
		return KPIAssessment{}, ErrBadAmount
	}
	o, err := e.MeasureKPI(tenantID, agentID, period)
	if err != nil {
		return KPIAssessment{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	key := tenantID + "|" + agentID + "|" + period
	if ex, ok := e.assessments[key]; ok {
		return *ex, ErrKPIAssessed
	}
	pct := o.EffectiveBonusPct()
	bonus := fees.APABonusAccrual(managementFees, pct)
	e.seq++
	a := &KPIAssessment{
		ID: fmt.Sprintf("agk-%06d", e.seq), TenantID: tenantID, AgentID: agentID,
		Period: period, Observation: o, Band: o.Band(),
		MultiplierBps: o.EffectiveMultiplierBps(),
		BonusGated:    o.BonusGated(), HardGated: o.HardGated(),
		ManagementFeesKobo: managementFees, BonusPct: pct, BonusKobo: bonus,
		AssessedAt: at,
	}
	// Wave 13 (C5): attach the period's insurance-bundle mix (derived from
	// the activity log — the same window MeasureKPI measured).
	if start, end, werr := quarterWindow(period); werr == nil {
		a.BundleMix = e.bundleMixLocked(tenantID, agentID, start, end)
	}
	if bonus > 0 {
		e.seq++
		c := Commission{ID: fmt.Sprintf("agc-%06d", e.seq), TenantID: tenantID, AgentID: agentID,
			Kind: KindPerformanceBonus, Contribution: o.MobilisedKobo,
			Amount: bonus, Period: period, At: at}
		e.commissions = append(e.commissions, c)
		a.BonusCommissionID = c.ID
	}
	e.assessments[key] = a
	return *a, nil
}

// Assessment returns the stored KPI assessment for an agent and period.
func (e *Engine) Assessment(tenantID, agentID, period string) (KPIAssessment, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, ok := e.assessments[tenantID+"|"+agentID+"|"+period]
	if !ok {
		return KPIAssessment{}, false
	}
	return *a, true
}

// Assessments lists a tenant's KPI assessments, oldest first.
func (e *Engine) Assessments(tenantID string) []KPIAssessment {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []KPIAssessment
	for _, a := range e.assessments {
		if a.TenantID == tenantID {
			out = append(out, *a)
		}
	}
	return out
}

// BonusTotal sums an agent's WORM performance-bonus entries.
func (e *Engine) BonusTotal(tenantID, agentID string) money.Kobo {
	e.mu.Lock()
	defer e.mu.Unlock()
	var total money.Kobo
	for _, c := range e.commissions {
		if c.TenantID == tenantID && c.AgentID == agentID && c.Kind == KindPerformanceBonus {
			total += c.Amount
		}
	}
	return total
}
