// Package funds implements FR-304 and the PenCom multi-fund structure:
// RSA funds I–VI with daily NAV per unit and contribution unitization.
package funds

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

var ErrNoPrice = errors.New("funds: no NAV published for that date")

// PenCom multi-fund structure (rules://ng/pencom/multifund@2023), plus
// Fund VII under the Foreign Currency Pension Contributions Guidelines
// (Sep 2025).
const (
	FundI   = "FUND_I"   // aggressive, active opt-in only
	FundII  = "FUND_II"  // default, age ≤49
	FundIII = "FUND_III" // default, age 50+
	FundIV  = "FUND_IV"  // retirees
	FundV   = "FUND_V"   // micro pension (PPP)
	FundVI  = "FUND_VI"  // non-interest (Sharia, SCM-12)
	// FundVII is the foreign-currency (USD) RSA fund. Its NAV/price
	// series is USD-denominated: the money.Kobo price field carries
	// integer USD CENTS per unit for this fund (same integer machinery,
	// different minor unit), and returns are computed in USD terms —
	// there is NO currency conversion anywhere in the registry. Units
	// are likewise USD-denominated. Movements into and out of Fund VII
	// are gated by the FCY account rules enforced in internal/fcy
	// (source-account binding NRNOA/domiciliary, 60/40 contingent/
	// retirement split, 6-month seasoning, 2-withdrawal annual cap,
	// early-withdrawal tax) BEFORE unitization ever reaches this
	// registry; the registry itself records units and prices only.
	FundVII = "FUND_VII"
	// FundVA / FundVB are the PPP sub-funds under the Sep-2025 PPP
	// Guidelines (Wave 13 Track B): the Personal Pension Plan invests
	// across two NGN sub-funds rather than the legacy single Fund V
	// micro-pension pool. They are NGN price basis like Funds I–VI,
	// registered for every tenant by SeedStandard, and auto-included in
	// performance publication exactly like Fund VII. They are NEVER
	// auto-assigned by the age/status default ladder (DefaultFund) —
	// PPP accounts allocate into them via the PPP contribution flow,
	// not the CPS fund ladder. Both are flagged PPP-only in Fund.PPPOnly.
	FundVA = "FUND_V_A" // PPP sub-fund A (conservative)
	FundVB = "FUND_V_B" // PPP sub-fund B (growth)
)

// DefaultFund assigns a fund by age and status (multi-fund rules). Fund
// VII is NEVER auto-assigned: it is opt-in via the FCY account flow
// (internal/fcy), not part of the age/status default ladder.
func DefaultFund(ageYears int, retired bool, shariaOptIn bool, aggressiveOptIn bool) string {
	if shariaOptIn {
		return FundVI
	}
	if retired {
		return FundIV
	}
	if aggressiveOptIn && ageYears <= 49 {
		return FundI
	}
	if ageYears <= 49 {
		return FundII
	}
	return FundIII
}

type Fund struct {
	ID       string `json:"id"`
	TenantID string `json:"tenant_id"`
	Name     string `json:"name"`
	Currency string `json:"currency"`
	// PPPOnly marks the PPP sub-funds (FUND_V_A / FUND_V_B, Sep-2025 PPP
	// Guidelines): they take PPP contributions only and are never
	// auto-assigned by the CPS default ladder. omitempty keeps
	// pre-existing snapshots decoding unchanged (absent = false).
	PPPOnly bool `json:"ppp_only,omitempty"`
}

// NAV is the daily price per whole unit (FR-304). The price is integer
// minor units OF THE FUND'S CURRENCY: kobo for the NGN funds (I–VI), USD
// cents for FUND_VII — the field is a price basis, never a conversion.
type NAV struct {
	FundID string     `json:"fund_id"`
	Date   string     `json:"date"`       // YYYY-MM-DD
	Price  money.Kobo `json:"price_kobo"` // minor units (kobo / USD cents) per whole unit
}

// Holding is one RSA's unit position in one fund. NAVDate/NAVKobo/
// ValueKobo are enrichment fields populated by statement-style readers
// (omitted on the raw registry view).
type Holding struct {
	FundID    string     `json:"fund_id"`
	Units     money.Unit `json:"units"`
	NAVDate   string     `json:"nav_date,omitempty"`
	NAVKobo   money.Kobo `json:"nav_kobo,omitempty"`
	ValueKobo money.Kobo `json:"value_kobo,omitempty"`
}

type Registry struct {
	mu       sync.Mutex
	funds    map[string]*Fund
	navs     map[string]map[string]money.Kobo // fundID -> date -> price
	holdings map[string]map[string]money.Unit // rsaID -> fundID -> units
	sink     persist.Sink                     // nil in pure in-memory mode
	holdSink HoldingSnapshotSink              // nil when 0043 snapshots are not wired
}

func NewRegistry() *Registry {
	return &Registry{
		funds: map[string]*Fund{}, navs: map[string]map[string]money.Kobo{},
		holdings: map[string]map[string]money.Unit{},
	}
}

// AttachSink wires write-through snapshot persistence (NFR-10).
func (r *Registry) AttachSink(s persist.Sink) { r.sink = s }

// HoldingSnapshot is one member's unit position in one fund at an as-of
// date — the row shape of unit_holding_snapshot (db/migrations/0043,
// docs/ANALYTICS.md gap #5). Units stay raw 8-decimal units (DA-03).
type HoldingSnapshot struct {
	TenantID string     `json:"tenant_id"`
	RsaID    string     `json:"rsa_id"`
	FundID   string     `json:"fund_id"`
	Units    money.Unit `json:"units"`
}

// HoldingSnapshotSink records an as-of-date copy of unit positions. The
// Postgres implementation (internal/store.HoldingSnapshotRepo) appends to
// the WORM unit_holding_snapshot table with first-write-wins semantics
// (ON CONFLICT DO NOTHING), so same-day re-publication is a safe no-op.
type HoldingSnapshotSink interface {
	SnapshotHoldings(asOfDate string, rows []HoldingSnapshot) error
}

// AttachHoldingSink wires the as-of-date holdings snapshot writer
// (0043). Nil-safe: without it PublishNAV skips snapshotting.
func (r *Registry) AttachHoldingSink(s HoldingSnapshotSink) { r.holdSink = s }

// snapshotHoldings appends the tenant's current unit positions to the
// holdings-snapshot sink at date (source='nav'). Best-effort like every
// write-through: failures are reported via persist.OnError and never
// break NAV publication.
func (r *Registry) snapshotHoldings(tenantID, date string) {
	if r.holdSink == nil {
		return
	}
	r.mu.Lock()
	var rows []HoldingSnapshot
	for rsaID, fundsOfRsa := range r.holdings {
		for fundID, units := range fundsOfRsa {
			if f, ok := r.funds[fundID]; ok && f.TenantID == tenantID {
				rows = append(rows, HoldingSnapshot{
					TenantID: tenantID, RsaID: rsaID, FundID: fundID, Units: units,
				})
			}
		}
	}
	r.mu.Unlock()
	if len(rows) == 0 {
		return
	}
	if err := r.holdSink.SnapshotHoldings(date, rows); err != nil {
		persist.OnError(fmt.Errorf("funds: holdings snapshot at %s: %w", date, err))
	}
}

// holdingRecord is the persisted shape of one RSA's units in one fund.
type holdingRecord struct {
	TenantID string     `json:"tenant_id"`
	RsaID    string     `json:"rsa_id"`
	FundID   string     `json:"fund_id"`
	Units    money.Unit `json:"units"`
}

// Restore rehydrates funds, NAV series and holdings from boot snapshots.
func (r *Registry) Restore(snaps []persist.Snapshot) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range snaps {
		switch s.Kind {
		case "funds.fund":
			var f Fund
			if err := json.Unmarshal(s.Payload, &f); err != nil {
				return err
			}
			fc := f
			r.funds[f.ID] = &fc
		case "funds.nav":
			var n NAV
			if err := json.Unmarshal(s.Payload, &n); err != nil {
				return err
			}
			if r.navs[n.FundID] == nil {
				r.navs[n.FundID] = map[string]money.Kobo{}
			}
			r.navs[n.FundID][n.Date] = n.Price
		case "funds.holding":
			var h holdingRecord
			if err := json.Unmarshal(s.Payload, &h); err != nil {
				return err
			}
			if r.holdings[h.RsaID] == nil {
				r.holdings[h.RsaID] = map[string]money.Unit{}
			}
			r.holdings[h.RsaID][h.FundID] = h.Units
		}
	}
	return nil
}

func (r *Registry) Register(f Fund) {
	r.mu.Lock()
	r.funds[f.ID] = &f
	r.mu.Unlock()
	persist.Save(r.sink, "funds.fund", f.TenantID, f.ID, f)
}

// PublishNAV publishes the daily price; emits fund.nav.published upstream.
func (r *Registry) PublishNAV(fundID, date string, price money.Kobo) error {
	r.mu.Lock()
	f, ok := r.funds[fundID]
	if !ok {
		r.mu.Unlock()
		return fmt.Errorf("funds: unknown fund %s", fundID)
	}
	tenantID := f.TenantID
	if r.navs[fundID] == nil {
		r.navs[fundID] = map[string]money.Kobo{}
	}
	r.navs[fundID][date] = price
	r.mu.Unlock()
	persist.Save(r.sink, "funds.nav", tenantID, fundID+"|"+date, NAV{FundID: fundID, Date: date, Price: price})
	// Wave 29 (docs/ANALYTICS.md gap #5): snapshot the tenant's holdings
	// alongside the NAV so historical AUM stops approximating with current
	// units (unit_holding_snapshot, source='nav').
	r.snapshotHoldings(tenantID, date)
	return nil
}

func (r *Registry) Price(fundID, date string) (money.Kobo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if p, ok := r.navs[fundID][date]; ok {
		return p, nil
	}
	return 0, ErrNoPrice
}

// LatestPrice returns the most recent published NAV at or before asOf
// (YYYY-MM-DD; empty asOf means "latest overall"). It powers contribution
// unitization and statement valuation, which price at the current
// available NAV rather than demanding a same-day fix.
func (r *Registry) LatestPrice(fundID, asOf string) (date string, price money.Kobo, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for d, p := range r.navs[fundID] {
		if asOf != "" && d > asOf {
			continue
		}
		if !ok || d > date {
			date, price, ok = d, p, true
		}
	}
	return date, price, ok
}

// Allocate converts a posted contribution into units at the day's price
// and credits the RSA holding (FR-304).
func (r *Registry) Allocate(rsaID, fundID, date string, amount money.Kobo) (money.Unit, error) {
	price, err := r.Price(fundID, date)
	if err != nil {
		return 0, err
	}
	u, err := money.AllocateUnits(amount, price)
	if err != nil {
		return 0, err
	}
	r.mu.Lock()
	if r.holdings[rsaID] == nil {
		r.holdings[rsaID] = map[string]money.Unit{}
	}
	r.holdings[rsaID][fundID] += u
	total := r.holdings[rsaID][fundID]
	tenantID := ""
	if f, ok := r.funds[fundID]; ok {
		tenantID = f.TenantID
	}
	r.mu.Unlock()
	if tenantID != "" {
		persist.Save(r.sink, "funds.holding", tenantID, rsaID+"|"+fundID,
			holdingRecord{TenantID: tenantID, RsaID: rsaID, FundID: fundID, Units: total})
	}
	return u, nil
}

// Value returns the current kobo value of an RSA's holdings at latest NAV.
func (r *Registry) Value(rsaID, date string) money.Kobo {
	r.mu.Lock()
	hs := map[string]money.Unit{}
	for f, u := range r.holdings[rsaID] {
		hs[f] = u
	}
	r.mu.Unlock()
	var total money.Kobo
	for f, u := range hs {
		if p, err := r.Price(f, date); err == nil {
			total += money.ValueUnits(u, p)
		}
	}
	return total
}

func (r *Registry) Holdings(rsaID string) []Holding {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Holding
	for f, u := range r.holdings[rsaID] {
		out = append(out, Holding{FundID: f, Units: u})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FundID < out[j].FundID })
	return out
}

func Today() string { return time.Now().UTC().Format("2006-01-02") }

// FundIDs returns the registered fund IDs in stable order.
func (r *Registry) FundIDs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.funds))
	for id := range r.funds {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// SeedStandard registers the PenCom multi-fund RSA funds for a tenant:
// Funds I–VI (NGN), Fund VII (the foreign-currency fund under the FCY
// Guidelines, Sep 2025), and the two PPP sub-funds FUND_V_A / FUND_V_B
// (Sep-2025 PPP Guidelines, Wave 13 Track B). Fund VII is USD price
// basis — its NAV series and returns are computed and published in USD
// terms with no currency conversion, and movements into/out of it are
// gated upstream by the FCY account rules (internal/fcy) before
// unitization. The PPP sub-funds are NGN price basis, flagged PPP-only,
// and auto-included in performance publication like every registered
// fund.
func (r *Registry) SeedStandard(tenantID string) {
	names := map[string]string{
		FundI: "RSA Fund I (Aggressive)", FundII: "RSA Fund II (Default ≤49)",
		FundIII: "RSA Fund III (Default 50+)", FundIV: "RSA Fund IV (Retiree)",
		FundV: "Fund V (Micro Pension)", FundVI: "Fund VI (Non-Interest)",
	}
	for id, name := range names {
		r.Register(Fund{ID: id, TenantID: tenantID, Name: name, Currency: "NGN"})
	}
	r.Register(Fund{ID: FundVII, TenantID: tenantID,
		Name: "Fund VII (Foreign Currency, USD)", Currency: "USD"})
	// PPP sub-funds (Sep-2025 PPP Guidelines): NGN, PPP-only.
	r.Register(Fund{ID: FundVA, TenantID: tenantID,
		Name: "Fund V-A (PPP Conservative)", Currency: "NGN", PPPOnly: true})
	r.Register(Fund{ID: FundVB, TenantID: tenantID,
		Name: "Fund V-B (PPP Growth)", Currency: "NGN", PPPOnly: true})
}
