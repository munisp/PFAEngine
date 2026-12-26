package ispo

// Wave 15 (Track C) ISPO engine tests: kind validation, one-active
// supersede, FIXED/SCHEDULE_LINKED generation (stub payroll source +
// unwired data-gap fail-closed), execution boundaries (full / partial /
// zero / late / data-gap recovery), waiver dual control, compliance
// math, ledger posting idempotency, and the persistence write-through /
// DB-wins Restore contract.

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
)

func koboPtr(n int64) *money.Kobo {
	k := money.Kobo(n)
	return &k
}

// stubPayroll is the test PayrollSource: per-ref grosses plus an optional
// error to exercise the fail-closed path.
type stubPayroll struct {
	gross map[string]money.Kobo // ref -> gross (absent = no data)
	err   error
}

func (s stubPayroll) PeriodGrossKobo(ctx context.Context, tenant, ref, period string) (money.Kobo, bool, error) {
	if s.err != nil {
		return 0, false, s.err
	}
	g, ok := s.gross[ref]
	return g, ok, nil
}

func fixedInput(employer string, amount int64) RegisterInstrumentInput {
	return RegisterInstrumentInput{
		EmployerID: employer, IssuerRef: "SO-2026-001", Kind: FixedAmount,
		AmountKobo:    koboPtr(amount),
		SignedOn:      time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		EffectiveFrom: time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC),
		RegisteredBy:  "registrar@pfa",
	}
}

func TestRegisterKindValidation(t *testing.T) {
	e := NewEngine()
	// FIXED_AMOUNT without amount.
	if _, _, err := e.RegisterInstrument("t", RegisterInstrumentInput{
		EmployerID: "emp", IssuerRef: "SO-1", Kind: FixedAmount,
		SignedOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveFrom: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	}); !errors.Is(err, ErrBadKind) {
		t.Fatalf("FIXED without amount err = %v", err)
	}
	// FIXED_AMOUNT with a payroll ref.
	if _, _, err := e.RegisterInstrument("t", RegisterInstrumentInput{
		EmployerID: "emp", IssuerRef: "SO-1", Kind: FixedAmount, AmountKobo: koboPtr(1),
		PayrollScheduleRef: "sch-1",
		SignedOn:           time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveFrom: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	}); !errors.Is(err, ErrBadKind) {
		t.Fatalf("FIXED with payroll ref err = %v", err)
	}
	// SCHEDULE_LINKED without ref.
	if _, _, err := e.RegisterInstrument("t", RegisterInstrumentInput{
		EmployerID: "emp", IssuerRef: "SO-1", Kind: ScheduleLinked,
		SignedOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveFrom: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	}); !errors.Is(err, ErrBadKind) {
		t.Fatalf("SCHEDULE_LINKED without ref err = %v", err)
	}
	// SCHEDULE_LINKED with an amount.
	if _, _, err := e.RegisterInstrument("t", RegisterInstrumentInput{
		EmployerID: "emp", IssuerRef: "SO-1", Kind: ScheduleLinked, AmountKobo: koboPtr(5),
		PayrollScheduleRef: "sch-1",
		SignedOn:           time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveFrom: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	}); !errors.Is(err, ErrBadKind) {
		t.Fatalf("SCHEDULE_LINKED with amount err = %v", err)
	}
	// Unknown kind.
	if _, _, err := e.RegisterInstrument("t", RegisterInstrumentInput{
		EmployerID: "emp", IssuerRef: "SO-1", Kind: "PERCENTAGE",
		SignedOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveFrom: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	}); !errors.Is(err, ErrBadKind) {
		t.Fatalf("unknown kind err = %v", err)
	}
	// signed_on after effective_from.
	if _, _, err := e.RegisterInstrument("t", RegisterInstrumentInput{
		EmployerID: "emp", IssuerRef: "SO-1", Kind: FixedAmount, AmountKobo: koboPtr(1),
		SignedOn: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), EffectiveFrom: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	}); !errors.Is(err, ErrBadDates) {
		t.Fatalf("bad dates err = %v", err)
	}
	// Missing identifiers.
	if _, _, err := e.RegisterInstrument("t", RegisterInstrumentInput{Kind: FixedAmount, AmountKobo: koboPtr(1)}); err == nil {
		t.Fatal("empty employer/issuer accepted")
	}
}

func TestRegisterSupersedesPriorActive(t *testing.T) {
	e := NewEngine()
	first, sup, err := e.RegisterInstrument("t", fixedInput("ondo-state", 100_000))
	if err != nil || sup != nil {
		t.Fatalf("first register = %v, superseded %v", err, sup)
	}
	second, sup, err := e.RegisterInstrument("t", fixedInput("ondo-state", 200_000))
	if err != nil {
		t.Fatal(err)
	}
	if sup == nil || sup.ID != first.ID || sup.Status != Revoked || sup.RevokedOn == nil {
		t.Fatalf("superseded = %+v", sup)
	}
	if second.Status != Active {
		t.Fatalf("second status = %s", second.Status)
	}
	// Exactly one ACTIVE per employer; history retained.
	var actives int
	for _, i := range e.Instruments("t", "ondo-state") {
		if i.Status == Active {
			actives++
		}
	}
	if actives != 1 || len(e.Instruments("t", "ondo-state")) != 2 {
		t.Fatalf("actives=%d total=%d", actives, len(e.Instruments("t", "ondo-state")))
	}
	// A different employer is untouched.
	if _, _, err := e.RegisterInstrument("t", fixedInput("lagos-state", 50_000)); err != nil {
		t.Fatal(err)
	}
	if got := e.Instruments("t", "lagos-state"); len(got) != 1 || got[0].Status != Active {
		t.Fatalf("lagos = %+v", got)
	}
}

func TestSuspendRevoke(t *testing.T) {
	e := NewEngine()
	inst, _, _ := e.RegisterInstrument("t", fixedInput("emp", 100_000))
	// Suspended instruments do not generate.
	if _, err := e.Suspend("t", inst.ID); err != nil {
		t.Fatal(err)
	}
	res, err := e.GeneratePeriod(context.Background(), "t", "2026-02")
	if err != nil || res.Instruments != 0 || res.Generated != 0 {
		t.Fatalf("suspended generation = %+v, %v", res, err)
	}
	// Re-suspend rejected; revoke allowed from SUSPENDED.
	if _, err := e.Suspend("t", inst.ID); !errors.Is(err, ErrNotActive) {
		t.Fatalf("re-suspend err = %v", err)
	}
	rev, err := e.Revoke("t", inst.ID)
	if err != nil || rev.Status != Revoked || rev.RevokedOn == nil {
		t.Fatalf("revoke = %+v, %v", rev, err)
	}
	// Terminal revoke rejected.
	if _, err := e.Revoke("t", inst.ID); !errors.Is(err, ErrNotActive) {
		t.Fatalf("re-revoke err = %v", err)
	}
	if _, err := e.Suspend("t", "ispo-999"); !errors.Is(err, ErrInstrumentNotFound) {
		t.Fatalf("unknown suspend err = %v", err)
	}
}

func TestGenerateFixedAndIdempotent(t *testing.T) {
	e := NewEngine()
	if _, err := e.GeneratePeriod(context.Background(), "t", "2026-13"); !errors.Is(err, ErrBadPeriod) {
		t.Fatalf("bad period err = %v", err)
	}
	inst, _, _ := e.RegisterInstrument("t", fixedInput("emp", 750_000))
	res, err := e.GeneratePeriod(context.Background(), "t", "2026-02")
	if err != nil {
		t.Fatal(err)
	}
	if res.Instruments != 1 || res.Generated != 1 || res.SkippedExisting != 0 || res.DataGaps != 0 {
		t.Fatalf("gen = %+v", res)
	}
	d, ok := e.Deduction("t", inst.ID, "2026-02")
	if !ok || d.Status != Expected || d.ExpectedKobo != 750_000 || d.ExecutedKobo != 0 {
		t.Fatalf("deduction = %+v", d)
	}
	// Idempotent re-run.
	res2, err := e.GeneratePeriod(context.Background(), "t", "2026-02")
	if err != nil || res2.Generated != 0 || res2.SkippedExisting != 1 {
		t.Fatalf("re-run = %+v, %v", res2, err)
	}
}

func TestGenerateScheduleLinked(t *testing.T) {
	e := NewEngine()
	e.SetPayroll(stubPayroll{gross: map[string]money.Kobo{"sch-ondo": 1_200_000}})
	inst, _, err := e.RegisterInstrument("t", RegisterInstrumentInput{
		EmployerID: "emp", IssuerRef: "SO-2", Kind: ScheduleLinked, PayrollScheduleRef: "sch-ondo",
		SignedOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveFrom: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.GeneratePeriod(context.Background(), "t", "2026-02")
	if err != nil || res.DataGaps != 0 {
		t.Fatalf("gen = %+v, %v", res, err)
	}
	d, _ := e.Deduction("t", inst.ID, "2026-02")
	if d.ExpectedKobo != 1_200_000 || d.ShortfallReason != "" {
		t.Fatalf("linked deduction = %+v", d)
	}
}

func TestGenerateScheduleLinkedDataGap(t *testing.T) {
	e := NewEngine() // payroll seam deliberately UNWIRED
	inst, _, err := e.RegisterInstrument("t", RegisterInstrumentInput{
		EmployerID: "emp", IssuerRef: "SO-2", Kind: ScheduleLinked, PayrollScheduleRef: "sch-ondo",
		SignedOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveFrom: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.GeneratePeriod(context.Background(), "t", "2026-02")
	if err != nil || res.Generated != 1 || res.DataGaps != 1 {
		t.Fatalf("gen = %+v, %v", res, err)
	}
	d, _ := e.Deduction("t", inst.ID, "2026-02")
	if d.Status != Expected || d.ExpectedKobo != 0 || d.ShortfallReason == "" {
		t.Fatalf("gap deduction = %+v", d)
	}

	// A source ERROR is also fail-closed (data gap), never a crash.
	e2 := NewEngine()
	e2.SetPayroll(stubPayroll{err: errors.New("db down")})
	inst2, _, _ := e2.RegisterInstrument("t", RegisterInstrumentInput{
		EmployerID: "emp", IssuerRef: "SO-2", Kind: ScheduleLinked, PayrollScheduleRef: "sch-ondo",
		SignedOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveFrom: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	})
	res2, err := e2.GeneratePeriod(context.Background(), "t", "2026-02")
	if err != nil || res2.DataGaps != 1 {
		t.Fatalf("err-source gen = %+v, %v", res2, err)
	}
	d2, _ := e2.Deduction("t", inst2.ID, "2026-02")
	if d2.ExpectedKobo != 0 || d2.ShortfallReason == "" {
		t.Fatalf("err-source deduction = %+v", d2)
	}
}

func TestRecordExecutionBoundaries(t *testing.T) {
	inPeriod := time.Date(2026, 2, 20, 12, 0, 0, 0, time.UTC)
	lateTime := time.Date(2026, 3, 1, 0, 0, 0, 1, time.UTC)

	setup := func() (*Engine, Instrument) {
		e := NewEngine()
		e.SetLedger(ledgerswitch.PostgresBackend{Engine: ledger.New()})
		inst, _, _ := e.RegisterInstrument("t", fixedInput("emp", 100_000))
		if _, err := e.GeneratePeriod(context.Background(), "t", "2026-02"); err != nil {
			t.Fatal(err)
		}
		return e, inst
	}

	// Full execution (amount == expected) → EXECUTED, ledger ref set,
	// Dr faac-clearing / Cr contribution-suspense posted once.
	e, inst := setup()
	d, err := e.RecordExecution("t", inst.ID, "2026-02", 100_000, inPeriod)
	if err != nil || d.Status != Executed || d.ExecutedKobo != 100_000 || d.ExecutedAt == nil {
		t.Fatalf("full = %+v, %v", d, err)
	}
	wantRef := ExecutionRef("emp", "2026-02", inst.ID)
	if d.LedgerRef != wantRef {
		t.Fatalf("ledger_ref = %q, want %q", d.LedgerRef, wantRef)
	}
	lg := e.ledgerSnapshot()
	entries := lg.Entries()
	if len(entries) != 1 {
		t.Fatalf("entries = %d", len(entries))
	}
	p := entries[0].Postings
	if p[0].AccountID != FAACClearingAccountID("emp") || p[0].Debit != 100_000 ||
		p[1].AccountID != ContributionSuspenseAccountID("emp") || p[1].Credit != 100_000 {
		t.Fatalf("postings = %+v", p)
	}
	// Idempotent replay: same amount returns the stored row, no repost.
	d2, err := e.RecordExecution("t", inst.ID, "2026-02", 100_000, inPeriod)
	if err != nil || d2.Status != Executed || len(lg.Entries()) != 1 {
		t.Fatalf("replay = %+v, %v entries=%d", d2, err, len(lg.Entries()))
	}
	// Conflicting replay → terminal.
	if _, err := e.RecordExecution("t", inst.ID, "2026-02", 99_000, inPeriod); !errors.Is(err, ErrTerminal) {
		t.Fatalf("conflict err = %v", err)
	}

	// Overpayment (amount > expected) → EXECUTED.
	e, inst = setup()
	if d, err = e.RecordExecution("t", inst.ID, "2026-02", 150_000, inPeriod); err != nil || d.Status != Executed {
		t.Fatalf("overpay = %+v, %v", d, err)
	}

	// Partial → PARTIAL.
	e, inst = setup()
	if d, err = e.RecordExecution("t", inst.ID, "2026-02", 40_000, inPeriod); err != nil || d.Status != Partial {
		t.Fatalf("partial = %+v, %v", d, err)
	}

	// Zero → SHORTFALL with reason, no ledger posting.
	e, inst = setup()
	d, err = e.RecordExecution("t", inst.ID, "2026-02", 0, inPeriod)
	if err != nil || d.Status != Shortfall || d.ShortfallReason == "" || d.LedgerRef != "" {
		t.Fatalf("zero = %+v, %v", d, err)
	}
	if len(e.ledgerSnapshot().Entries()) != 0 {
		t.Fatal("zero execution posted to the ledger")
	}

	// Late (after period end) → SHORTFALL even with full cash; the cash
	// still posts (the money moved).
	e, inst = setup()
	d, err = e.RecordExecution("t", inst.ID, "2026-02", 100_000, lateTime)
	if err != nil || d.Status != Shortfall || d.ShortfallReason != "late execution after period end" {
		t.Fatalf("late = %+v, %v", d, err)
	}
	if d.LedgerRef == "" || len(e.ledgerSnapshot().Entries()) != 1 {
		t.Fatalf("late cash not posted: %+v", d)
	}

	// Unknown deduction / negative amount / bad period.
	e, inst = setup()
	if _, err := e.RecordExecution("t", inst.ID, "2026-03", 1, inPeriod); !errors.Is(err, ErrDeductionNotFound) {
		t.Fatalf("missing deduction err = %v", err)
	}
	if _, err := e.RecordExecution("t", inst.ID, "2026-02", -1, inPeriod); !errors.Is(err, ErrBadAmount) {
		t.Fatalf("negative err = %v", err)
	}
	if _, err := e.RecordExecution("t", inst.ID, "26-02", 1, inPeriod); !errors.Is(err, ErrBadPeriod) {
		t.Fatalf("bad period err = %v", err)
	}
}

func TestRecordExecutionDataGapRecovery(t *testing.T) {
	// A SCHEDULE_LINKED data-gap row (expected=0) that later receives
	// cash is EXECUTED — any positive remittance covers the unknown
	// expectation.
	e := NewEngine()
	e.SetLedger(ledgerswitch.PostgresBackend{Engine: ledger.New()})
	inst, _, _ := e.RegisterInstrument("t", RegisterInstrumentInput{
		EmployerID: "emp", IssuerRef: "SO-2", Kind: ScheduleLinked, PayrollScheduleRef: "sch-x",
		SignedOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveFrom: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
	})
	if _, err := e.GeneratePeriod(context.Background(), "t", "2026-02"); err != nil {
		t.Fatal(err)
	}
	d, err := e.RecordExecution("t", inst.ID, "2026-02", 90_000, time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC))
	if err != nil || d.Status != Executed || d.ExecutedKobo != 90_000 {
		t.Fatalf("gap recovery = %+v, %v", d, err)
	}
}

func TestWaiveDualControl(t *testing.T) {
	e := NewEngine()
	inst, _, _ := e.RegisterInstrument("t", fixedInput("emp", 100_000))
	if _, err := e.GeneratePeriod(context.Background(), "t", "2026-02"); err != nil {
		t.Fatal(err)
	}
	inPeriod := time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)
	if _, err := e.RecordExecution("t", inst.ID, "2026-02", 0, inPeriod); err != nil {
		t.Fatal(err)
	}
	// Registrar cannot waive their own shortfall (PCC maker-checker).
	if _, err := e.Waive("t", inst.ID, "2026-02", "registrar@pfa", "ok"); !errors.Is(err, ErrDualControl) {
		t.Fatalf("self-waive err = %v", err)
	}
	// Reason required.
	if _, err := e.Waive("t", inst.ID, "2026-02", "ops@pfa", "  "); !errors.Is(err, ErrReasonRequired) {
		t.Fatalf("reason err = %v", err)
	}
	// A different staff member waives.
	d, err := e.Waive("t", inst.ID, "2026-02", "ops@pfa", "FAAC allocation delayed by federation account")
	if err != nil || d.Status != Waived || d.WaivedBy != "ops@pfa" || d.ShortfallReason == "" {
		t.Fatalf("waive = %+v, %v", d, err)
	}
	// Terminal: re-waive rejected.
	if _, err := e.Waive("t", inst.ID, "2026-02", "other@pfa", "again"); !errors.Is(err, ErrTerminal) {
		t.Fatalf("re-waive err = %v", err)
	}
	// Cannot waive an EXPECTED row.
	if _, err := e.GeneratePeriod(context.Background(), "t", "2026-03"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Waive("t", inst.ID, "2026-03", "ops@pfa", "early"); !errors.Is(err, ErrTerminal) {
		t.Fatalf("waive EXPECTED err = %v", err)
	}
}

func TestComplianceReportMath(t *testing.T) {
	e := NewEngine()
	inst, _, _ := e.RegisterInstrument("t", fixedInput("emp", 100_000))
	// No rows → vacuous 1000.
	rep, err := e.ComplianceReport("t", "emp", "", "")
	if err != nil || rep.Periods != 0 || rep.ComplianceMille != 1000 {
		t.Fatalf("empty = %+v", rep)
	}
	inPeriod := func(p string) time.Time {
		return time.Date(2026, time.Month(mustMonth(p)), 15, 0, 0, 0, 0, time.UTC)
	}
	periods := []string{"2026-01", "2026-02", "2026-03", "2026-04", "2026-05"}
	for _, p := range periods {
		if _, err := e.GeneratePeriod(context.Background(), "t", p); err != nil {
			t.Fatal(err)
		}
	}
	// EXECUTED, PARTIAL, SHORTFALL, WAIVED, EXPECTED.
	if _, err := e.RecordExecution("t", inst.ID, "2026-01", 100_000, inPeriod("2026-01")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordExecution("t", inst.ID, "2026-02", 40_000, inPeriod("2026-02")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordExecution("t", inst.ID, "2026-03", 0, inPeriod("2026-03")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Waive("t", inst.ID, "2026-04", "ops@pfa", "test"); !errors.Is(err, ErrTerminal) {
		t.Fatalf("waive EXPECTED err = %v", err)
	}
	if _, err := e.RecordExecution("t", inst.ID, "2026-04", 10_000, inPeriod("2026-04")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Waive("t", inst.ID, "2026-04", "ops@pfa", "restructured"); err != nil {
		t.Fatal(err)
	}
	rep, err = e.ComplianceReport("t", "emp", "2026-01", "2026-05")
	if err != nil {
		t.Fatal(err)
	}
	// periods=5 (EXPECTED counts as a row), denom = 1 exec + 1 partial +
	// 1 shortfall = 3; mille = 1000*(2*1+1)/(2*3) = 500.
	if rep.Periods != 5 || rep.Executed != 1 || rep.Partial != 1 || rep.Shortfall != 1 || rep.Waived != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if rep.ComplianceMille != 500 {
		t.Fatalf("mille = %d, want 500", rep.ComplianceMille)
	}
	// Range filter: only the executed period.
	rep, err = e.ComplianceReport("t", "emp", "2026-01", "2026-01")
	if err != nil || rep.Periods != 1 || rep.ComplianceMille != 1000 {
		t.Fatalf("ranged = %+v, %v", rep, err)
	}
	// Only shortfalls → 0.
	rep, err = e.ComplianceReport("t", "emp", "2026-03", "2026-03")
	if err != nil || rep.ComplianceMille != 0 {
		t.Fatalf("shortfall-only = %+v, %v", rep, err)
	}
	// Bad range.
	if _, err := e.ComplianceReport("t", "emp", "2026-13", ""); !errors.Is(err, ErrBadPeriod) {
		t.Fatalf("bad range err = %v", err)
	}
}

func mustMonth(p string) int {
	var m int
	_, _ = time.Parse("2006-01", p)
	if n, err := strconv.Atoi(p[5:7]); err == nil {
		m = n
	}
	return m
}

// fakeRepo captures write-through saves and feeds Restore.
type fakeRepo struct {
	instruments []Instrument
	deductions  []Deduction
	savedI      int
	savedD      int
}

func (f *fakeRepo) SaveInstrument(ctx context.Context, i Instrument) error {
	f.savedI++
	f.instruments = append(f.instruments, i)
	return nil
}
func (f *fakeRepo) LoadInstruments(ctx context.Context, tenant string) ([]Instrument, error) {
	return f.instruments, nil
}
func (f *fakeRepo) SaveDeduction(ctx context.Context, d Deduction) error {
	f.savedD++
	f.deductions = append(f.deductions, d)
	return nil
}
func (f *fakeRepo) LoadDeductions(ctx context.Context, tenant string) ([]Deduction, error) {
	return f.deductions, nil
}

func TestWriteThroughAndRestore(t *testing.T) {
	repo := &fakeRepo{}
	e := NewEngine()
	e.SetRepo(repo)
	inst, sup, err := e.RegisterInstrument("t", fixedInput("emp", 100_000))
	if err != nil || sup != nil {
		t.Fatal(err)
	}
	if _, err := e.GeneratePeriod(context.Background(), "t", "2026-02"); err != nil {
		t.Fatal(err)
	}
	d, err := e.RecordExecution("t", inst.ID, "2026-02", 50_000, time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if repo.savedI != 1 || repo.savedD != 2 {
		t.Fatalf("write-through counts i=%d d=%d", repo.savedI, repo.savedD)
	}

	// DB-wins Restore: a fresh engine rehydrates from the repo.
	e2 := NewEngine()
	e2.SetRepo(repo)
	if err := e2.Restore(context.Background(), "t"); err != nil {
		t.Fatal(err)
	}
	if !e2.Restored("t") {
		t.Fatal("not restored")
	}
	i2, ok := e2.Instrument("t", inst.ID)
	if !ok || i2.Status != Active || i2.Kind != FixedAmount || i2.AmountKobo == nil || *i2.AmountKobo != 100_000 {
		t.Fatalf("restored instrument = %+v", i2)
	}
	d2, ok := e2.Deduction("t", inst.ID, "2026-02")
	if !ok || d2.Status != d.Status || d2.ExecutedKobo != 50_000 {
		t.Fatalf("restored deduction = %+v", d2)
	}
	// The id counter advances past restored ids (no collision on the
	// next registration).
	nxt, _, err := e2.RegisterInstrument("t", fixedInput("emp", 200_000))
	if err != nil || nxt.ID == inst.ID {
		t.Fatalf("post-restore register = %+v, %v", nxt, err)
	}
	// Nil repo Restore is a no-op.
	if err := NewEngine().Restore(context.Background(), "t"); err != nil {
		t.Fatal(err)
	}
}

func TestNilSafeSeams(t *testing.T) {
	e := NewEngine() // no repo, no payroll, no ledger
	inst, _, err := e.RegisterInstrument("t", fixedInput("emp", 10_000))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.GeneratePeriod(context.Background(), "t", "2026-02"); err != nil {
		t.Fatal(err)
	}
	// No ledger sink: the transition still happens, ledger_ref empty.
	d, err := e.RecordExecution("t", inst.ID, "2026-02", 10_000, time.Date(2026, 2, 5, 0, 0, 0, 0, time.UTC))
	if err != nil || d.Status != Executed || d.LedgerRef != "" {
		t.Fatalf("ledger-less execution = %+v, %v", d, err)
	}
}
