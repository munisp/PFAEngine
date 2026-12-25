package accrued

// factors.go — the ASSUMED-MODEL actuarial present-value computation.
// Deterministic, all-integer (no floats, DA-03), and exactly reproducible
// from a run's stored params. Every result requires actuary sign-off
// (actuarial_review_required=true at the API layer).
//
// MODEL
//
// For each member, with
//
//	s      terminal annual salary at the transition date (kobo)
//	a      accrual rate per service year (accrual_rate_mille / 1000)
//	y      pre-CPS service years (service_years_mille / 1000, completed
//	         months hire→transition ×1000/12, truncated)
//	T      deferral years = max(0, retirement_age − age at transition)
//	         (completed years dob→transition)
//	H      payout horizon = life_expectancy_years − retirement_age (≥ 1)
//	e, d   salary escalation / discount rates (bps)
//
// the annual pension at retirement is
//
//	B = s × a × y          (MulKobo, round half away from zero)
//
// and the accrued right at the transition date is
//
//	accrued = B × F_esc(T) × F_ann(H, n) × F_disc(T)
//
// with the three integer factors (internally ×1e6, stored ×1000):
//
//	F_esc(T)     = (1+e)^T          — escalate the pension base from the
//	               transition date to retirement (salary growth).
//	F_ann(H, n)  = Σ_{t=1..H} (1+n)^−t — the annuity-certain factor over
//	               the payout horizon at the NET rate
//	               n = (1+d)/(1+e) − 1, composed exactly like
//	               internal/advisory's nominal-rate composition
//	               (nominal = (1+r)(1+i)−1), in integer bps:
//	               n_bps = (10000+d_bps)×10000/(10000+e_bps) − 10000
//	               (truncating division). The annuity is valued at the
//	               net rate because pension payments are assumed to grow
//	               with salary escalation while discounted at d.
//	F_disc(T)    = (1+d)^−T         — discount the retirement-date value
//	               back to the transition date.
//
// ROUNDING RULES (deterministic)
//
//   - Factor iteration multiplies/divides per year at ×1e6 precision with
//     truncating integer division (documented, never rounded up).
//   - Money applications (B, then each factor) round half away from zero
//     — money.MulKobo semantics — via mulMicro, a 128-bit-safe variant
//     (math/bits) that cannot overflow inside the validated parameter
//     envelope (see Params.Validate: salary ≤ ₦100m, ≤ 50 service years,
//     rates ≤ 30%, T ≤ 70, H ≤ 70; the worst-case intermediate product
//     is ≈2.5e23 < 2^78).
//   - Stored factors are the ×1e6 internals rounded half-up to per-mille
//     (×1000) — display/bond-documentation precision; the kobo math
//     always uses the full ×1e6 precision.
//
// FAIL-CLOSED POLICY
//
//   - discount ≤ escalation (net rate ≤ 0) is an ERROR
//     (ErrNetNonPositive), never a silent floor at 0: a non-positive net
//     rate makes the liability diverge, so the run is rejected rather
//     than understated.
//   - Factors SATURATE at factorMaxMicro (×10,000): an escalation factor
//     past that ceiling is outside any plausible actuarial use and the
//     clamp keeps every downstream product inside int64. The clamp is
//     deterministic and identical on every host.
//   - The final result saturates at math.MaxInt64 kobo as a defensive
//     guard only; the validated envelope makes it unreachable.

import (
	"math"
	"math/bits"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// micro is the internal factor scale (×1,000,000).
const micro = int64(1_000_000)

// factorMaxMicro is the documented saturation ceiling for any growth
// factor: 1e10 micro = ×10,000.
const factorMaxMicro = int64(10_000_000_000)

// Factors are the run's stored per-member factors, INTEGER per-mille
// (×1000) of the unit factor — e.g. annuity_factor_mille = 8513 means an
// annuity-certain factor of 8.513. (Computed internally at ×1e6 and
// rounded half-up; see the file header.)
type Factors struct {
	AnnuityFactorMille    int64 `json:"annuity_factor_mille"`
	EscalationFactorMille int64 `json:"escalation_factor_mille"`
	DiscountFactorMille   int64 `json:"discount_factor_mille"`
}

// netBps composes the exact net rate (1+d)/(1+e)−1 in basis points,
// integer truncating division — the documented rate-composition approach
// reused from internal/advisory (nominalBps) applied to discounting.
func netBps(dBps, eBps int64) int64 {
	return (10000+dBps)*10000/(10000+eBps) - 10000
}

// powUpMicro compounds (1+rateBps)^years at ×1e6 precision, truncating
// each year and saturating at factorMaxMicro (fail-closed ceiling, see
// the file header).
func powUpMicro(rateBps int64, years int) int64 {
	f := micro
	for i := 0; i < years; i++ {
		f = f * (micro + rateBps*100) / micro
		if f >= factorMaxMicro {
			return factorMaxMicro
		}
	}
	return f
}

// powDownMicro compounds (1+rateBps)^−years at ×1e6 precision,
// truncating each year (monotonically toward 0; never negative).
func powDownMicro(rateBps int64, years int) int64 {
	f := micro
	for i := 0; i < years; i++ {
		f = f * micro / (micro + rateBps*100)
	}
	return f
}

// annuityMicro is the annuity-certain factor Σ_{t=1..years}(1+n)^−t at
// the net rate, ×1e6, truncating each discount step.
func annuityMicro(netRateBps int64, years int) int64 {
	var sum int64
	v := micro
	for t := 0; t < years; t++ {
		v = v * micro / (micro + netRateBps*100)
		sum += v
	}
	return sum
}

// mulMicro applies a ×1e6 factor to a kobo amount: round(k × factor /
// 1e6), half away from zero — money.MulKobo semantics but computed with
// a 128-bit intermediate (math/bits) so the product cannot overflow
// inside the validated envelope. A quotient beyond int64 saturates at
// math.MaxInt64 (defensive guard; unreachable under Params.Validate).
func mulMicro(k money.Kobo, factorMicro int64) money.Kobo {
	v := uint64(k)
	f := uint64(factorMicro)
	hi, lo := bits.Mul64(v, f)
	if hi >= uint64(micro) {
		return money.Kobo(math.MaxInt64)
	}
	q, r := bits.Div64(hi, lo, uint64(micro))
	if r*2 >= uint64(micro) {
		q++
	}
	if q > math.MaxInt64 {
		return math.MaxInt64
	}
	return money.Kobo(q)
}

// microToMille rounds a ×1e6 factor half-up to per-mille (×1000) for
// storage/documentation.
func microToMille(f int64) int64 { return (f + 500) / 1000 }

// yearsToRetire is the deferral period T = max(0, retirement_age − age
// at transition), age in completed years dob→transition. A member at or
// past the retirement age at the transition date defers 0 years: both
// deferral factors are exactly 1 (the boundary case).
func yearsToRetire(dob, transition time.Time, retirementAge int) int {
	age := transition.Year() - dob.Year()
	if transition.Month() < dob.Month() ||
		(transition.Month() == dob.Month() && transition.Day() < dob.Day()) {
		age--
	}
	if t := retirementAge - age; t > 0 {
		return t
	}
	return 0
}

// serviceYearsMille is the pre-CPS service in years ×1000: completed
// calendar months hire→transition ×1000/12, truncated. Zero completed
// months (hire on the transition date) yields exactly 0 — the zero-
// service boundary case, accrued right 0.
func serviceYearsMille(hire, transition time.Time) int64 {
	months := (transition.Year()-hire.Year())*12 + int(transition.Month()) - int(hire.Month())
	if transition.Day() < hire.Day() {
		months--
	}
	if months < 0 {
		months = 0
	}
	return int64(months) * 1000 / 12
}

// payoutHorizon is H = life_expectancy − retirement_age, minimum 1
// (validation guarantees ≥ 1; the floor is defensive).
func payoutHorizon(p Params) int {
	if h := p.LifeExpectancyYears - p.RetirementAge; h > 1 {
		return h
	}
	return 1
}

// ComputeFactors evaluates the three present-value factors for the given
// params and deferral period. Exported for Wave 15 Track A: the RBBRFA
// funded-ratio work shares this exact factor model instead of
// re-deriving its own. Deterministic; validation errors are the same
// fail-closed envelope the run path enforces.
func ComputeFactors(p Params, deferralYears int) (Factors, error) {
	if err := p.Validate(); err != nil {
		return Factors{}, err
	}
	if deferralYears < 0 {
		deferralYears = 0
	}
	esc := powUpMicro(p.SalaryEscalationBps, deferralYears)
	ann := annuityMicro(netBps(p.DiscountBps, p.SalaryEscalationBps), payoutHorizon(p))
	disc := powDownMicro(p.DiscountBps, deferralYears)
	return Factors{
		AnnuityFactorMille:    microToMille(ann),
		EscalationFactorMille: microToMille(esc),
		DiscountFactorMille:   microToMille(disc),
	}, nil
}

// computeRight computes one member's accrued right:
//
//	B       = s × accrual_rate_mille × service_years_mille / 1e6 (half away from zero)
//	accrued = B × F_esc(T) × F_ann(H, n) × F_disc(T)             (mulMicro chain)
func computeRight(tenant, ref string, p Params, row Row) (Right, error) {
	svc := serviceYearsMille(row.HireDate, row.TransitionDate)
	// B in two half-away-from-zero steps keeps the intermediate product
	// inside int64 by construction (salary ≤ 1e10, rate ≤ 1000).
	b := money.MulKobo(row.TerminalAnnualSalaryKobo, p.AccrualRateMille, 1000)
	b = money.MulKobo(b, svc, 1000)

	t := yearsToRetire(row.DOB, row.TransitionDate, p.RetirementAge)
	esc := powUpMicro(p.SalaryEscalationBps, t)
	ann := annuityMicro(netBps(p.DiscountBps, p.SalaryEscalationBps), payoutHorizon(p))
	disc := powDownMicro(p.DiscountBps, t)

	accrued := mulMicro(mulMicro(mulMicro(b, esc), ann), disc)

	return Right{
		TenantID: tenant, MemberRef: ref,
		DOB:                      row.DOB,
		HireDate:                 row.HireDate,
		TransitionDate:           row.TransitionDate,
		TerminalAnnualSalaryKobo: row.TerminalAnnualSalaryKobo,
		ServiceYearsMille:        svc,
		AnnualPensionKobo:        b,
		AccruedKobo:              accrued,
		Factors: Factors{
			AnnuityFactorMille:    microToMille(ann),
			EscalationFactorMille: microToMille(esc),
			DiscountFactorMille:   microToMille(disc),
		},
	}, nil
}

// sortRunsByID orders runs by their numeric suffix (avr-<n>).
func sortRunsByID(runs []Run) {
	sort.Slice(runs, func(i, j int) bool {
		return runSeq(runs[i].ID) < runSeq(runs[j].ID)
	})
}

func runSeq(id string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(id, "avr-"))
	return n
}

// sortRightsByRef orders rights by member_ref.
func sortRightsByRef(rights []Right) {
	sort.Slice(rights, func(i, j int) bool {
		return rights[i].MemberRef < rights[j].MemberRef
	})
}
