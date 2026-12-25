package annuity

// schedule.go — Wave 13 Track F (C3): the PROGRAMMED-WITHDRAWAL AUTOPAY
// calendar. A retiree opts into an automatic monthly drawdown payout
// schedule: a FIXED_AMOUNT (kobo) or a PCT_BALANCE (per-mille of the
// RSA balance, e.g. 5‰/mo) paid on a fixed monthday (1–28) to a saved
// bank reference. The scheduler-driven autopay-calendar-run job
// (POST /api/v1/jobs/autopay-calendar-run) executes due schedules
// through the retiree payout ledger path with the idempotent reference
// autopay-cal:{schedule}|{yyyymm}.
//
// Lifecycle and failure policy MIRROR (never import) the autopay
// engine's documented conventions (Wave 13 Track D): statuses ACTIVE /
// PAUSED / CANCELLED; a FAILED run increments the consecutive
// fail_count and 3 consecutive failures AUTO-PAUSE the schedule;
// platform-side prerequisite gaps (missing member / ledger account)
// are recorded FAILED but do NOT count toward the auto-pause
// threshold; missed days are SKIPPED, never caught up — the schedule
// advances to the next occurrence strictly after the run day. Monthday
// is capped at 28 so every month has the day: a "31st" mandate needs
// no clamping logic at all (Jan-31 → Feb-28 can never arise).

import (
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

var (
	// ErrScheduleNotFound — no schedule under the (tenant, id) pair.
	ErrScheduleNotFound = errors.New("annuity: withdrawal schedule not found")
	// ErrBadKind — kind must be FIXED_AMOUNT or PCT_BALANCE.
	ErrBadKind = errors.New("annuity: kind must be FIXED_AMOUNT or PCT_BALANCE")
	// ErrBadAmount — FIXED_AMOUNT schedules require amount_kobo > 0 (and
	// no pct_mille).
	ErrBadAmount = errors.New("annuity: FIXED_AMOUNT requires amount_kobo > 0 and no pct_mille")
	// ErrBadPct — PCT_BALANCE schedules require pct_mille in 1–1000 (and
	// no amount_kobo).
	ErrBadPct = errors.New("annuity: PCT_BALANCE requires pct_mille in 1-1000 and no amount_kobo")
	// ErrBadMonthday — monthday must be 1–28 (every month has the day).
	ErrBadMonthday = errors.New("annuity: monthday must be 1-28")
	// ErrBankRefRequired — the payout bank reference is mandatory.
	ErrBankRefRequired = errors.New("annuity: bank_ref is required")
	// ErrMemberRequired — the schedule must name a member.
	ErrMemberRequired = errors.New("annuity: member_id is required")
	// ErrScheduleTerminal — CANCELLED schedules are immutable history.
	ErrScheduleTerminal = errors.New("annuity: schedule is CANCELLED (terminal)")
	// ErrRunConflict — the run already sits in the opposite terminal
	// state (a paid payout can never silently flip to failed).
	ErrRunConflict = errors.New("annuity: run already in a conflicting terminal state")
	// ErrRunNotFound — no run under (tenant, schedule, run_on).
	ErrRunNotFound = errors.New("annuity: schedule run not found")
)

const (
	// MaxConsecutiveFailures is the auto-pause threshold: this many
	// consecutive payout failures PAUSE the schedule (a payout path
	// that keeps failing — a dead bank ref, an exhausted RSA — needs
	// member/staff action; Resume re-arms it).
	MaxConsecutiveFailures = 3
)

// ScheduleKind is the payout sizing rule.
type ScheduleKind string

const (
	// FixedAmount — pay amount_kobo every month.
	FixedAmount ScheduleKind = "FIXED_AMOUNT"
	// PctBalance — pay pct_mille per-mille (‰) of the RSA balance at
	// run time every month (e.g. 5 = 5‰/mo).
	PctBalance ScheduleKind = "PCT_BALANCE"
)

// ScheduleStatus is the payout mandate lifecycle.
type ScheduleStatus string

const (
	// ScheduleActive — the job pays the schedule when due.
	ScheduleActive ScheduleStatus = "ACTIVE"
	// SchedulePaused — member/staff suspended, or auto-paused after
	// MaxConsecutiveFailures payout failures; Resume re-arms.
	SchedulePaused ScheduleStatus = "PAUSED"
	// ScheduleCancelled — terminal; the schedule is retained as history.
	ScheduleCancelled ScheduleStatus = "CANCELLED"
)

// ScheduleRunStatus is one execution's lifecycle.
type ScheduleRunStatus string

const (
	// RunInitiated — the execution record exists; the ledger posting is
	// being attempted (synchronous in the job).
	RunInitiated ScheduleRunStatus = "INITIATED"
	// RunPaid — the payout ledger entry posted.
	RunPaid ScheduleRunStatus = "PAID"
	// RunFailed — the payout could not be posted (reason recorded).
	RunFailed ScheduleRunStatus = "FAILED"
)

// Schedule is one retiree's automatic monthly drawdown payout calendar.
type Schedule struct {
	TenantID   string         `json:"tenant_id"`
	ID         string         `json:"id"` // ws-<n>
	MemberID   string         `json:"member_id"`
	Kind       ScheduleKind   `json:"kind"`
	AmountKobo *money.Kobo    `json:"amount_kobo,omitempty"` // FIXED_AMOUNT only
	PctMille   *int           `json:"pct_mille,omitempty"`   // PCT_BALANCE only
	Monthday   int            `json:"monthday"`              // 1–28
	BankRef    string         `json:"bank_ref"`
	Status     ScheduleStatus `json:"status"`
	NextRunOn  time.Time      `json:"next_run_on"`
	LastRunAt  *time.Time     `json:"last_run_at,omitempty"`
	FailCount  int            `json:"fail_count"`
	CreatedAt  time.Time      `json:"created_at"`
	UpdatedAt  time.Time      `json:"updated_at"`
}

// AmountFor sizes the payout against the member's RSA balance at run
// time. FIXED_AMOUNT pays the fixed amount; PCT_BALANCE pays
// MulKobo(balance, pct_mille, 1000) (round half away from zero). A
// percentage draw is computed at execution time so the payout tracks
// the balance — a shrinking pot pays less, never negative.
func (s Schedule) AmountFor(balance money.Kobo) money.Kobo {
	if s.Kind == PctBalance && s.PctMille != nil {
		return money.MulKobo(balance, int64(*s.PctMille), 1000)
	}
	if s.Kind == FixedAmount && s.AmountKobo != nil {
		return *s.AmountKobo
	}
	return 0
}

// CreateScheduleInput carries the member/staff schedule fields.
type CreateScheduleInput struct {
	MemberID   string
	Kind       ScheduleKind
	AmountKobo *money.Kobo
	PctMille   *int
	Monthday   int
	BankRef    string
}

func (in CreateScheduleInput) validate() error {
	if strings.TrimSpace(in.MemberID) == "" {
		return ErrMemberRequired
	}
	switch in.Kind {
	case FixedAmount:
		if in.AmountKobo == nil || *in.AmountKobo <= 0 || in.PctMille != nil {
			return ErrBadAmount
		}
	case PctBalance:
		if in.PctMille == nil || *in.PctMille < 1 || *in.PctMille > 1000 || in.AmountKobo != nil {
			return ErrBadPct
		}
	default:
		return ErrBadKind
	}
	if in.Monthday < 1 || in.Monthday > 28 {
		return ErrBadMonthday
	}
	if strings.TrimSpace(in.BankRef) == "" {
		return ErrBankRefRequired
	}
	return nil
}

// ScheduleRun is one execution record — the idempotency + audit anchor
// for the payout ledger posting. One run per (tenant, schedule, run_on).
type ScheduleRun struct {
	TenantID      string            `json:"tenant_id"`
	ScheduleID    string            `json:"schedule_id"`
	RunOn         time.Time         `json:"run_on"` // the scheduled payout date this run covers
	Period        string            `json:"period"` // YYYY-MM of run_on (the {yyyymm} ref component)
	Status        ScheduleRunStatus `json:"status"`
	LedgerRef     string            `json:"ledger_ref"` // autopay-cal:{schedule}|{yyyymm}
	AmountKobo    money.Kobo        `json:"amount_kobo"`
	FailureReason string            `json:"failure_reason,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
}

// RunRef is the deterministic payout reference: the WORM ledger
// posting memo anchor and the job's idempotency key.
func RunRef(scheduleID string, runOn time.Time) string {
	return "autopay-cal:" + scheduleID + "|" + dayOf(runOn).Format("200601")
}

// runKey indexes the run ledger by schedule + due date.
func runKey(scheduleID string, runOn time.Time) string {
	return scheduleID + "|" + dayOf(runOn).Format("20060102")
}

// dayOf truncates t to its UTC calendar day.
func dayOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// NextRunAfter returns the first date strictly after from's calendar
// day whose day-of-month equals monthday. Monthday is validated 1–28
// upstream, so every month has the day and no clamping is ever needed
// (a January run advances cleanly to February's monthday).
func NextRunAfter(monthday int, from time.Time) time.Time {
	day := dayOf(from)
	cand := time.Date(day.Year(), day.Month(), monthday, 0, 0, 0, 0, time.UTC)
	if !cand.After(day) {
		cand = cand.AddDate(0, 1, 0)
	}
	return cand
}

// CreateSchedule registers a retiree's automatic payout calendar.
// next_run_on is the first occurrence of monthday strictly after today
// (a schedule created mid-month first pays next month).
func (e *Engine) CreateSchedule(tenant string, in CreateScheduleInput, now time.Time) (Schedule, error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		return Schedule{}, ErrMemberRequired
	}
	if err := in.validate(); err != nil {
		return Schedule{}, err
	}
	now = now.UTC()
	e.mu.Lock()
	schedules := e.schedules[tenant]
	if schedules == nil {
		schedules = map[string]Schedule{}
		e.schedules[tenant] = schedules
	}
	e.schedSeq++
	s := Schedule{
		TenantID: tenant, ID: "ws-" + strconv.Itoa(e.schedSeq),
		MemberID: strings.TrimSpace(in.MemberID), Kind: in.Kind,
		AmountKobo: in.AmountKobo, PctMille: in.PctMille,
		Monthday: in.Monthday, BankRef: strings.TrimSpace(in.BankRef),
		Status: ScheduleActive, NextRunOn: NextRunAfter(in.Monthday, now),
		CreatedAt: now, UpdatedAt: now,
	}
	schedules[s.ID] = s
	e.mu.Unlock()
	e.writeThroughSchedule(s)
	return s, nil
}

// Schedule returns one schedule by id (found=false when absent).
func (e *Engine) Schedule(tenant, id string) (Schedule, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, ok := e.schedules[tenant][id]
	return s, ok
}

// Schedules lists a member's payout calendars oldest-first (the
// self-service view).
func (e *Engine) Schedules(tenant, memberID string) []Schedule {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Schedule
	for _, s := range e.schedules[tenant] {
		if s.MemberID == memberID {
			out = append(out, s)
		}
	}
	sortSchedules(out)
	return out
}

// sortSchedules orders oldest-first by (created_at, id).
func sortSchedules(ss []Schedule) {
	sort.SliceStable(ss, func(i, j int) bool {
		a, b := ss[i], ss[j]
		if a.CreatedAt.Equal(b.CreatedAt) {
			return a.ID < b.ID
		}
		return a.CreatedAt.Before(b.CreatedAt)
	})
}

// mutateSchedule applies fn to one schedule under the lock and writes
// the result through.
func (e *Engine) mutateSchedule(tenant, id string, fn func(Schedule) (Schedule, error)) (Schedule, error) {
	e.mu.Lock()
	schedules := e.schedules[tenant]
	s, ok := schedules[id]
	if !ok {
		e.mu.Unlock()
		return Schedule{}, ErrScheduleNotFound
	}
	upd, err := fn(s)
	if err != nil {
		e.mu.Unlock()
		return s, err
	}
	upd.UpdatedAt = time.Now().UTC()
	schedules[id] = upd
	e.mu.Unlock()
	e.writeThroughSchedule(upd)
	return upd, nil
}

// PauseSchedule suspends an ACTIVE schedule (member or staff).
// Idempotent: pausing a PAUSED schedule is a no-op.
func (e *Engine) PauseSchedule(tenant, id string) (Schedule, error) {
	return e.mutateSchedule(tenant, id, func(s Schedule) (Schedule, error) {
		if s.Status == ScheduleCancelled {
			return s, ErrScheduleTerminal
		}
		if s.Status == ScheduleActive {
			s.Status = SchedulePaused
		}
		return s, nil
	})
}

// ResumeSchedule re-arms a PAUSED schedule. The calendar is NOT caught
// up: if next_run_on fell behind while paused, it moves to the next
// monthday strictly after today (missed months are skipped — a schedule
// paused for three months does not pay three times on resume). The
// auto-pause counter resets. Resuming an ACTIVE schedule is a no-op;
// CANCELLED is terminal.
func (e *Engine) ResumeSchedule(tenant, id string, now time.Time) (Schedule, error) {
	return e.mutateSchedule(tenant, id, func(s Schedule) (Schedule, error) {
		if s.Status == ScheduleCancelled {
			return s, ErrScheduleTerminal
		}
		if s.Status == SchedulePaused {
			s.Status = ScheduleActive
			s.FailCount = 0
			if dayOf(s.NextRunOn).Before(dayOf(now)) {
				s.NextRunOn = NextRunAfter(s.Monthday, now)
			}
		}
		return s, nil
	})
}

// CancelSchedule terminates the payout calendar (terminal CANCELLED;
// history retained). Idempotent.
func (e *Engine) CancelSchedule(tenant, id string) (Schedule, error) {
	return e.mutateSchedule(tenant, id, func(s Schedule) (Schedule, error) {
		if s.Status != ScheduleCancelled {
			s.Status = ScheduleCancelled
		}
		return s, nil
	})
}

// DueSchedules lists ACTIVE schedules whose next_run_on is on or
// before asOf's calendar day, oldest-scheduled first — the daily job's
// work list.
func (e *Engine) DueSchedules(tenant string, asOf time.Time) []Schedule {
	day := dayOf(asOf)
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Schedule
	for _, s := range e.schedules[tenant] {
		if s.Status == ScheduleActive && !dayOf(s.NextRunOn).After(day) {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.NextRunOn.Equal(b.NextRunOn) {
			return a.ID < b.ID
		}
		return a.NextRunOn.Before(b.NextRunOn)
	})
	return out
}

// RecordRun creates the INITIATED execution record for one schedule +
// due date. Idempotent: a second call for the same (schedule, run_on)
// returns the existing run with created=false and never re-records —
// the PK (tenant, schedule, run_on) plus the unique ledger_ref are the
// double-payout guard on job re-runs.
func (e *Engine) RecordRun(tenant, scheduleID string, runOn time.Time, amount money.Kobo) (ScheduleRun, bool, error) {
	runOn = dayOf(runOn)
	e.mu.Lock()
	runs := e.runs[tenant]
	if runs == nil {
		runs = map[string]ScheduleRun{}
		e.runs[tenant] = runs
	}
	key := runKey(scheduleID, runOn)
	if existing, ok := runs[key]; ok {
		e.mu.Unlock()
		return existing, false, nil
	}
	r := ScheduleRun{
		TenantID: tenant, ScheduleID: scheduleID, RunOn: runOn,
		Period: runOn.Format("2006-01"), Status: RunInitiated,
		LedgerRef: RunRef(scheduleID, runOn), AmountKobo: amount,
		CreatedAt: time.Now().UTC(),
	}
	runs[key] = r
	e.mu.Unlock()
	e.writeThroughRun(r)
	return r, true, nil
}

// Run returns one run by schedule + due date (found=false when absent).
func (e *Engine) Run(tenant, scheduleID string, runOn time.Time) (ScheduleRun, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.runs[tenant][runKey(scheduleID, runOn)]
	return r, ok
}

// mutateRun applies fn to one run and its schedule under the lock and
// writes both through.
func (e *Engine) mutateRun(tenant, scheduleID string, runOn time.Time, fn func(ScheduleRun, Schedule) (ScheduleRun, Schedule, error)) (ScheduleRun, Schedule, error) {
	runOn = dayOf(runOn)
	e.mu.Lock()
	r, ok := e.runs[tenant][runKey(scheduleID, runOn)]
	if !ok {
		e.mu.Unlock()
		return ScheduleRun{}, Schedule{}, ErrRunNotFound
	}
	s := e.schedules[tenant][scheduleID]
	ru, su, err := fn(r, s)
	if err != nil {
		e.mu.Unlock()
		return r, s, err
	}
	e.runs[tenant][runKey(scheduleID, runOn)] = ru
	su.UpdatedAt = time.Now().UTC()
	e.schedules[tenant][scheduleID] = su
	e.mu.Unlock()
	e.writeThroughRun(ru)
	e.writeThroughSchedule(su)
	return ru, su, nil
}

// MarkPaid transitions an INITIATED run to PAID once the payout ledger
// entry posted. The schedule's consecutive fail_count resets and
// last_run_at advances. Idempotent: an already-PAID run is a no-op; a
// FAILED run is a conflict and never silently flips.
func (e *Engine) MarkPaid(tenant, scheduleID string, runOn, at time.Time) (ScheduleRun, Schedule, error) {
	return e.mutateRun(tenant, scheduleID, runOn, func(r ScheduleRun, s Schedule) (ScheduleRun, Schedule, error) {
		switch r.Status {
		case RunPaid:
			return r, s, nil // idempotent replay
		case RunFailed:
			return r, s, ErrRunConflict
		}
		r.Status = RunPaid
		r.FailureReason = ""
		s.FailCount = 0
		at = at.UTC()
		s.LastRunAt = &at
		return r, s, nil
	})
}

// MarkFailed transitions an INITIATED run to FAILED with the payout's
// reason. When countTowardPause is true the schedule's consecutive
// fail_count increments and — at MaxConsecutiveFailures — the schedule
// AUTO-PAUSES (see package docs). Platform-side prerequisite gaps
// (missing member, missing ledger account) pass countTowardPause=false:
// an ops data gap must never pause the retiree's mandate. Idempotent:
// an already-FAILED run with the same outcome is a no-op; a PAID run
// is a conflict.
func (e *Engine) MarkFailed(tenant, scheduleID string, runOn, at time.Time, reason string, countTowardPause bool) (ScheduleRun, Schedule, error) {
	return e.mutateRun(tenant, scheduleID, runOn, func(r ScheduleRun, s Schedule) (ScheduleRun, Schedule, error) {
		switch r.Status {
		case RunPaid:
			return r, s, ErrRunConflict
		case RunFailed:
			return r, s, nil // idempotent replay; fail_count already moved
		}
		r.Status = RunFailed
		r.FailureReason = reason
		if countTowardPause {
			s.FailCount++
			if s.FailCount >= MaxConsecutiveFailures && s.Status == ScheduleActive {
				s.Status = SchedulePaused
			}
		}
		return r, s, nil
	})
}

// AdvanceNextRun moves a schedule's calendar to the next monthday
// strictly after asOf's calendar day. The job calls this after
// recording a run: missed days are skipped, never caught up, and a
// crash after this point never re-pays the same due date.
func (e *Engine) AdvanceNextRun(tenant, id string, asOf time.Time) (Schedule, error) {
	return e.mutateSchedule(tenant, id, func(s Schedule) (Schedule, error) {
		s.NextRunOn = NextRunAfter(s.Monthday, asOf)
		return s, nil
	})
}
