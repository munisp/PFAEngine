package autopay

// Wave 13 (Track D) engine coverage: schedule math for every frequency,
// the ₦100 mandate floor, lifecycle transitions, due-plan selection,
// idempotent run records, the 3-consecutive-failure auto-pause (and the
// RAIL_UNCONFIGURED exemption), settlement resets, and DB-wins restore.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

var t0 = time.Date(2026, 1, 15, 9, 30, 0, 0, time.UTC) // a Thursday

func intp(v int) *int { return &v }

func TestNextRunAfterDaily(t *testing.T) {
	got := NextRunAfter(Daily, nil, nil, t0)
	want := time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("daily next = %v, want %v", got, want)
	}
	// Month boundary.
	got = NextRunAfter(Daily, nil, nil, time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC))
	if want := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("daily across month = %v, want %v", got, want)
	}
}

func TestNextRunAfterWeekly(t *testing.T) {
	// t0 is Thursday (weekday 4); next Friday (5) is tomorrow.
	if got, want := NextRunAfter(Weekly, intp(5), nil, t0), time.Date(2026, 1, 16, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("weekly fri = %v, want %v", got, want)
	}
	// Same-day weekday rolls a full week forward (strictly after).
	if got, want := NextRunAfter(Weekly, intp(4), nil, t0), time.Date(2026, 1, 22, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("weekly same-day = %v, want %v", got, want)
	}
	// Sunday (0) from Thursday.
	if got, want := NextRunAfter(Weekly, intp(0), nil, t0), time.Date(2026, 1, 18, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("weekly sun = %v, want %v", got, want)
	}
}

func TestNextRunAfterMonthly(t *testing.T) {
	// monthday after today stays in the same month.
	if got, want := NextRunAfter(Monthly, nil, intp(20), t0), time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("monthly same-month = %v, want %v", got, want)
	}
	// monthday on/before today rolls to next month.
	if got, want := NextRunAfter(Monthly, nil, intp(15), t0), time.Date(2026, 2, 15, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("monthly next-month = %v, want %v", got, want)
	}
	// The 31st clamps to the month length instead of drifting: a Jan-31
	// mandate debits Feb 28 (2026 is not a leap year).
	jan31 := time.Date(2026, 1, 31, 8, 0, 0, 0, time.UTC)
	if got, want := NextRunAfter(Monthly, nil, intp(31), jan31), time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("monthly clamp feb = %v, want %v", got, want)
	}
	// ... and returns to the 31st in March (per-month clamp, not sticky).
	feb28 := time.Date(2026, 2, 28, 8, 0, 0, 0, time.UTC)
	if got, want := NextRunAfter(Monthly, nil, intp(31), feb28), time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("monthly clamp mar = %v, want %v", got, want)
	}
}

func TestCreatePlanValidation(t *testing.T) {
	e := NewEngine()
	// Below the ₦100 floor.
	if _, err := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: 9999, Frequency: Daily, Rail: "paystack"}, t0); !errors.Is(err, ErrAmountBelowMinimum) {
		t.Fatalf("below floor err = %v", err)
	}
	// Exactly the floor is accepted.
	if _, err := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: MinAmountKobo, Frequency: Daily, Rail: "paystack"}, t0); err != nil {
		t.Fatalf("floor amount: %v", err)
	}
	// Frequency field validation.
	if _, err := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: MinAmountKobo, Frequency: "YEARLY", Rail: "paystack"}, t0); !errors.Is(err, ErrBadFrequency) {
		t.Fatalf("bad frequency err = %v", err)
	}
	if _, err := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: MinAmountKobo, Frequency: Weekly, Rail: "paystack"}, t0); !errors.Is(err, ErrBadWeekday) {
		t.Fatalf("weekly without weekday err = %v", err)
	}
	if _, err := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: MinAmountKobo, Frequency: Weekly, Weekday: intp(7), Rail: "paystack"}, t0); !errors.Is(err, ErrBadWeekday) {
		t.Fatalf("weekday 7 err = %v", err)
	}
	if _, err := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: MinAmountKobo, Frequency: Monthly, Monthday: intp(32), Rail: "paystack"}, t0); !errors.Is(err, ErrBadMonthday) {
		t.Fatalf("monthday 32 err = %v", err)
	}
	if _, err := e.CreatePlan("t1", CreatePlanInput{MemberID: "", AmountKobo: MinAmountKobo, Frequency: Daily, Rail: "paystack"}, t0); !errors.Is(err, ErrMemberRequired) {
		t.Fatalf("missing member err = %v", err)
	}
	if _, err := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: MinAmountKobo, Frequency: Daily, Rail: ""}, t0); !errors.Is(err, ErrMemberRequired) {
		t.Fatalf("missing rail err = %v", err)
	}
}

func TestCreatePlanScheduleAndIDs(t *testing.T) {
	e := NewEngine()
	p1, err := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: money.NGN(100), Frequency: Daily, Rail: "paystack"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if want := t0.AddDate(0, 0, 1).Truncate(24 * time.Hour); !p1.NextRunOn.Equal(want) {
		t.Fatalf("first run = %v, want %v", p1.NextRunOn, want)
	}
	if p1.Status != Active || p1.FailCount != 0 {
		t.Fatalf("plan = %+v", p1)
	}
	// Plan ids are engine-GLOBAL (the rail ref must be unique across
	// tenants): the same id never recurs on another tenant.
	p2, err := e.CreatePlan("t2", CreatePlanInput{MemberID: "m9", AmountKobo: money.NGN(500), Frequency: Weekly, Weekday: intp(1), Rail: "opay"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if p1.ID == p2.ID {
		t.Fatalf("cross-tenant id collision: %q", p1.ID)
	}
	if RunRef(p1.ID, p1.NextRunOn) == RunRef(p2.ID, p1.NextRunOn) {
		t.Fatal("run refs must differ across plans")
	}
}

func TestLifecyclePauseResumeCancel(t *testing.T) {
	e := NewEngine()
	p, _ := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: money.NGN(200), Frequency: Daily, Rail: "nip"}, t0)

	paused, err := e.Pause("t1", p.ID)
	if err != nil || paused.Status != Paused {
		t.Fatalf("pause = %+v, %v", paused, err)
	}
	// Pausing twice is an idempotent no-op.
	if again, err := e.Pause("t1", p.ID); err != nil || again.Status != Paused {
		t.Fatalf("re-pause = %+v, %v", again, err)
	}
	// Not due while paused.
	if due := e.DuePlans("t1", t0.AddDate(0, 0, 30)); len(due) != 0 {
		t.Fatalf("paused plan must not be due: %+v", due)
	}

	// Resume after the schedule lapsed: no catch-up — the next run is
	// strictly after "now" and the fail counter resets.
	later := t0.AddDate(0, 0, 30)
	resumed, err := e.Resume("t1", p.ID, later)
	if err != nil || resumed.Status != Active {
		t.Fatalf("resume = %+v, %v", resumed, err)
	}
	if want := t0.AddDate(0, 0, 31).Truncate(24 * time.Hour); !resumed.NextRunOn.Equal(want) {
		t.Fatalf("resume next run = %v, want %v (missed days skip)", resumed.NextRunOn, want)
	}

	cancelled, err := e.Cancel("t1", p.ID)
	if err != nil || cancelled.Status != Cancelled {
		t.Fatalf("cancel = %+v, %v", cancelled, err)
	}
	// Terminal: pause/resume reject; cancel is idempotent.
	if _, err := e.Pause("t1", p.ID); !errors.Is(err, ErrTerminal) {
		t.Fatalf("pause cancelled err = %v", err)
	}
	if _, err := e.Resume("t1", p.ID, later); !errors.Is(err, ErrTerminal) {
		t.Fatalf("resume cancelled err = %v", err)
	}
	if again, err := e.Cancel("t1", p.ID); err != nil || again.Status != Cancelled {
		t.Fatalf("re-cancel = %+v, %v", again, err)
	}
	if _, err := e.Pause("t1", "ap-404"); !errors.Is(err, ErrPlanNotFound) {
		t.Fatalf("unknown plan err = %v", err)
	}
}

func TestDuePlansAndAdvance(t *testing.T) {
	e := NewEngine()
	// Daily plan first due tomorrow; weekly plan due next Monday.
	daily, _ := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: money.NGN(100), Frequency: Daily, Rail: "paystack"}, t0)
	weekly, _ := e.CreatePlan("t1", CreatePlanInput{MemberID: "m2", AmountKobo: money.NGN(500), Frequency: Weekly, Weekday: intp(1), Rail: "opay"}, t0) // next Mon 2026-01-19

	// Today: nothing due.
	if due := e.DuePlans("t1", t0); len(due) != 0 {
		t.Fatalf("due today = %+v", due)
	}
	// Tomorrow: the daily plan only.
	tomorrow := t0.AddDate(0, 0, 1)
	if due := e.DuePlans("t1", tomorrow); len(due) != 1 || due[0].ID != daily.ID {
		t.Fatalf("due tomorrow = %+v", due)
	}
	// Far future: both due.
	if due := e.DuePlans("t1", t0.AddDate(0, 2, 0)); len(due) != 2 {
		t.Fatalf("due later = %+v", due)
	}
	// Advance: a daily plan moves to the day after asOf.
	adv, err := e.AdvanceNextRun("t1", daily.ID, tomorrow)
	if err != nil {
		t.Fatal(err)
	}
	if want := t0.AddDate(0, 0, 2).Truncate(24 * time.Hour); !adv.NextRunOn.Equal(want) {
		t.Fatalf("advanced = %v, want %v", adv.NextRunOn, want)
	}
	// The weekly plan is untouched.
	if got, _ := e.Plan("t1", weekly.ID); !got.NextRunOn.Equal(time.Date(2026, 1, 19, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("weekly next run moved: %v", got.NextRunOn)
	}
}

func TestRecordRunIdempotent(t *testing.T) {
	e := NewEngine()
	p, _ := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: money.NGN(100), Frequency: Daily, Rail: "paystack"}, t0)
	runOn := p.NextRunOn
	r1, created1, err := e.RecordRun("t1", p.ID, runOn, p.AmountKobo)
	if err != nil || !created1 {
		t.Fatalf("first record = %+v, %v, %v", r1, created1, err)
	}
	if r1.Status != RunInitiated || r1.InstantRef != RunRef(p.ID, runOn) || r1.AmountKobo != p.AmountKobo {
		t.Fatalf("run = %+v", r1)
	}
	// Same plan + due date replays instead of re-recording.
	r2, created2, err := e.RecordRun("t1", p.ID, runOn, p.AmountKobo)
	if err != nil || created2 || r2.InstantRef != r1.InstantRef {
		t.Fatalf("replay = %+v, %v, %v", r2, created2, err)
	}
	// A different due date is a new run.
	if _, created3, err := e.RecordRun("t1", p.ID, runOn.AddDate(0, 0, 1), p.AmountKobo); err != nil || !created3 {
		t.Fatalf("next-day run created = %v, %v", created3, err)
	}
}

func TestAutoPauseAfterThreeFailures(t *testing.T) {
	e := NewEngine()
	p, _ := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: money.NGN(100), Frequency: Daily, Rail: "paystack"}, t0)
	runOn := p.NextRunOn

	fail := func(day int, count bool) Plan {
		rOn := runOn.AddDate(0, 0, day)
		if _, _, err := e.RecordRun("t1", p.ID, rOn, p.AmountKobo); err != nil {
			t.Fatal(err)
		}
		_, upd, err := e.MarkFailed("t1", p.ID, rOn, t0, "rail error", count)
		if err != nil {
			t.Fatal(err)
		}
		return upd
	}

	// A RAIL_UNCONFIGURED failure does NOT count toward auto-pause.
	if upd := fail(0, false); upd.FailCount != 0 || upd.Status != Active {
		t.Fatalf("unconfigured fail must not count: %+v", upd)
	}
	if upd := fail(1, true); upd.FailCount != 1 || upd.Status != Active {
		t.Fatalf("fail 1 = %+v", upd)
	}
	if upd := fail(2, true); upd.FailCount != 2 || upd.Status != Active {
		t.Fatalf("fail 2 = %+v", upd)
	}
	upd := fail(3, true)
	if upd.FailCount != MaxConsecutiveFailures || upd.Status != Paused {
		t.Fatalf("fail 3 must auto-pause: %+v", upd)
	}
	// Paused plans are not due.
	if due := e.DuePlans("t1", t0.AddDate(1, 0, 0)); len(due) != 0 {
		t.Fatalf("auto-paused plan must not be due: %+v", due)
	}
}

func TestMarkSettledResetsFailCount(t *testing.T) {
	e := NewEngine()
	p, _ := e.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: money.NGN(100), Frequency: Daily, Rail: "paystack"}, t0)
	runOn := p.NextRunOn

	// Two failures, then a settlement resets the counter.
	for day := 0; day < 2; day++ {
		rOn := runOn.AddDate(0, 0, day)
		_, _, _ = e.RecordRun("t1", p.ID, rOn, p.AmountKobo)
		_, _, _ = e.MarkFailed("t1", p.ID, rOn, t0, "rail error", true)
	}
	settleOn := runOn.AddDate(0, 0, 2)
	if _, _, err := e.RecordRun("t1", p.ID, settleOn, p.AmountKobo); err != nil {
		t.Fatal(err)
	}
	run, upd, err := e.MarkSettled("t1", p.ID, settleOn, t0)
	if err != nil || run.Status != RunSettled {
		t.Fatalf("settle = %+v, %v", run, err)
	}
	if upd.FailCount != 0 || upd.LastRunAt == nil || upd.Status != Active {
		t.Fatalf("settled plan = %+v", upd)
	}
	// Settling twice is an idempotent no-op.
	if run2, _, err := e.MarkSettled("t1", p.ID, settleOn, t0); err != nil || run2.Status != RunSettled {
		t.Fatalf("re-settle = %+v, %v", run2, err)
	}
	// A settled run never flips to failed.
	if _, _, err := e.MarkFailed("t1", p.ID, settleOn, t0, "late failure", true); !errors.Is(err, ErrRunConflict) {
		t.Fatalf("settled->failed err = %v", err)
	}
	// A failed run never flips to settled.
	failedOn := runOn
	if _, _, err := e.MarkSettled("t1", p.ID, failedOn, t0); !errors.Is(err, ErrRunConflict) {
		t.Fatalf("failed->settled err = %v", err)
	}
	// MarkFailed on an already-failed run is an idempotent no-op (the
	// fail_count must not move twice on replay).
	planBefore, _ := e.Plan("t1", p.ID)
	if _, upd2, err := e.MarkFailed("t1", p.ID, runOn, t0, "rail error", true); err != nil || upd2.FailCount != planBefore.FailCount {
		t.Fatalf("re-fail moved counter: %+v, %v", upd2, err)
	}
}

// fakeRepo captures write-through calls for restore/attach coverage.
type fakeRepo struct {
	plans []Plan
	runs  []Run
}

func (f *fakeRepo) SavePlan(_ context.Context, p Plan) error {
	f.plans = append(f.plans, p)
	return nil
}

func (f *fakeRepo) SaveRun(_ context.Context, r Run) error {
	f.runs = append(f.runs, r)
	return nil
}

func (f *fakeRepo) LoadAll(_ context.Context, tenantID string) ([]Plan, []Run, error) {
	var plans []Plan
	for _, p := range f.plans {
		if p.TenantID == tenantID {
			plans = append(plans, p)
		}
	}
	var runs []Run
	for _, r := range f.runs {
		if r.TenantID == tenantID {
			runs = append(runs, r)
		}
	}
	return plans, runs, nil
}

func TestWriteThroughAndRestore(t *testing.T) {
	repo := &fakeRepo{}
	e1 := NewEngine()
	e1.AttachRepo(repo)
	p, err := e1.CreatePlan("t1", CreatePlanInput{MemberID: "m1", AmountKobo: money.NGN(100), Frequency: Weekly, Weekday: intp(3), Rail: "paystack", RailRef: "tok-1"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e1.RecordRun("t1", p.ID, p.NextRunOn, p.AmountKobo); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e1.MarkSettled("t1", p.ID, p.NextRunOn, t0); err != nil {
		t.Fatal(err)
	}
	if len(repo.plans) == 0 || len(repo.runs) == 0 {
		t.Fatalf("write-through captured plans=%d runs=%d", len(repo.plans), len(repo.runs))
	}

	// A second engine restores DB-wins: the settled run, the plan state,
	// and the id counter (a post-restore CreatePlan never collides).
	e2 := NewEngine()
	e2.AttachRepo(repo)
	if e2.Restored("t1") {
		t.Fatal("not restored before Restore")
	}
	if err := e2.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if !e2.Restored("t1") {
		t.Fatal("restored flag not set")
	}
	got, ok := e2.Plan("t1", p.ID)
	if !ok || got.Status != Active || got.LastRunAt == nil || got.RailRef != "tok-1" {
		t.Fatalf("restored plan = %+v, %v", got, ok)
	}
	run, ok := e2.Run("t1", p.ID, p.NextRunOn)
	if !ok || run.Status != RunSettled {
		t.Fatalf("restored run = %+v, %v", run, ok)
	}
	p2, err := e2.CreatePlan("t1", CreatePlanInput{MemberID: "m2", AmountKobo: money.NGN(100), Frequency: Daily, Rail: "opay"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if p2.ID == p.ID {
		t.Fatalf("post-restore id collision: %q", p2.ID)
	}

	// A nil-repo engine restores as a no-op (in-memory mode).
	bare := NewEngine()
	if err := bare.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
}
