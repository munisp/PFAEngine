package annuity

// marketplace.go — Wave 13 Track F (C3): the ANNUITY MARKETPLACE quote
// register and the member-facing comparison.
//
// Regulatory frame (PRA 2014 s.7(1)): at retirement a CPS member must
// choose between programmed withdrawal (PW — the PFA keeps the RSA and
// pays a periodic draw) and a life annuity purchased from a
// NAICOM-licensed life insurer. internal/benefit's retirement rules
// gate the CHOICE; this register is the COMPARISON surface that lets a
// member see indicative insurer offers side by side before deciding.
// It is deliberately ILLUSTRATIVE ONLY: quotes are staff-maintained
// indicative offers (not binding rates), and every comparison response
// carries IllustrativeOnly=true plus the disclaimer string.
//
// Quote semantics: a quote prices the MONTHLY income (kobo) per
// 1,000,000 kobo of purchase price for one (age band, sex, guarantee
// period) bucket, effective over a dated window. The estimate scales
// linearly in integer math:
//
//	monthly_income = MulKobo(purchase_kobo, rate, 1_000_000)
//
// (round half away from zero — money.MulKobo). Matching: a quote
// applies when the member's age falls inside [min_age, max_age] and the
// quote's sex is ANY or equals the member's sex; only ACTIVE quotes in
// force today are ranked.

import (
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/advisory"
	"github.com/munisp/pfaengine/internal/money"
)

var (
	// ErrBadAgeBand — ages must be 0 < min_age <= max_age.
	ErrBadAgeBand = errors.New("annuity: require 0 < min_age <= max_age")
	// ErrBadSex — sex must be M, F or ANY.
	ErrBadSex = errors.New("annuity: sex must be M, F or ANY")
	// ErrLicenceRequired — the NAICOM licence number is mandatory: only
	// licensed life insurers may sell annuities under PRA 2014 s.7(1)(b).
	ErrLicenceRequired = errors.New("annuity: NAICOM insurer licence is required")
	// ErrIncomeNonPositive — the per-million monthly income must be > 0.
	ErrIncomeNonPositive = errors.New("annuity: monthly income per million must be > 0")
	// ErrBadEffectiveWindow — effective_to must be after effective_from.
	ErrBadEffectiveWindow = errors.New("annuity: effective_to must be after effective_from")
	// ErrQuoteNotFound — no quote under the (tenant, id) pair.
	ErrQuoteNotFound = errors.New("annuity: quote not found")
	// ErrQuoteWithdrawn — WITHDRAWN quotes are terminal history.
	ErrQuoteWithdrawn = errors.New("annuity: quote is WITHDRAWN (terminal)")
	// ErrPurchaseNonPositive — the comparison purchase price must be > 0.
	ErrPurchaseNonPositive = errors.New("annuity: purchase price must be > 0")
	// ErrBadMemberAge — the comparison age must be in (0, 120).
	ErrBadMemberAge = errors.New("annuity: age must be in (0, 120)")
)

// QuoteSex is the sex bucket a quote prices.
type QuoteSex string

const (
	SexMale   QuoteSex = "M"
	SexFemale QuoteSex = "F"
	SexAny    QuoteSex = "ANY"
)

// QuoteStatus is the quote lifecycle.
type QuoteStatus string

const (
	// QuoteActive — the quote is ranked in comparisons while in force.
	QuoteActive QuoteStatus = "ACTIVE"
	// QuoteWithdrawn — the insurer/staff pulled the offer; retained as
	// history, never ranked.
	QuoteWithdrawn QuoteStatus = "WITHDRAWN"
)

// PerMillionKobo is the quote-pricing base: monthly_income_per_million_kobo
// is the monthly income (kobo) per 1,000,000 kobo of purchase price.
const PerMillionKobo = int64(1_000_000)

// ComparisonDisclaimer is the mandatory member-facing notice. The
// comparison is an illustrative decision aid, not an offer: actual
// annuity rates are set by the insurer at purchase, and programmed-
// withdrawal outcomes depend on future investment returns.
const ComparisonDisclaimer = "ILLUSTRATIVE ONLY: indicative insurer quotes for comparison; " +
	"not an offer or advice. Actual annuity terms are confirmed by the insurer at purchase; " +
	"programmed-withdrawal outcomes depend on future returns and are not guaranteed."

// AnnuityQuote is one insurer's indicative offer for an (age band, sex,
// guarantee) bucket over an effectiveness window.
type AnnuityQuote struct {
	TenantID          string      `json:"tenant_id"`
	ID                string      `json:"id"` // aq-<n>
	InsurerName       string      `json:"insurer_name"`
	InsurerLicence    string      `json:"insurer_licence"` // NAICOM licence number
	ProductName       string      `json:"product_name"`
	MinAge            int         `json:"min_age"`
	MaxAge            int         `json:"max_age"`
	Sex               QuoteSex    `json:"sex"` // M | F | ANY
	GuaranteeYears    int         `json:"guarantee_years"`
	MonthlyPerMillion money.Kobo  `json:"monthly_income_per_million_kobo"`
	EffectiveFrom     time.Time   `json:"effective_from"`
	EffectiveTo       *time.Time  `json:"effective_to,omitempty"` // nil = open-ended
	Status            QuoteStatus `json:"status"`
	CreatedAt         time.Time   `json:"created_at"`
	UpdatedAt         time.Time   `json:"updated_at"`
}

// RegisterQuoteInput carries the staff quote fields.
type RegisterQuoteInput struct {
	InsurerName       string
	InsurerLicence    string
	ProductName       string
	MinAge            int
	MaxAge            int
	Sex               QuoteSex
	GuaranteeYears    int
	MonthlyPerMillion money.Kobo
	EffectiveFrom     time.Time
	EffectiveTo       *time.Time
}

func (in RegisterQuoteInput) validate() error {
	if strings.TrimSpace(in.InsurerName) == "" || strings.TrimSpace(in.ProductName) == "" {
		return ErrLicenceRequired
	}
	if strings.TrimSpace(in.InsurerLicence) == "" {
		return ErrLicenceRequired
	}
	if in.MinAge <= 0 || in.MaxAge < in.MinAge {
		return ErrBadAgeBand
	}
	switch in.Sex {
	case SexMale, SexFemale, SexAny:
	default:
		return ErrBadSex
	}
	if in.MonthlyPerMillion <= 0 {
		return ErrIncomeNonPositive
	}
	if in.GuaranteeYears < 0 {
		return ErrBadAgeBand
	}
	if in.EffectiveFrom.IsZero() {
		return ErrBadEffectiveWindow
	}
	if in.EffectiveTo != nil && !in.EffectiveTo.After(in.EffectiveFrom) {
		return ErrBadEffectiveWindow
	}
	return nil
}

// RegisterQuote adds a staff-maintained indicative quote to the register.
func (e *Engine) RegisterQuote(tenant string, in RegisterQuoteInput, now time.Time) (AnnuityQuote, error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return AnnuityQuote{}, ErrQuoteNotFound
	}
	if err := in.validate(); err != nil {
		return AnnuityQuote{}, err
	}
	now = now.UTC()
	e.mu.Lock()
	quotes := e.quotes[tenant]
	if quotes == nil {
		quotes = map[string]AnnuityQuote{}
		e.quotes[tenant] = quotes
	}
	e.quoteSeq++
	q := AnnuityQuote{
		TenantID: tenant, ID: "aq-" + strconv.Itoa(e.quoteSeq),
		InsurerName:    strings.TrimSpace(in.InsurerName),
		InsurerLicence: strings.TrimSpace(in.InsurerLicence),
		ProductName:    strings.TrimSpace(in.ProductName),
		MinAge:         in.MinAge, MaxAge: in.MaxAge,
		Sex: in.Sex, GuaranteeYears: in.GuaranteeYears,
		MonthlyPerMillion: in.MonthlyPerMillion,
		EffectiveFrom:     in.EffectiveFrom, EffectiveTo: in.EffectiveTo,
		Status: QuoteActive, CreatedAt: now, UpdatedAt: now,
	}
	quotes[q.ID] = q
	e.mu.Unlock()
	e.writeThroughQuote(q)
	return q, nil
}

// WithdrawQuote pulls a quote from the marketplace (terminal WITHDRAWN;
// retained as history, never ranked again). Idempotent: withdrawing a
// WITHDRAWN quote returns it unchanged.
func (e *Engine) WithdrawQuote(tenant, id string) (AnnuityQuote, error) {
	e.mu.Lock()
	quotes := e.quotes[tenant]
	q, ok := quotes[id]
	if !ok {
		e.mu.Unlock()
		return AnnuityQuote{}, ErrQuoteNotFound
	}
	if q.Status != QuoteWithdrawn {
		q.Status = QuoteWithdrawn
		q.UpdatedAt = time.Now().UTC()
		quotes[id] = q
	}
	e.mu.Unlock()
	e.writeThroughQuote(q)
	return q, nil
}

// Quote returns one quote by id (found=false when absent).
func (e *Engine) Quote(tenant, id string) (AnnuityQuote, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	q, ok := e.quotes[tenant][id]
	return q, ok
}

// Quotes lists the tenant's register oldest-first (the staff view).
func (e *Engine) Quotes(tenant string) []AnnuityQuote {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]AnnuityQuote, 0, len(e.quotes[tenant]))
	for _, q := range e.quotes[tenant] {
		out = append(out, q)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.CreatedAt.Equal(b.CreatedAt) {
			return a.ID < b.ID
		}
		return a.CreatedAt.Before(b.CreatedAt)
	})
	return out
}

// matches reports whether the quote prices a member of the given age
// and sex on the given day (ACTIVE and in force only).
func (q AnnuityQuote) matches(age int, sex QuoteSex, day time.Time) bool {
	if q.Status != QuoteActive {
		return false
	}
	if age < q.MinAge || age > q.MaxAge {
		return false
	}
	if q.Sex != SexAny && q.Sex != sex {
		return false
	}
	d := dayOf(day)
	if d.Before(dayOf(q.EffectiveFrom)) {
		return false
	}
	if q.EffectiveTo != nil && d.After(dayOf(*q.EffectiveTo)) {
		return false
	}
	return true
}

// QuoteEstimate is one ranked row of the member-facing comparison.
type QuoteEstimate struct {
	Quote AnnuityQuote `json:"quote"`
	// MonthlyIncome is the illustrative monthly annuity income for the
	// requested purchase price: MulKobo(purchase, rate, PerMillionKobo).
	MonthlyIncome money.Kobo `json:"monthly_income_kobo"`
	// Rank is 1-based, best (highest monthly income) first.
	Rank int `json:"rank"`
	// SpreadVsBest is best_monthly_income − this row's monthly income
	// (0 on the best row) — how much monthly income the member leaves
	// on the table by picking this insurer.
	SpreadVsBest money.Kobo `json:"spread_vs_best_kobo"`
	// BreakevenMonths is the programmed-withdrawal breakeven: how long
	// the same pot would last drawing the SAME monthly income under the
	// documented PW assumptions (see PWExhaustionMonths); nil means the
	// pot outlives the 100-year cap — PW beats the annuity at any
	// horizon under these assumptions.
	BreakevenMonths *int `json:"breakeven_months,omitempty"`
}

// Comparison is the member-facing annuity comparison result. It is
// ALWAYS illustrative (IllustrativeOnly is hard-set true; the
// disclaimer is mandatory copy, never optional).
type Comparison struct {
	MemberID string     `json:"member_id"`
	Purchase money.Kobo `json:"purchase_kobo"`
	Age      int        `json:"age"`
	Sex      QuoteSex   `json:"sex"`
	// IllustrativeOnly is ALWAYS true — this tool compares indicative
	// quotes; it never issues a binding offer.
	IllustrativeOnly bool            `json:"illustrative_only"`
	Disclaimer       string          `json:"disclaimer"`
	Quotes           []QuoteEstimate `json:"quotes"`
	// BestMonthlyIncome / WorstMonthlyIncome / Spread summarise the
	// ranked field (zero when no quote matches).
	BestMonthlyIncome  money.Kobo `json:"best_monthly_income_kobo"`
	WorstMonthlyIncome money.Kobo `json:"worst_monthly_income_kobo"`
	Spread             money.Kobo `json:"spread_kobo"`
	// BreakevenReturnBps documents the nominal annual return assumption
	// behind each row's programmed-withdrawal breakeven (advisory's
	// documented real + inflation composition).
	BreakevenReturnBps int64 `json:"breakeven_return_bps"`
}

// Compare ranks the ACTIVE quotes in force today that match the
// member's age band and sex, best monthly income first. Deterministic:
// ties break by quote id. The response always carries the illustrative
// disclaimer — this is a decision aid ahead of the PRA s.7(1) PW-vs-
// annuity choice, never a binding offer.
func (e *Engine) Compare(tenant, memberID string, purchase money.Kobo, age int, sex QuoteSex, now time.Time) (Comparison, error) {
	if purchase <= 0 {
		return Comparison{}, ErrPurchaseNonPositive
	}
	if age <= 0 || age >= 120 {
		return Comparison{}, ErrBadMemberAge
	}
	if sex != SexMale && sex != SexFemale {
		return Comparison{}, ErrBadSex
	}
	c := Comparison{
		MemberID: memberID, Purchase: purchase, Age: age, Sex: sex,
		IllustrativeOnly: true, Disclaimer: ComparisonDisclaimer,
		Quotes:             []QuoteEstimate{},
		BreakevenReturnBps: BreakevenReturnBps(),
	}
	day := dayOf(now)
	e.mu.Lock()
	var matched []AnnuityQuote
	for _, q := range e.quotes[tenant] {
		if q.matches(age, sex, day) {
			matched = append(matched, q)
		}
	}
	e.mu.Unlock()
	// Rank: highest monthly income first; ties break by id (stable,
	// deterministic).
	sort.SliceStable(matched, func(i, j int) bool {
		a, b := matched[i], matched[j]
		if a.MonthlyPerMillion == b.MonthlyPerMillion {
			return a.ID < b.ID
		}
		return a.MonthlyPerMillion > b.MonthlyPerMillion
	})
	for i, q := range matched {
		est := QuoteEstimate{
			Quote:         q,
			MonthlyIncome: money.MulKobo(purchase, int64(q.MonthlyPerMillion), PerMillionKobo),
			Rank:          i + 1,
		}
		if months, exhausted := PWExhaustionMonths(purchase, est.MonthlyIncome, c.BreakevenReturnBps); exhausted {
			m := months
			est.BreakevenMonths = &m
		}
		c.Quotes = append(c.Quotes, est)
		if i == 0 {
			c.BestMonthlyIncome = est.MonthlyIncome
		}
		c.WorstMonthlyIncome = est.MonthlyIncome
	}
	for i := range c.Quotes {
		c.Quotes[i].SpreadVsBest = c.BestMonthlyIncome - c.Quotes[i].MonthlyIncome
	}
	c.Spread = c.BestMonthlyIncome - c.WorstMonthlyIncome
	return c, nil
}

// BreakevenReturnBps is the documented nominal annual return assumption
// for the programmed-withdrawal breakeven: advisory's real return
// (2%) composed with the CPI planning inflation (15%) exactly as
// internal/advisory composes them — nominal = real + infl +
// real*infl/10000 = 1730 bps. Kept as a function so the assumption
// moves if advisory's documented defaults ever move.
func BreakevenReturnBps() int64 {
	real, infl := advisory.DefaultRealReturnBps, advisory.DefaultInflationBps
	return real + infl + real*infl/10000
}

// PWExhaustionMonths is the programmed-withdrawal-vs-annuity breakeven
// helper: how many months a pot of `pot` kobo survives drawing
// `monthlyDraw` kobo every month, growing at annualBps nominal per
// year (compounded monthly as annualBps/12 per month).
//
// Documented approximation (deliberately simpler than advisory's full
// real-terms simulator, which needs a contribution stream and a
// retirement horizon this tool does not have): the draw is LEVEL in
// nominal terms (no inflation escalation — the annuity income it is
// compared against is level too), the return is a constant nominal
// annual rate, and the cap is 1200 months (100 years). exhausted=false
// means the pot outlives the cap (the draw is at or below the pot's
// monthly yield).
func PWExhaustionMonths(pot, monthlyDraw money.Kobo, annualBps int64) (months int, exhausted bool) {
	if pot <= 0 {
		return 0, true
	}
	if monthlyDraw <= 0 {
		return 0, false
	}
	const cap = 1200 // 100 years of months
	monthlyBps := annualBps / 12
	b := int64(pot)
	for m := 1; m <= cap; m++ {
		b = b + b*monthlyBps/10000 - int64(monthlyDraw)
		if b <= 0 {
			return m, true
		}
	}
	return cap, false
}
