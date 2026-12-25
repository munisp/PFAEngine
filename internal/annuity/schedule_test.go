package annuity

// Wave 13 Track F: withdrawal-schedule engine — kind validation,
// monthday clamp (1–28 so the clamp can never fire), due scan, run
// ledger idempotency, MarkPaid/MarkFailed transitions and the
// auto-pause-at-3-failures policy (mirroring autopay), plus Restore
// DB-wins rehydration.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func schedInput() CreateScheduleInput {
	amount := money.NGN(50_000) // ₦50,000/mo
	return CreateScheduleInput{
		MemberID: "m-1", Kind: FixedAmount, AmountKobo: &amount,
		Monthday: 15, BankRef: "0123456789-GTB",
	}
}

func TestCreateScheduleValidation(t *testing.T) {
	e := NewEngine()
	now := time.Date(2026, 1, 10, 9, 0, 0, 0, time.UTC)
	amount := money.NGN(50_000)
	pct := 5

	cases := []struct {
		name string
		in   CreateScheduleInput
		want error
	}{
		{"missing member", CreateScheduleInput{Kind: FixedAmount, AmountKobo: &amount, Monthday: 15, BankRef: "b"}, ErrMemberRequired},
		{"bad kind", CreateScheduleInput{MemberID: "m", Kind: "YEARLY", AmountKobo: &amount, Monthday: 15, BankRef: "b"}, ErrBadKind},
		{"fixed without amount", CreateScheduleInput{MemberID: "m", Kind: FixedAmount, Monthday: 15, BankRef: "b"}, ErrBadAmount},
		{"fixed zero amount", CreateScheduleInput{MemberID: "m", Kind: FixedAmount, AmountKobo: koboPtr(0), Monthday: 15, BankRef: "b"}, ErrBadAmount},
		{"fixed with pct too", CreateScheduleInput{MemberID: "m", Kind: FixedAmount, AmountKobo: &amount, PctMille: &pct, Monthday: 15, BankRef: "b"}, ErrBadAmount},
		{"pct without pct", CreateScheduleInput{MemberID: "m", Kind: PctBalance, Monthday: 15, BankRef: "b"}, ErrBadPct},
		{"pct zero", CreateScheduleInput{MemberID: "m", Kind: PctBalance, PctMille: intPtr(0), Monthday: 15, BankRef: "b"}, ErrBadPct},
		{"pct over 1000", CreateScheduleInput{MemberID: "m", Kind: PctBalance, PctMille: intPtr(1001), Monthday: 15, BankRef: "b"}, ErrBadPct},
		{"pct with amount too", CreateScheduleInput{MemberID: "m", Kind: PctBalance, PctMille: &pct, AmountKobo: &amount, Monthday: 15, BankRef: "b"}, ErrBadPct},
		{"monthday zero", CreateScheduleInput{MemberID: "m", Kind: FixedAmount, AmountKobo: &amount, Monthday: 0, BankRef: "b"}, ErrBadMonthday},
		{"monthday 29", CreateScheduleInput{MemberID: "m", Kind: FixedAmount, AmountKobo: &amount, Monthday: 29, BankRef: "b"}, ErrBadMonthday},
		{"missing bank ref", CreateScheduleInput{MemberID: "m", Kind: FixedAmount, AmountKobo: &amount, Monthday: 15}, ErrBankRefRequired},
	}
	for _, tc := range cases {
		if _, err := e.CreateSchedule("t1", tc.in, now); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func koboPtr(k money.Kobo) *money.Kobo { return &k }
func intPtr(i int) *int                { return &i }

func TestNextRunAfterMonthdayClamp(t *testing.T) {
	// Monthday is capped at 28, so every month has the day: a schedule
	// running on Jan 31 advances to Feb 28 with no clamping logic.
	cases := []struct {
		monthday int
		from     time.Time
		want     time.Time
	}{
		{28, time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC), time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)},
		{28, time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 28, 0, 0, 0, 0, time.UTC)}, // strictly after
		{10, time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)},
		{10, time.Date(2026, 1, 10, 15, 0, 0, 0, time.UTC), time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC)}, // same day → next month
		{1, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},    // year roll
	}
	for _, tc := range cases {
		if got := NextRunAfter(tc.monthday, tc.from); !got.Equal(tc.want) {
			t.Errorf("NextRunAfter(%d, %v) = %v, want %v", tc.monthday, tc.from, got, tc.want)
		}
	}
}

func TestScheduleAmountFor(t *testing.T) {
	fixed := schedInput()
	s := Schedule{Kind: FixedAmount, AmountKobo: fixed.AmountKobo}
	if got := s.AmountFor(123_456); got != money.NGN(50_000) {
		t.Fatalf("fixed amount = %d", got)
	}
	pct := Schedule{Kind: PctBalance, PctMille: intPtr(5)}
	if got := pct.AmountFor(1_000_000); got != 5000 {
		t.Fatalf("5‰ of ₦10,000 = %d, want 5000", got)
	}
	// Rounding: 5‰ of 1999 kobo = 9.995 → 10 (round half away).
	if got := pct.AmountFor(1999); got != 10 {
		t.Fatalf("5‰ of 1999 = %d, want 10", got)
	}
	// A shrinking pot pays less; a zero balance pays zero.
	if got := pct.AmountFor(0); got != 0 {
		t.Fatalf("zero balance = %d", got)
	}
}

func TestScheduleLifecycleAndDue(t *testing.T) {
	e := NewEngine()
	now := time.Date(2026, 1, 10, 9, 0, 0, 0, time.UTC)
	s, err := e.CreateSchedule("t1", schedInput(), now)
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != "ws-1" || s.Status != ScheduleActive {
		t.Fatalf("schedule = %+v", s)
	}
	// Created Jan 10, monthday 15 → first run Jan 15.
	if !s.NextRunOn.Equal(time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("next_run_on = %v", s.NextRunOn)
	}
	// Due on and after the 15th only; PAUSED schedules are never due.
	if got := e.DueSchedules("t1", time.Date(2026, 1, 14, 23, 0, 0, 0, time.UTC)); len(got) != 0 {
		t.Fatalf("due before monthday: %+v", got)
	}
	if got := e.DueSchedules("t1", time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)); len(got) != 1 {
		t.Fatalf("due on monthday: %+v", got)
	}
	p, err := e.PauseSchedule("t1", s.ID)
	if err != nil || p.Status != SchedulePaused {
		t.Fatalf("pause = %+v, %v", p, err)
	}
	if got := e.DueSchedules("t1", time.Date(2026, 2, 20, 0, 0, 0, 0, time.UTC)); len(got) != 0 {
		t.Fatalf("paused schedule due: %+v", got)
	}
	// Resume on Feb 20 (next_run_on Jan 15 lapsed): re-arms ACTIVE,
	// resets fail counter, advances to the next monthday (Mar 15) —
	// missed months are skipped, never caught up.
	r, err := e.ResumeSchedule("t1", s.ID, time.Date(2026, 2, 20, 9, 0, 0, 0, time.UTC))
	if err != nil || r.Status != ScheduleActive {
		t.Fatalf("resume = %+v, %v", r, err)
	}
	if !r.NextRunOn.Equal(time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("resumed next_run_on = %v, want Mar 15", r.NextRunOn)
	}
	// Cancel is terminal: pause/resume fail, cancel is idempotent.
	c, err := e.CancelSchedule("t1", s.ID)
	if err != nil || c.Status != ScheduleCancelled {
		t.Fatalf("cancel = %+v, %v", c, err)
	}
	if _, err := e.PauseSchedule("t1", s.ID); !errors.Is(err, ErrScheduleTerminal) {
		t.Fatalf("pause cancelled: %v", err)
	}
	if _, err := e.ResumeSchedule("t1", s.ID, now); !errors.Is(err, ErrScheduleTerminal) {
		t.Fatalf("resume cancelled: %v", err)
	}
	if _, err := e.CancelSchedule("t1", s.ID); err != nil {
		t.Fatalf("re-cancel: %v", err)
	}
	if _, err := e.PauseSchedule("t1", "ws-99"); !errors.Is(err, ErrScheduleNotFound) {
		t.Fatalf("pause unknown: %v", err)
	}
}

func TestScheduleRunsAndAutoPause(t *testing.T) {
	e := NewEngine()
	now := time.Date(2026, 1, 15, 6, 53, 0, 0, time.UTC)
	s, err := e.CreateSchedule("t1", schedInput(), time.Date(2026, 1, 10, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	runOn := s.NextRunOn // Jan 15

	// RecordRun is idempotent per (schedule, run_on) — the
	// double-payout guard on job re-run.
	r1, created, err := e.RecordRun("t1", s.ID, runOn, *s.AmountKobo)
	if err != nil || !created {
		t.Fatalf("record = %+v created=%v err=%v", r1, created, err)
	}
	if r1.LedgerRef != "autopay-cal:"+s.ID+"|202601" || r1.Period != "2026-01" || r1.Status != RunInitiated {
		t.Fatalf("run = %+v", r1)
	}
	r2, created, err := e.RecordRun("t1", s.ID, runOn, *s.AmountKobo)
	if err != nil || created || r2.LedgerRef != r1.LedgerRef {
		t.Fatalf("re-record = %+v created=%v err=%v", r2, created, err)
	}

	// MarkFailed counts toward the auto-pause threshold; the third
	// consecutive failure PAUSES the schedule.
	at := now
	for i := 1; i <= MaxConsecutiveFailures; i++ {
		day := runOn.AddDate(0, 0, i-1)
		if i > 1 {
			if _, _, err := e.RecordRun("t1", s.ID, day, *s.AmountKobo); err != nil {
				t.Fatal(err)
			}
		}
		_, upd, err := e.MarkFailed("t1", s.ID, day, at, "bank rejected account", true)
		if err != nil {
			t.Fatal(err)
		}
		if upd.FailCount != i {
			t.Fatalf("fail %d: count = %d", i, upd.FailCount)
		}
		if i < MaxConsecutiveFailures && upd.Status != ScheduleActive {
			t.Fatalf("fail %d: status = %s", i, upd.Status)
		}
		if i == MaxConsecutiveFailures && upd.Status != SchedulePaused {
			t.Fatalf("fail %d: status = %s, want PAUSED", i, upd.Status)
		}
		// Replay: an already-FAILED run is a no-op and never
		// double-counts.
		_, replay, err := e.MarkFailed("t1", s.ID, day, at, "bank rejected account", true)
		if err != nil || replay.FailCount != i {
			t.Fatalf("fail %d replay: count = %d err=%v", i, replay.FailCount, err)
		}
	}

	// A PAID run never flips to FAILED (conflict).
	paidOn := runOn.AddDate(0, 1, 0) // Feb 15
	if _, _, err := e.RecordRun("t1", s.ID, paidOn, *s.AmountKobo); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.MarkPaid("t1", s.ID, paidOn, at); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.MarkFailed("t1", s.ID, paidOn, at, "late failure", true); !errors.Is(err, ErrRunConflict) {
		t.Fatalf("fail after paid: %v", err)
	}
	// MarkPaid resets the counter and stamps last_run_at; idempotent
	// replay.
	ru, upd, err := e.MarkPaid("t1", s.ID, paidOn, at)
	if err != nil || ru.Status != RunPaid || upd.FailCount != 0 || upd.LastRunAt == nil {
		t.Fatalf("mark paid replay = %+v / %+v, %v", ru, upd, err)
	}
	if _, _, err := e.MarkPaid("t1", s.ID, runOn.AddDate(0, 0, 1), at); !errors.Is(err, ErrRunConflict) {
		t.Fatalf("pay after failed: %v", err)
	}

	// Re-arm the auto-paused schedule (staff action after the payout
	// recovered); the PAID run above already reset the counter.
	if _, err := e.ResumeSchedule("t1", s.ID, paidOn.AddDate(0, 0, 1)); err != nil {
		t.Fatal(err)
	}

	// Platform-side failures (countTowardPause=false) never pause.
	if _, _, err := e.RecordRun("t1", s.ID, paidOn.AddDate(0, 1, 0), *s.AmountKobo); err != nil {
		t.Fatal(err)
	}
	_, upd2, err := e.MarkFailed("t1", s.ID, paidOn.AddDate(0, 1, 0), at, "MEMBER_NOT_FOUND", false)
	if err != nil || upd2.FailCount != 0 || upd2.Status == SchedulePaused {
		t.Fatalf("platform failure = %+v, %v", upd2, err)
	}
}

// fakeRepo captures write-through calls and serves Restore.
type fakeRepo struct {
	quotes    []AnnuityQuote
	schedules []Schedule
	runs      []ScheduleRun
	savedQ    int
	savedS    int
	savedR    int
}

func (f *fakeRepo) SaveQuote(_ context.Context, q AnnuityQuote) error {
	f.savedQ++
	return nil
}

func (f *fakeRepo) SaveSchedule(_ context.Context, s Schedule) error {
	f.savedS++
	return nil
}

func (f *fakeRepo) SaveRun(_ context.Context, r ScheduleRun) error {
	f.savedR++
	return nil
}

func (f *fakeRepo) LoadAll(_ context.Context, _ string) ([]AnnuityQuote, []Schedule, []ScheduleRun, error) {
	return f.quotes, f.schedules, f.runs, nil
}

func TestRestoreDBWins(t *testing.T) {
	repo := &fakeRepo{
		quotes: []AnnuityQuote{{
			TenantID: "t1", ID: "aq-7", InsurerName: "AXA Mansard",
			InsurerLicence: "NAICOM-033", ProductName: "RetireSure",
			MinAge: 50, MaxAge: 70, Sex: SexAny,
			MonthlyPerMillion: 6000, Status: QuoteActive,
			EffectiveFrom: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}},
		schedules: []Schedule{{
			TenantID: "t1", ID: "ws-9", MemberID: "m-1", Kind: PctBalance,
			PctMille: intPtr(5), Monthday: 10, BankRef: "ref", Status: ScheduleActive,
			NextRunOn: time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC),
		}},
		runs: []ScheduleRun{{
			TenantID: "t1", ScheduleID: "ws-9",
			RunOn: time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC), Period: "202601",
			Status: RunPaid, LedgerRef: "autopay-cal:ws-9|202601", AmountKobo: 5000,
		}},
	}
	e := NewEngine()
	e.AttachRepo(repo)
	if err := e.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if !e.Restored("t1") {
		t.Fatal("tenant not marked restored")
	}
	q, ok := e.Quote("t1", "aq-7")
	if !ok || q.InsurerName != "AXA Mansard" {
		t.Fatalf("restored quote = %+v", q)
	}
	s, ok := e.Schedule("t1", "ws-9")
	if !ok || s.Kind != PctBalance || *s.PctMille != 5 {
		t.Fatalf("restored schedule = %+v", s)
	}
	if r, ok := e.Run("t1", "ws-9", time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)); !ok || r.Status != RunPaid {
		t.Fatalf("restored run = %+v", r)
	}
	// The id counters advanced past restored ids: new creates never
	// collide with restored rows.
	q2, err := e.RegisterQuote("t1", quoteInput(), time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC))
	if err != nil || q2.ID != "aq-8" {
		t.Fatalf("post-restore quote id = %s, %v", q2.ID, err)
	}
	s2, err := e.CreateSchedule("t1", schedInput(), time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC))
	if err != nil || s2.ID != "ws-10" {
		t.Fatalf("post-restore schedule id = %s, %v", s2.ID, err)
	}
	// Write-through fired for the creates.
	if repo.savedQ != 1 || repo.savedS != 1 {
		t.Fatalf("write-through counts = %d/%d", repo.savedQ, repo.savedS)
	}
	// Nil-repo restore is a no-op.
	bare := NewEngine()
	if err := bare.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if bare.Restored("t1") {
		t.Fatal("nil-repo restore must not mark restored")
	}
}
