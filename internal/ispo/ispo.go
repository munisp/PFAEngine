// Package ispo implements the ISPO (Irrevocable Standing Payment Order)
// register and monthly deduction schedule (Wave 15 Track C).
//
// An ISPO is a standing order signed by an employer — typically a state
// government such as Ondo State under its amended pension law —
// instructing deduction of pension contributions AT SOURCE from its
// allocations (e.g. FAAC) and payment directly to the pension
// infrastructure. This engine is the durable register the platform
// lacked: staff register instruments (one ACTIVE per employer — a
// replacement atomically REVOKES the prior ACTIVE instrument so the
// supersession chain stays auditable), a monthly generation job creates
// EXPECTED deduction rows for every ACTIVE instrument, executions post
// the received cash into the double-entry ledger (Dr
// faac-clearing:{employer} / Cr contribution-suspense:{employer},
// idempotent ref "ispo:{employer}|{period}|{instrument}"), and
// shortfalls are flagged with a reason.
//
// HANDOFF — penalty accrual (do not duplicate here): an ISPO SHORTFALL
// is an employer arrears of a different PROVENANCE, not a different
// charge. This module flags the shortfall (status + reason, surfaced by
// ComplianceReport); the actual PRA 2014 s.11 penalty accrual stays in
// the existing member-svc jobPenaltiesAccrue path, which walks recon
// defaults for the period (internal/penalty is untouched). Consumers
// needing ISPO-provenance arrears read the SHORTFALL rows here and join
// them to the penalty charges by (employer, period).
//
// Money is integer kobo (DA-03). The engine keeps fast in-memory maps
// and writes through to a Repo (internal/store.ISPORepo, backed by
// db/migrations/0035_ispo.sql) on every mutation — best-effort,
// persist.OnError style, never fatal to the hot path; Restore rehydrates
// a tenant with DB-wins-per-row semantics. A nil repo is a safe no-op
// (in-memory mode).
package ispo

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

var (
	// ErrInstrumentNotFound — no instrument under the (tenant, id) pair.
	ErrInstrumentNotFound = errors.New("ispo: instrument not found")
	// ErrDeductionNotFound — no deduction under (tenant, instrument, period).
	ErrDeductionNotFound = errors.New("ispo: deduction not found")
	// ErrBadKind — kind must be FIXED_AMOUNT or SCHEDULE_LINKED, with the
	// matching amount/ref field set and the other clear.
	ErrBadKind = errors.New("ispo: kind must be FIXED_AMOUNT (amount_kobo set) or SCHEDULE_LINKED (payroll_schedule_ref set)")
	// ErrBadDates — signed_on must not be after effective_from.
	ErrBadDates = errors.New("ispo: signed_on must be on or before effective_from")
	// ErrBadPeriod — period must be YYYY-MM.
	ErrBadPeriod = errors.New("ispo: period must be YYYY-MM")
	// ErrNotActive — only an ACTIVE instrument can be suspended/revoked;
	// terminal instruments are immutable history.
	ErrNotActive = errors.New("ispo: instrument is not ACTIVE")
	// ErrTerminal — the deduction is already WAIVED/EXECUTED and cannot
	// transition again (idempotent replays with the same amount return the
	// existing row instead).
	ErrTerminal = errors.New("ispo: deduction is in a terminal state")
	// ErrDualControl — the waiver must not be the registrar (PCC
	// maker-checker dual control).
	ErrDualControl = errors.New("ispo: waver must differ from the registrar (dual control)")
	// ErrReasonRequired — waivers require a recorded reason.
	ErrReasonRequired = errors.New("ispo: waiver reason is required")
	// ErrBadAmount — execution amount must be >= 0.
	ErrBadAmount = errors.New("ispo: amount_kobo must be >= 0")
)

// periodRe validates the YYYY-MM schedule period.
var periodRe = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)

// Kind is the deduction-amount derivation of an instrument.
type Kind string

const (
	// FixedAmount — the standing order deducts a fixed amount per period.
	FixedAmount Kind = "FIXED_AMOUNT"
	// ScheduleLinked — the deduction derives from the employer's payroll
	// schedule gross for the period (PayrollSource seam).
	ScheduleLinked Kind = "SCHEDULE_LINKED"
)

// InstrumentStatus is the standing-order lifecycle.
type InstrumentStatus string

const (
	// Active — the live standing order (at most one per employer).
	Active InstrumentStatus = "ACTIVE"
	// Suspended — staff-suspended (no generation while suspended);
	// reversible by re-registering (which supersedes).
	Suspended InstrumentStatus = "SUSPENDED"
	// Revoked — terminal (superseded by a replacement or staff-revoked).
	Revoked InstrumentStatus = "REVOKED"
)

// DeductionStatus is the monthly deduction lifecycle.
type DeductionStatus string

const (
	// Expected — generated for the period, awaiting execution. A
	// SCHEDULE_LINKED generation with no payroll data lands EXPECTED with
	// expected_kobo=0 and a data_gap shortfall_reason (fail-closed
	// honesty, mirroring the group-life coverage rule).
	Expected DeductionStatus = "EXPECTED"
	// Executed — remitted in full (executed_kobo >= expected_kobo) on time.
	Executed DeductionStatus = "EXECUTED"
	// Partial — some cash remitted but below expectation.
	Partial DeductionStatus = "PARTIAL"
	// Shortfall — zero remittance or late execution: flagged employer
	// arrears of ISPO provenance (penalty accrual stays in
	// jobPenaltiesAccrue — see the package handoff note).
	Shortfall DeductionStatus = "SHORTFALL"
	// Waived — staff waiver under dual control (waver != registrar).
	Waived DeductionStatus = "WAIVED"
)

// Instrument is one irrevocable standing payment order.
type Instrument struct {
	TenantID           string           `json:"tenant_id"`
	ID                 string           `json:"id"`
	EmployerID         string           `json:"employer_id"`
	IssuerRef          string           `json:"issuer_ref"` // standing-order reference
	Kind               Kind             `json:"kind"`
	AmountKobo         *money.Kobo      `json:"amount_kobo,omitempty"`          // FIXED_AMOUNT only
	PayrollScheduleRef string           `json:"payroll_schedule_ref,omitempty"` // SCHEDULE_LINKED only
	Status             InstrumentStatus `json:"status"`
	SignedOn           time.Time        `json:"signed_on"`      // date-only (UTC midnight)
	EffectiveFrom      time.Time        `json:"effective_from"` // date-only (UTC midnight)
	RevokedOn          *time.Time       `json:"revoked_on,omitempty"`
	RegisteredBy       string           `json:"registered_by,omitempty"` // registrar (waiver dual control)
	CreatedAt          time.Time        `json:"created_at"`
	UpdatedAt          time.Time        `json:"updated_at"`
}

// Deduction is one instrument's monthly deduction row (YYYY-MM).
type Deduction struct {
	TenantID        string          `json:"tenant_id"`
	InstrumentID    string          `json:"instrument_id"`
	Period          string          `json:"period"`        // YYYY-MM
	ExpectedKobo    money.Kobo      `json:"expected_kobo"` // 0 = data gap (see Expected)
	ExecutedKobo    money.Kobo      `json:"executed_kobo"`
	Status          DeductionStatus `json:"status"`
	ExecutedAt      *time.Time      `json:"executed_at,omitempty"`
	LedgerRef       string          `json:"ledger_ref,omitempty"`
	ShortfallReason string          `json:"shortfall_reason,omitempty"`
	WaivedBy        string          `json:"waived_by,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
	UpdatedAt       time.Time       `json:"updated_at"`
}

// PayrollSource is the seam that resolves a SCHEDULE_LINKED instrument's
// period deduction from the payroll schedule gross. The Postgres
// implementation is internal/store.ISPORepo.PeriodGrossKobo (reads the
// durable contribution_schedule/contribution tables); tests use stubs.
// has=false means no payroll data exists — the engine then fails CLOSED:
// the deduction is recorded EXPECTED with expected_kobo=0 and a
// data_gap reason, never a vacuous full amount.
type PayrollSource interface {
	// PeriodGrossKobo returns the gross payroll (integer kobo) covered by
	// payroll schedule ref scheduleRef for one YYYY-MM period.
	PeriodGrossKobo(ctx context.Context, tenant, scheduleRef, period string) (gross money.Kobo, has bool, err error)
}

// LedgerSink is the ledger seam the engine posts executed deductions
// through. Wave 19: it IS the switchable ledgerswitch.Backend (kept as an
// alias so existing references keep compiling), so in
// LEDGER_BACKEND=dual/tigerbeetle mode execution postings route to the
// TigerBeetle primary (mirrored into the Postgres shadow by the switch)
// instead of silently landing shadow-only. Ref-idempotency mirrors recon
// (scan Entries for the reference before posting — served from the shadow
// per the switch contract). A nil sink skips the posting (the deduction
// still transitions and ledger_ref stays empty — write-through persistence
// is independent).
type LedgerSink = ledgerswitch.Backend

// FAACClearingAccountID is the asset account the source allocation (e.g.
// FAAC) cash clears through for one employer.
func FAACClearingAccountID(employerID string) string { return "faac-clearing:" + employerID }

// ContributionSuspenseAccountID is the suspense account the deducted
// contribution parks in pending allocation to member RSAs (mirrors the
// recon suspense convention).
func ContributionSuspenseAccountID(employerID string) string {
	return "contribution-suspense:" + employerID
}

// ExecutionRef is the idempotent ledger reference for one deduction
// execution: ispo:{employer}|{period}|{instrument}.
func ExecutionRef(employerID, period, instrumentID string) string {
	return "ispo:" + employerID + "|" + period + "|" + instrumentID
}

// Repo is the durable store contract (db/migrations/0035_ispo.sql; the
// Postgres implementation is internal/store.ISPORepo). All methods are
// ctx-first; a nil concrete repo is a safe no-op (platform nil-safe repo
// convention).
type Repo interface {
	// SaveInstrument upserts one instrument keyed (tenant, id).
	SaveInstrument(ctx context.Context, i Instrument) error
	// LoadInstruments lists a tenant's instruments for boot restore,
	// oldest first.
	LoadInstruments(ctx context.Context, tenantID string) ([]Instrument, error)
	// SaveDeduction upserts one deduction keyed (tenant, instrument, period).
	SaveDeduction(ctx context.Context, d Deduction) error
	// LoadDeductions lists a tenant's deductions for boot restore.
	LoadDeductions(ctx context.Context, tenantID string) ([]Deduction, error)
}

// Engine is the ISPO register + deduction schedule. Write-through to the
// attached Repo on every mutation (best-effort — a repo failure is
// reported via persist.OnError, never fatal); Restore rehydrates per
// tenant, DB-wins.
type Engine struct {
	mu          sync.Mutex
	instruments map[string]map[string]Instrument           // tenant -> id -> instrument
	deductions  map[string]map[string]map[string]Deduction // tenant -> instrumentID -> period -> deduction
	seq         map[string]int                             // tenant -> id counter
	restored    map[string]bool                            // tenant -> Restore ran
	repo        Repo
	payroll     PayrollSource
	lg          LedgerSink
}

// NewEngine returns an empty in-memory register (attach a Repo for
// durability, a PayrollSource for SCHEDULE_LINKED derivation, and a
// LedgerSink for execution postings).
func NewEngine() *Engine {
	return &Engine{
		instruments: map[string]map[string]Instrument{},
		deductions:  map[string]map[string]map[string]Deduction{},
		seq:         map[string]int{},
		restored:    map[string]bool{},
	}
}

// AttachRepo wires the durable write-through repo. Nil-safe: a nil repo
// disables persistence (in-memory mode).
func (e *Engine) AttachRepo(r Repo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.repo = r
}

// SetRepo is an alias for AttachRepo, mirroring the member registry's
// SetRepo wiring in cmd/member-svc.
func (e *Engine) SetRepo(r Repo) { e.AttachRepo(r) }

// SetPayroll wires the PayrollSource seam for SCHEDULE_LINKED
// instruments. Nil-safe: a nil source makes SCHEDULE_LINKED generation
// fail closed with a data_gap reason (never a vacuous amount).
func (e *Engine) SetPayroll(p PayrollSource) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.payroll = p
}

// SetLedger wires the execution-posting sink. Nil-safe: a nil sink skips
// the ledger posting (deduction transitions still persist).
func (e *Engine) SetLedger(l LedgerSink) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lg = l
}

func (e *Engine) repoSnapshot() Repo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.repo
}

func (e *Engine) payrollSnapshot() PayrollSource {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.payroll
}

func (e *Engine) ledgerSnapshot() LedgerSink {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lg
}

// writeThroughInstrument / writeThroughDeduction persist one row
// best-effort in the platform's persist.OnError style: a repo failure is
// reported, never fatal to the hot path. A nil repo is a no-op.
func (e *Engine) writeThroughInstrument(i Instrument) {
	repo := e.repoSnapshot()
	if repo == nil {
		return
	}
	if err := repo.SaveInstrument(context.Background(), i); err != nil {
		persist.OnError(err)
	}
}

func (e *Engine) writeThroughDeduction(d Deduction) {
	repo := e.repoSnapshot()
	if repo == nil {
		return
	}
	if err := repo.SaveDeduction(context.Background(), d); err != nil {
		persist.OnError(err)
	}
}

// dayOf truncates a time to its UTC calendar day (all instrument dates
// are date-only).
func dayOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// RegisterInstrumentInput carries the operator-supplied standing-order
// fields.
type RegisterInstrumentInput struct {
	EmployerID         string
	IssuerRef          string // standing-order reference
	Kind               Kind
	AmountKobo         *money.Kobo // FIXED_AMOUNT only (must be > 0)
	PayrollScheduleRef string      // SCHEDULE_LINKED only
	SignedOn           time.Time   // date-only
	EffectiveFrom      time.Time   // date-only
	RegisteredBy       string      // staff registrar (waiver dual control)
}

// RegisterInstrument registers a new ACTIVE standing order for an
// employer. Exactly one instrument is ACTIVE per employer: any existing
// ACTIVE instrument is atomically REVOKED (superseded — history
// retained, one ACTIVE per employer is an engine invariant, not a DB
// unique index). Validation: employer + issuer ref required; the kind
// fields must match (FIXED_AMOUNT carries amount_kobo > 0 and no payroll
// ref; SCHEDULE_LINKED carries payroll_schedule_ref and no amount);
// signed_on must be on or before effective_from. Returns the new
// instrument plus the superseded one (nil when the employer had no
// active instrument).
func (e *Engine) RegisterInstrument(tenant string, in RegisterInstrumentInput) (Instrument, *Instrument, error) {
	tenant = strings.TrimSpace(tenant)
	in.EmployerID = strings.TrimSpace(in.EmployerID)
	in.IssuerRef = strings.TrimSpace(in.IssuerRef)
	in.PayrollScheduleRef = strings.TrimSpace(in.PayrollScheduleRef)
	if tenant == "" || in.EmployerID == "" || in.IssuerRef == "" {
		return Instrument{}, nil, fmt.Errorf("ispo: tenant, employer_id and issuer_ref are required")
	}
	switch in.Kind {
	case FixedAmount:
		if in.AmountKobo == nil || *in.AmountKobo <= 0 || in.PayrollScheduleRef != "" {
			return Instrument{}, nil, fmt.Errorf("%w (FIXED_AMOUNT needs amount_kobo > 0 and no payroll_schedule_ref)", ErrBadKind)
		}
	case ScheduleLinked:
		if in.PayrollScheduleRef == "" || in.AmountKobo != nil {
			return Instrument{}, nil, fmt.Errorf("%w (SCHEDULE_LINKED needs payroll_schedule_ref and no amount_kobo)", ErrBadKind)
		}
	default:
		return Instrument{}, nil, fmt.Errorf("%w (got %q)", ErrBadKind, in.Kind)
	}
	signed, effective := dayOf(in.SignedOn), dayOf(in.EffectiveFrom)
	if effective.Before(signed) {
		return Instrument{}, nil, fmt.Errorf("%w (signed_on %s, effective_from %s)",
			ErrBadDates, signed.Format("2006-01-02"), effective.Format("2006-01-02"))
	}
	now := time.Now().UTC()

	e.mu.Lock()
	insts := e.instruments[tenant]
	if insts == nil {
		insts = map[string]Instrument{}
		e.instruments[tenant] = insts
	}
	e.seq[tenant]++
	inst := Instrument{
		TenantID: tenant, ID: "ispo-" + strconv.Itoa(e.seq[tenant]),
		EmployerID: in.EmployerID, IssuerRef: in.IssuerRef, Kind: in.Kind,
		AmountKobo: in.AmountKobo, PayrollScheduleRef: in.PayrollScheduleRef,
		Status: Active, SignedOn: signed, EffectiveFrom: effective,
		RegisteredBy: strings.TrimSpace(in.RegisteredBy),
		CreatedAt:    now, UpdatedAt: now,
	}
	// Auto-supersede (revoke) the employer's current ACTIVE instrument.
	var superseded *Instrument
	for id, old := range insts {
		if old.EmployerID == in.EmployerID && old.Status == Active {
			old.Status = Revoked
			revDay := dayOf(now)
			old.RevokedOn = &revDay
			old.UpdatedAt = now
			insts[id] = old
			cp := old
			superseded = &cp
		}
	}
	insts[inst.ID] = inst
	e.mu.Unlock()

	if superseded != nil {
		e.writeThroughInstrument(*superseded)
	}
	e.writeThroughInstrument(inst)
	return inst, superseded, nil
}

// mutateInstrument applies fn to one instrument under the lock and writes
// the result through. requireActive gates suspend/revoke to the ACTIVE
// instrument (terminal instruments are immutable history).
func (e *Engine) mutateInstrument(tenant, id string, requireActive bool, fn func(Instrument) (Instrument, error)) (Instrument, error) {
	e.mu.Lock()
	insts := e.instruments[tenant]
	i, ok := insts[id]
	if !ok {
		e.mu.Unlock()
		return Instrument{}, ErrInstrumentNotFound
	}
	if requireActive && i.Status != Active {
		e.mu.Unlock()
		return i, fmt.Errorf("%w (status %s)", ErrNotActive, i.Status)
	}
	upd, err := fn(i)
	if err != nil {
		e.mu.Unlock()
		return i, err
	}
	upd.UpdatedAt = time.Now().UTC()
	insts[id] = upd
	e.mu.Unlock()
	e.writeThroughInstrument(upd)
	return upd, nil
}

// Suspend staff-suspends the ACTIVE standing order (e.g. employer
// dispute): it stops generating deductions while SUSPENDED. The
// suspension is reversible by registering a replacement (which
// supersedes) — a SUSPENDED instrument cannot be reactivated in place so
// the one-ACTIVE-per-employer invariant always holds by construction.
func (e *Engine) Suspend(tenant, id string) (Instrument, error) {
	return e.mutateInstrument(tenant, id, true, func(i Instrument) (Instrument, error) {
		i.Status = Suspended
		return i, nil
	})
}

// Revoke staff-revokes the ACTIVE or SUSPENDED standing order (terminal
// REVOKED, revoked_on recorded). History is retained.
func (e *Engine) Revoke(tenant, id string) (Instrument, error) {
	return e.mutateInstrument(tenant, id, false, func(i Instrument) (Instrument, error) {
		if i.Status == Revoked {
			return i, fmt.Errorf("%w (status %s)", ErrNotActive, i.Status)
		}
		i.Status = Revoked
		revDay := dayOf(time.Now().UTC())
		i.RevokedOn = &revDay
		return i, nil
	})
}

// Instrument returns one instrument by id.
func (e *Engine) Instrument(tenant, id string) (Instrument, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	i, ok := e.instruments[tenant][id]
	return i, ok
}

// Instruments lists a tenant's standing orders (optionally filtered by
// employerID — empty means all), newest-first.
func (e *Engine) Instruments(tenant, employerID string) []Instrument {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Instrument
	for _, i := range e.instruments[tenant] {
		if employerID == "" || i.EmployerID == employerID {
			out = append(out, i)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].CreatedAt.Equal(out[b].CreatedAt) {
			return out[a].ID > out[b].ID
		}
		return out[a].CreatedAt.After(out[b].CreatedAt)
	})
	return out
}

// activeInstruments lists the tenant's ACTIVE instruments in id order
// (deterministic generation).
func (e *Engine) activeInstruments(tenant string) []Instrument {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Instrument
	for _, i := range e.instruments[tenant] {
		if i.Status == Active {
			out = append(out, i)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

// GenResult summarises one GeneratePeriod run.
type GenResult struct {
	Period          string      `json:"period"`
	Instruments     int         `json:"instruments"`      // ACTIVE instruments considered
	Generated       int         `json:"generated"`        // new EXPECTED deductions
	SkippedExisting int         `json:"skipped_existing"` // idempotent re-run skips
	DataGaps        int         `json:"data_gaps"`        // SCHEDULE_LINKED with no payroll data
	Deductions      []Deduction `json:"deductions"`       // the newly generated rows
}

// GeneratePeriod creates the EXPECTED deduction rows for every ACTIVE
// instrument for one YYYY-MM period. Idempotent: existing rows (any
// status — a re-run never overwrites an executed/waived deduction) are
// counted as skipped_existing. FIXED_AMOUNT instruments derive
// expected_kobo from the standing order; SCHEDULE_LINKED instruments
// resolve the period gross through the PayrollSource seam — an unwired
// source or a miss records expected_kobo=0 with a data_gap
// shortfall_reason (fail-closed, mirroring the group-life coverage
// honesty rule: an unknown payroll is never a vacuous amount).
func (e *Engine) GeneratePeriod(ctx context.Context, tenant, period string) (GenResult, error) {
	period = strings.TrimSpace(period)
	if !periodRe.MatchString(period) {
		return GenResult{}, ErrBadPeriod
	}
	res := GenResult{Period: period}
	payroll := e.payrollSnapshot()
	now := time.Now().UTC()
	var created []Deduction
	for _, inst := range e.activeInstruments(tenant) {
		res.Instruments++
		e.mu.Lock()
		byInst := e.deductions[tenant]
		if byInst == nil {
			byInst = map[string]map[string]Deduction{}
			e.deductions[tenant] = byInst
		}
		rows := byInst[inst.ID]
		if rows == nil {
			rows = map[string]Deduction{}
			byInst[inst.ID] = rows
		}
		if _, exists := rows[period]; exists {
			e.mu.Unlock()
			res.SkippedExisting++
			continue
		}
		d := Deduction{
			TenantID: tenant, InstrumentID: inst.ID, Period: period,
			Status: Expected, CreatedAt: now, UpdatedAt: now,
		}
		switch inst.Kind {
		case FixedAmount:
			d.ExpectedKobo = *inst.AmountKobo
		case ScheduleLinked:
			gross, has, err := payrollGross(ctx, payroll, tenant, inst.PayrollScheduleRef, period)
			switch {
			case err != nil:
				d.ShortfallReason = "data_gap: payroll source failed: " + err.Error()
				res.DataGaps++
			case !has:
				d.ShortfallReason = "data_gap: no payroll data for " + inst.PayrollScheduleRef + " " + period
				res.DataGaps++
			default:
				d.ExpectedKobo = gross
			}
		}
		rows[period] = d
		e.mu.Unlock()
		created = append(created, d)
	}
	for _, d := range created {
		e.writeThroughDeduction(d)
	}
	res.Generated = len(created)
	res.Deductions = created
	return res, nil
}

// payrollGross resolves the SCHEDULE_LINKED period gross through the
// seam. An unwired source is has=false (fail-closed data gap).
func payrollGross(ctx context.Context, src PayrollSource, tenant, ref, period string) (money.Kobo, bool, error) {
	if src == nil {
		return 0, false, nil
	}
	gross, has, err := src.PeriodGrossKobo(ctx, tenant, ref, period)
	if err != nil {
		return 0, false, err
	}
	if !has || gross <= 0 {
		return 0, false, nil
	}
	return gross, true, nil
}

// Deduction returns one deduction row.
func (e *Engine) Deduction(tenant, instrumentID, period string) (Deduction, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	d, ok := e.deductions[tenant][instrumentID][period]
	return d, ok
}

// Deductions lists one instrument's deduction rows in period order.
func (e *Engine) Deductions(tenant, instrumentID string) []Deduction {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Deduction
	for _, d := range e.deductions[tenant][instrumentID] {
		out = append(out, d)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Period < out[b].Period })
	return out
}

// periodEnd returns the last instant of the YYYY-MM period month (UTC).
func periodEnd(period string) time.Time {
	y, _ := strconv.Atoi(period[:4])
	m, _ := strconv.Atoi(period[5:7])
	return time.Date(y, time.Month(m)+1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Nanosecond)
}

// ensureAccounts opens the execution posting accounts idempotently
// (recon convention: tolerate ErrAccountExist — accounts may be
// pre-opened by the deployment).
func ensureAccounts(lg LedgerSink, tenant, employerID string) error {
	for _, a := range []ledger.Account{
		{ID: FAACClearingAccountID(employerID), TenantID: tenant,
			Name: "FAAC source clearing " + employerID, Type: ledger.Asset, Currency: "NGN"},
		{ID: ContributionSuspenseAccountID(employerID), TenantID: tenant,
			Name: "ISPO contribution suspense " + employerID, Type: ledger.Suspense, Currency: "NGN"},
	} {
		if err := lg.OpenAccount(a); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
			return err
		}
	}
	return nil
}

// findEntry mirrors recon: idempotency by reference scan.
func findEntry(lg LedgerSink, ref string) (string, bool) {
	for _, ent := range lg.Entries() {
		if ent.Reference == ref {
			return ent.ID, true
		}
	}
	return "", false
}

// RecordExecution records the cash actually deducted at source for one
// EXPECTED deduction and, when amount > 0, posts it into the ledger:
// Dr faac-clearing:{employer} / Cr contribution-suspense:{employer} with
// the idempotent ref ispo:{employer}|{period}|{instrument} (reposting
// never duplicates: the ref scan mirrors recon). Status: amount >=
// expected (and expected > 0) → EXECUTED; 0 < amount < expected →
// PARTIAL; amount == 0 or execution after the period month → SHORTFALL
// with the reason recorded. A WAIVED/EXECUTED/PARTIAL/SHORTFALL row is
// terminal — an exact replay (same amount) returns the stored row
// unchanged (idempotent), any other mutation returns ErrTerminal.
func (e *Engine) RecordExecution(tenant, instrumentID, period string, amount money.Kobo, at time.Time) (Deduction, error) {
	if amount < 0 {
		return Deduction{}, ErrBadAmount
	}
	if !periodRe.MatchString(period) {
		return Deduction{}, ErrBadPeriod
	}
	at = at.UTC()

	e.mu.Lock()
	insts := e.instruments[tenant]
	inst, ok := insts[instrumentID]
	if !ok {
		e.mu.Unlock()
		return Deduction{}, ErrInstrumentNotFound
	}
	rows := e.deductions[tenant][instrumentID]
	d, ok := rows[period]
	if !ok {
		e.mu.Unlock()
		return Deduction{}, ErrDeductionNotFound
	}
	switch d.Status {
	case Waived, Executed:
		if d.ExecutedKobo == amount {
			e.mu.Unlock()
			return d, nil // idempotent replay
		}
		e.mu.Unlock()
		return d, fmt.Errorf("%w (%s)", ErrTerminal, d.Status)
	case Partial, Shortfall:
		if d.ExecutedKobo == amount {
			e.mu.Unlock()
			return d, nil // idempotent replay
		}
		e.mu.Unlock()
		return d, fmt.Errorf("%w (%s) — record a fresh deduction via the ops flow instead of mutating history", ErrTerminal, d.Status)
	}

	// Transition the EXPECTED row.
	late := at.After(periodEnd(period))
	d.ExecutedKobo = amount
	d.ExecutedAt = &at
	switch {
	case amount == 0:
		d.Status = Shortfall
		d.ShortfallReason = "no remittance received"
	case late:
		d.Status = Shortfall
		d.ShortfallReason = "late execution after period end"
	case d.ExpectedKobo > 0 && amount >= d.ExpectedKobo:
		d.Status = Executed
	case d.ExpectedKobo == 0 && amount > 0:
		// Data-gap row recovered: any positive remittance covers the
		// (unknown) expectation; flag the residual provenance.
		d.Status = Executed
		d.ShortfallReason = ""
	default:
		d.Status = Partial
	}
	rows[period] = d
	e.mu.Unlock()

	// Post the received cash (write-through independent; a ledger
	// failure never rolls the transition back — the row carries
	// ledger_ref only on success so ops can reconcile).
	if amount > 0 {
		if lg := e.ledgerSnapshot(); lg != nil {
			ref := ExecutionRef(inst.EmployerID, period, instrumentID)
			if _, dup := findEntry(lg, ref); !dup {
				if err := ensureAccounts(lg, tenant, inst.EmployerID); err == nil {
					if _, err := lg.Post(tenant,
						"ISPO deduction "+inst.EmployerID+" "+period+" "+instrumentID, ref,
						[]ledger.Posting{
							{AccountID: FAACClearingAccountID(inst.EmployerID), Debit: amount},
							{AccountID: ContributionSuspenseAccountID(inst.EmployerID), Credit: amount},
						}); err != nil {
						persist.OnError(fmt.Errorf("ispo: ledger posting %s: %w", ref, err))
					} else {
						e.mu.Lock()
						if cur, ok := e.deductions[tenant][instrumentID][period]; ok && cur.LedgerRef == "" {
							cur.LedgerRef = ref
							e.deductions[tenant][instrumentID][period] = cur
							d = cur
						}
						e.mu.Unlock()
					}
				} else {
					persist.OnError(fmt.Errorf("ispo: account open %s: %w", ref, err))
				}
			} else {
				e.mu.Lock()
				if cur, ok := e.deductions[tenant][instrumentID][period]; ok && cur.LedgerRef == "" {
					cur.LedgerRef = ref
					e.deductions[tenant][instrumentID][period] = cur
					d = cur
				}
				e.mu.Unlock()
			}
		}
	}
	e.writeThroughDeduction(d)
	return d, nil
}

// Waive staff-waives a SHORTFALL (or the residual of a PARTIAL)
// deduction: the employer is excused for the period with the reason
// recorded. Dual control mirrors the PCC maker-checker rule: the waver
// must differ from the instrument's registrar. Terminal.
func (e *Engine) Waive(tenant, instrumentID, period, waver, reason string) (Deduction, error) {
	waver = strings.TrimSpace(waver)
	reason = strings.TrimSpace(reason)
	if waver == "" {
		return Deduction{}, ErrReasonRequired
	}
	if reason == "" {
		return Deduction{}, ErrReasonRequired
	}
	e.mu.Lock()
	inst, ok := e.instruments[tenant][instrumentID]
	if !ok {
		e.mu.Unlock()
		return Deduction{}, ErrInstrumentNotFound
	}
	rows := e.deductions[tenant][instrumentID]
	d, ok := rows[period]
	if !ok {
		e.mu.Unlock()
		return Deduction{}, ErrDeductionNotFound
	}
	if inst.RegisteredBy != "" && waver == inst.RegisteredBy {
		e.mu.Unlock()
		return d, ErrDualControl
	}
	if d.Status != Shortfall && d.Status != Partial {
		e.mu.Unlock()
		return d, fmt.Errorf("%w (%s) — only SHORTFALL or PARTIAL deductions can be waived", ErrTerminal, d.Status)
	}
	now := time.Now().UTC()
	d.Status = Waived
	d.WaivedBy = waver
	d.ExecutedAt = &now
	d.ShortfallReason = "waived: " + reason
	d.UpdatedAt = now
	rows[period] = d
	e.mu.Unlock()
	e.writeThroughDeduction(d)
	return d, nil
}

// ComplianceReport is the employer's ISPO compliance summary over a
// period range (inclusive, YYYY-MM bounds).
type ComplianceReport struct {
	EmployerID string `json:"employer_id"`
	FromPeriod string `json:"from_period"`
	ToPeriod   string `json:"to_period"`
	// Periods is the count of all deduction rows in the range (any
	// status, EXPECTED included).
	Periods   int `json:"periods"`
	Executed  int `json:"executed"`
	Partial   int `json:"partial"`
	Shortfall int `json:"shortfall"`
	Waived    int `json:"waived"`
	// ComplianceMille is the per-mille compliance score over the
	// UNEXCUSED deductions (denominator = executed + partial + shortfall;
	// WAIVED periods are excused and EXPECTED periods are not yet due, so
	// neither counts against the employer). A full execution scores 1000,
	// a partial half credit (500). A range with no unexcused deductions
	// scores 1000 (vacuous — nothing due).
	ComplianceMille int `json:"compliance_mille"`
}

// ComplianceReport aggregates the employer's deductions across the
// inclusive [fromPeriod, toPeriod] range (YYYY-MM bounds; from may be
// empty for "from the start"). Waived periods are excused (excluded from
// the mille denominator); shortfalls stay visible — they are the ISPO-
// provenance arrears flag the penalty path consumes (see the package
// handoff note).
func (e *Engine) ComplianceReport(tenant, employerID, fromPeriod, toPeriod string) (ComplianceReport, error) {
	if fromPeriod != "" && !periodRe.MatchString(fromPeriod) {
		return ComplianceReport{}, ErrBadPeriod
	}
	if toPeriod != "" && !periodRe.MatchString(toPeriod) {
		return ComplianceReport{}, ErrBadPeriod
	}
	rep := ComplianceReport{EmployerID: employerID, FromPeriod: fromPeriod, ToPeriod: toPeriod}
	e.mu.Lock()
	ids := map[string]bool{}
	for _, i := range e.instruments[tenant] {
		if i.EmployerID == employerID {
			ids[i.ID] = true
		}
	}
	var rows []Deduction
	for id := range ids {
		for _, d := range e.deductions[tenant][id] {
			if (fromPeriod == "" || d.Period >= fromPeriod) && (toPeriod == "" || d.Period <= toPeriod) {
				rows = append(rows, d)
			}
		}
	}
	e.mu.Unlock()
	rep.Periods = len(rows)
	for _, d := range rows {
		switch d.Status {
		case Executed:
			rep.Executed++
		case Partial:
			rep.Partial++
		case Shortfall:
			rep.Shortfall++
		case Waived:
			rep.Waived++
		}
	}
	denom := rep.Executed + rep.Partial + rep.Shortfall
	if denom == 0 {
		rep.ComplianceMille = 1000 // vacuous: nothing due and unexcused
		return rep, nil
	}
	rep.ComplianceMille = (1000 * (2*rep.Executed + rep.Partial)) / (2 * denom)
	return rep, nil
}

// Restore rehydrates the tenant's register and deduction schedule from
// the durable repo at boot with DB-wins-per-row semantics: rows the DB
// holds replace any in-memory entry under the same key (including
// transitions written by another replica), while in-memory entries the
// DB does not know are kept untouched. Idempotent per tenant. A nil repo
// is a no-op.
func (e *Engine) Restore(ctx context.Context, tenant string) error {
	repo := e.repoSnapshot()
	if repo == nil {
		return nil
	}
	insts, err := repo.LoadInstruments(ctx, tenant)
	if err != nil {
		return err
	}
	deds, err := repo.LoadDeductions(ctx, tenant)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	im := e.instruments[tenant]
	if im == nil {
		im = map[string]Instrument{}
		e.instruments[tenant] = im
	}
	for _, i := range insts {
		im[i.ID] = i
		// Keep the id counter ahead of any restored ispo-<n> id so a
		// post-restore registration never collides.
		if n, cerr := strconv.Atoi(strings.TrimPrefix(i.ID, "ispo-")); cerr == nil && n > e.seq[tenant] {
			e.seq[tenant] = n
		}
	}
	dm := e.deductions[tenant]
	if dm == nil {
		dm = map[string]map[string]Deduction{}
		e.deductions[tenant] = dm
	}
	for _, d := range deds {
		rows := dm[d.InstrumentID]
		if rows == nil {
			rows = map[string]Deduction{}
			dm[d.InstrumentID] = rows
		}
		rows[d.Period] = d
	}
	e.restored[tenant] = true
	return nil
}

// Restored reports whether Restore has run for the tenant (lazy
// per-tenant rehydration in the services).
func (e *Engine) Restored(tenant string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restored[tenant]
}
