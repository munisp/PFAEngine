package fcy

// engine.go — the Fund VII FCY engine: a registry of per-member USD
// accounts (FR-508) plus the uncreditable-contribution return tracker
// (BR-22 48-hour return window). The engine is in-memory with
// write-through snapshot persistence (persist.Sink); the HTTP surface and
// ledger wiring live in cmd/member-svc (Wave 7; Wave 8 added the PenCom
// Sep-2025 guideline rules: flipped 60/40 contingent/retirement split,
// source-account binding, pre-retirement notice, early-withdrawal tax).
//
// Currency rule: every amount is integer US cents (Cents). The engine
// never converts currencies — FX booking into naira RSAs is the diaspora
// engine's job; Fund VII accounts stay denominated in USD end to end.

import (
	"errors"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
)

var (
	ErrNoAccount    = errors.New("fcy: account not found")
	ErrReturnExists = errors.New("fcy: return already initiated")
	ErrNoReturn     = errors.New("fcy: return not found")
	ErrBadRef       = errors.New("fcy: return reference is required")
)

// Return states for the BR-22 48-hour return window.
const (
	ReturnInitiated = "INITIATED"
	ReturnReturned  = "RETURNED"
)

// Return tracks one uncreditable FCY contribution being returned to the
// remitter inside the 48-hour regulatory window (BR-22).
type Return struct {
	Ref         string    `json:"ref"`
	TenantID    string    `json:"tenant_id"`
	AmountCents Cents     `json:"amount_cents"`
	State       string    `json:"state"` // INITIATED | RETURNED
	InitiatedAt time.Time `json:"initiated_at"`
	ReturnedAt  time.Time `json:"returned_at,omitempty"`
}

// MemberTaxRemittance flattens one account's tax remittance record with
// its member identity for cross-account reporting (PenCom USD rendition).
type MemberTaxRemittance struct {
	MemberID string `json:"member_id"`
	TaxRemittance
}

// Engine manages per-member Fund VII accounts and FCY returns.
type Engine struct {
	mu       sync.Mutex
	accounts map[string]*Account // tenantID|memberID
	returns  map[string]*Return  // tenantID|ref
	sink     persist.Sink
}

// NewEngine returns an empty engine (in-memory until AttachSink).
func NewEngine() *Engine {
	return &Engine{accounts: map[string]*Account{}, returns: map[string]*Return{}}
}

func key(tenantID, id string) string { return tenantID + "|" + id }

// Open creates the member's Fund VII account. It is idempotent: reopening
// an existing account returns it with created=false (safe retries) and
// never rebinds the source account. src optionally binds the regulatory
// source account (NRNOA for diaspora, Domiciliary for residents) at open;
// otherwise the first contribution carrying a source binds it.
func (e *Engine) Open(tenantID, memberID string, at time.Time, src Source) (Account, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	k := key(tenantID, memberID)
	if a, ok := e.accounts[k]; ok {
		return *a, false, nil
	}
	if !src.Empty() {
		if err := src.Validate(); err != nil {
			return Account{}, false, err
		}
	}
	a := NewAccount(at)
	a.bindSource(src)
	e.accounts[k] = a
	persist.Save(e.sink, kindAccount, tenantID, memberID, accountState{TenantID: tenantID, MemberID: memberID, Account: *a})
	return *a, true, nil
}

// Account returns a copy of the member's account (no shared mutation).
func (e *Engine) Account(tenantID, memberID string) (Account, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, ok := e.accounts[key(tenantID, memberID)]
	if !ok {
		return Account{}, false
	}
	return *a, true
}

// Accounts returns copies of all the tenant's accounts keyed by member ID
// (report rendition source; no shared mutation).
func (e *Engine) Accounts(tenantID string) map[string]Account {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[string]Account{}
	prefix := tenantID + "|"
	for k, a := range e.accounts {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			out[k[len(prefix):]] = *a
		}
	}
	return out
}

// TaxRemittances returns every account's early-withdrawal tax remittance
// records flattened with member IDs (PenCom USD rendition source).
func (e *Engine) TaxRemittances(tenantID string) []MemberTaxRemittance {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []MemberTaxRemittance{}
	prefix := tenantID + "|"
	for k, a := range e.accounts {
		if len(k) <= len(prefix) || k[:len(prefix)] != prefix {
			continue
		}
		for _, tr := range a.TaxRemittances {
			out = append(out, MemberTaxRemittance{MemberID: k[len(prefix):], TaxRemittance: tr})
		}
	}
	return out
}

// Contribute applies the 60/40 contingent/retirement split atomically
// with the caller's ledger posting: the source-account binding is
// validated BEFORE the posting (a mixed/mismatched source never reaches
// the ledger), post runs while the engine lock is held, so a posting
// failure leaves the account untouched (fail-closed money path) and a
// validated contribution can never be lost after the cash leg posts.
func (e *Engine) Contribute(tenantID, memberID string, amount Cents, at time.Time, src Source, post func() error) (Account, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, ok := e.accounts[key(tenantID, memberID)]
	if !ok {
		return Account{}, ErrNoAccount
	}
	if amount <= 0 {
		return Account{}, ErrNonPositive
	}
	if !src.Empty() {
		if err := src.Validate(); err != nil {
			return Account{}, err
		}
	}
	if err := a.checkSource(src); err != nil {
		return Account{}, err
	}
	if post != nil {
		if err := post(); err != nil {
			return Account{}, err
		}
	}
	a.bindSource(src)
	a.Contribute(amount, at)
	persist.Save(e.sink, kindAccount, tenantID, memberID, accountState{TenantID: tenantID, MemberID: memberID, Account: *a})
	return *a, nil
}

// Withdraw pays out of the contingent balance under the engine rules
// (6-month holding + rolling-year cap + early-withdrawal tax, enforced by
// Account.Withdraw). Rules are probed on a copy first; post then runs
// under the same lock; only a successful posting commits the withdrawal —
// a ledger failure leaves the account untouched and a rule violation
// never reaches the ledger. earlyTaxRateMille is resolved by the caller
// from internal/regx (policy-configurable).
func (e *Engine) Withdraw(tenantID, memberID string, amount Cents, at time.Time, earlyTaxRateMille int64, post func() error) (Account, TaxRemittance, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, ok := e.accounts[key(tenantID, memberID)]
	if !ok {
		return Account{}, TaxRemittance{}, ErrNoAccount
	}
	probe := *a
	if _, err := probe.Withdraw(amount, at, earlyTaxRateMille); err != nil {
		return Account{}, TaxRemittance{}, err
	}
	if post != nil {
		if err := post(); err != nil {
			return Account{}, TaxRemittance{}, err
		}
	}
	// Cannot fail: the probe validated identical state under this lock.
	tr, _ := a.Withdraw(amount, at, earlyTaxRateMille)
	persist.Save(e.sink, kindAccount, tenantID, memberID, accountState{TenantID: tenantID, MemberID: memberID, Account: *a})
	return *a, tr, nil
}

// RecordRetirementNotice records the member's 1-month pre-retirement
// notice (required before any retirement sub-balance withdrawal).
func (e *Engine) RecordRetirementNotice(tenantID, memberID string, at time.Time) (Account, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, ok := e.accounts[key(tenantID, memberID)]
	if !ok {
		return Account{}, ErrNoAccount
	}
	a.RecordRetirementNotice(at)
	persist.Save(e.sink, kindAccount, tenantID, memberID, accountState{TenantID: tenantID, MemberID: memberID, Account: *a})
	return *a, nil
}

// WithdrawRetirement pays out of the retirement sub-balance under the
// full rule set (holding, cap, matured 1-month notice, early-withdrawal
// tax) with the same probe-then-post atomicity as Withdraw.
func (e *Engine) WithdrawRetirement(tenantID, memberID string, amount Cents, at time.Time, earlyTaxRateMille int64, post func() error) (Account, TaxRemittance, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, ok := e.accounts[key(tenantID, memberID)]
	if !ok {
		return Account{}, TaxRemittance{}, ErrNoAccount
	}
	probe := *a
	if _, err := probe.WithdrawRetirement(amount, at, earlyTaxRateMille); err != nil {
		return Account{}, TaxRemittance{}, err
	}
	if post != nil {
		if err := post(); err != nil {
			return Account{}, TaxRemittance{}, err
		}
	}
	tr, _ := a.WithdrawRetirement(amount, at, earlyTaxRateMille)
	persist.Save(e.sink, kindAccount, tenantID, memberID, accountState{TenantID: tenantID, MemberID: memberID, Account: *a})
	return *a, tr, nil
}

// LinkTaxLedgerRef binds one early-withdrawal tax remittance record to the
// ledger entry reference that withheld the tax at payout (Wave 9
// withholding-at-payout). The service layer calls it right after a
// successful withdrawal so the compliance record reconciles with the
// journal (gross = net to member + withheld tax in fcy-tax-payable).
// Idempotent: re-linking the same reference is a no-op.
func (e *Engine) LinkTaxLedgerRef(tenantID, memberID, taxID, ref string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, ok := e.accounts[key(tenantID, memberID)]
	if !ok {
		return ErrNoAccount
	}
	for i := range a.TaxRemittances {
		if a.TaxRemittances[i].ID == taxID {
			if a.TaxRemittances[i].LedgerRef != ref {
				a.TaxRemittances[i].LedgerRef = ref
				persist.Save(e.sink, kindAccount, tenantID, memberID, accountState{TenantID: tenantID, MemberID: memberID, Account: *a})
			}
			return nil
		}
	}
	return ErrNoTaxRemittance
}

// MarkTaxRemitted confirms the PFC remitted one early-withdrawal tax
// record to the tax authority. Idempotent: re-marking an already remitted
// record is a no-op read-back.
func (e *Engine) MarkTaxRemitted(tenantID, memberID, taxID string, at time.Time) (TaxRemittance, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	a, ok := e.accounts[key(tenantID, memberID)]
	if !ok {
		return TaxRemittance{}, ErrNoAccount
	}
	for i := range a.TaxRemittances {
		if a.TaxRemittances[i].ID == taxID {
			if !a.TaxRemittances[i].Remitted {
				a.TaxRemittances[i].Remitted = true
				a.TaxRemittances[i].RemittedAt = at
				persist.Save(e.sink, kindAccount, tenantID, memberID, accountState{TenantID: tenantID, MemberID: memberID, Account: *a})
			}
			return a.TaxRemittances[i], nil
		}
	}
	return TaxRemittance{}, ErrNoTaxRemittance
}

// InitiateReturn records the start of a BR-22 return for an uncreditable
// contribution. post (the ledger leg of the return) runs under the engine
// lock, so a posting failure leaves no half-recorded return. Duplicate
// refs are rejected with ErrReturnExists — the HTTP/activity layers turn
// that into read-back idempotency.
func (e *Engine) InitiateReturn(tenantID, ref string, amount Cents, at time.Time, post func() error) (Return, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ref == "" {
		return Return{}, ErrBadRef
	}
	if amount <= 0 {
		return Return{}, ErrNonPositive
	}
	k := key(tenantID, ref)
	if _, ok := e.returns[k]; ok {
		return Return{}, ErrReturnExists
	}
	if post != nil {
		if err := post(); err != nil {
			return Return{}, err
		}
	}
	ret := &Return{Ref: ref, TenantID: tenantID, AmountCents: amount, State: ReturnInitiated, InitiatedAt: at}
	e.returns[k] = ret
	persist.Save(e.sink, kindReturn, tenantID, ref, ret)
	return *ret, nil
}

// Return fetches one return by reference (read-back idempotency probe).
func (e *Engine) Return(tenantID, ref string) (Return, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ret, ok := e.returns[key(tenantID, ref)]
	if !ok {
		return Return{}, false
	}
	return *ret, true
}

// Returns lists the tenant's returns (report rendition source).
func (e *Engine) Returns(tenantID string) []Return {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []Return{}
	for _, ret := range e.returns {
		if ret.TenantID == tenantID {
			out = append(out, *ret)
		}
	}
	return out
}

// MarkReturned confirms a return completed inside the 48-hour window.
func (e *Engine) MarkReturned(tenantID, ref string, at time.Time) (Return, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ret, ok := e.returns[key(tenantID, ref)]
	if !ok {
		return Return{}, ErrNoReturn
	}
	ret.State = ReturnReturned
	ret.ReturnedAt = at
	persist.Save(e.sink, kindReturn, tenantID, ref, ret)
	return *ret, nil
}
