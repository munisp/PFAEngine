package micropension

// Wave 13 (Track B): configurable PPP contingent/retirement split
// (REGULATORY CONFLICT: law-firm summary 50/50 vs PenCom officials 40/60,
// gazette unverified) and the 24-hour contingent-withdrawal payout SLA.

import (
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func TestOpenWithSplitValidation(t *testing.T) {
	t0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	for _, bad := range []int{-1, 101, 200} {
		if _, err := OpenWithSplit(t0, bad); !errors.Is(err, ErrSplitRange) {
			t.Fatalf("pct %d: expected ErrSplitRange, got %v", bad, err)
		}
	}
	// Both edges are valid.
	for _, ok := range []int{0, 40, 50, 100} {
		a, err := OpenWithSplit(t0, ok)
		if err != nil {
			t.Fatalf("pct %d: %v", ok, err)
		}
		if got := a.SplitPct(); got != ok {
			t.Fatalf("pct %d: SplitPct = %d", ok, got)
		}
	}
	// Default construction keeps the platform default.
	if got := Open(t0).SplitPct(); got != ContingentPct {
		t.Fatalf("default SplitPct = %d, want %d", got, ContingentPct)
	}
}

// The PenCom-official 40/60 ratio must be selectable and kobo-exact:
// MulKobo integer math, retirement re-derived as the remainder so the
// pair always sums to the contribution.
func TestSplitOverrideMulKoboRemainder(t *testing.T) {
	t0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	a, err := OpenWithSplit(t0, 40)
	if err != nil {
		t.Fatal(err)
	}
	a.Contribute(money.NGN(10000), t0) // 4,000 / 6,000
	if a.Contingent != money.NGN(4000) || a.Retirement != money.NGN(6000) {
		t.Fatalf("40/60 split: %+v", a)
	}
	// Odd kobo at 40%: MulKobo rounds half away from zero
	// (101×40% = 40.4 → 40 contingent), retirement takes the remainder.
	a.Contribute(money.Kobo(101), t0)
	if a.Contingent != money.NGN(4000)+40 || a.Retirement != money.NGN(6000)+61 {
		t.Fatalf("odd 40/60 split: %+v", a)
	}
	// Round-half-up case: 3333 kobo at 50% = 1666.5 → 1667 contingent.
	b := Open(t0)
	b.Contribute(money.Kobo(3333), t0)
	if b.Contingent != 1667 || b.Retirement != 1666 {
		t.Fatalf("MulKobo remainder: %+v", b)
	}
	if b.Contingent+b.Retirement != 3333 {
		t.Fatal("split must always sum to the contribution")
	}
}

// SplitAmount is the shared helper internal/vc mirrors; it must be
// kobo-exact and sum-preserving at every ratio.
func TestSplitAmountSumsExact(t *testing.T) {
	for _, pct := range []int{0, 1, 40, 50, 99, 100} {
		for _, amount := range []money.Kobo{1, 101, 3333, money.NGN(10000)} {
			c, r := SplitAmount(amount, pct)
			if c+r != amount {
				t.Fatalf("pct %d amount %d: %d+%d != %d", pct, amount, c, r, amount)
			}
			if c != money.MulKobo(amount, int64(pct), 100) {
				t.Fatalf("pct %d amount %d: contingent %d != MulKobo", pct, amount, c)
			}
		}
	}
}

// The 24-hour SLA clock: due_at = requested_at + 24h; paying at exactly
// the deadline is ON TIME; strictly after is a breach; open withdrawals
// past deadline surface as live breaches.
func TestWithdrawalSLAClock(t *testing.T) {
	t0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	a := Open(t0)
	a.OwnerID = "prs-1"
	a.Contribute(money.NGN(10000), t0)
	req := t0.AddDate(0, 3, 0) // seasoned
	if err := a.WithdrawContingent(money.NGN(1000), req); err != nil {
		t.Fatal(err)
	}
	if len(a.Withdrawals) != 1 {
		t.Fatalf("withdrawal not recorded: %+v", a.Withdrawals)
	}
	w := a.Withdrawals[0]
	if w.ID != "prs-1-cw-1" {
		t.Fatalf("withdrawal ID: %s", w.ID)
	}
	if !w.RequestedAt.Equal(req) || !w.DueAt.Equal(req.Add(24*time.Hour)) {
		t.Fatalf("SLA clock: %+v", w)
	}
	if w.PaidAt != nil || w.Breach {
		t.Fatalf("new withdrawal must be open and unbreached: %+v", w)
	}

	// Open and NOT yet past deadline: no live breach.
	if reg := a.WithdrawalRegister(req.Add(23 * time.Hour)); reg[0].Breach {
		t.Fatal("open withdrawal inside the SLA must not be a live breach")
	}
	// At exactly the deadline, still open: not a breach (strictly-after
	// semantics).
	if reg := a.WithdrawalRegister(req.Add(24 * time.Hour)); reg[0].Breach {
		t.Fatal("exactly at the deadline is on time, even open")
	}
	// One second past: open breach in the live register, but the stored
	// record stays unlatched until payment settles.
	if reg := a.WithdrawalRegister(req.Add(24*time.Hour + time.Second)); !reg[0].Breach {
		t.Fatal("open withdrawal past the deadline must be a live breach")
	}
	if a.Withdrawals[0].Breach {
		t.Fatal("open breach must not latch onto the stored record")
	}

	// Pay at exactly the deadline: on time.
	if _, err := a.MarkWithdrawalPaid("prs-1-cw-1", req.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if a.Withdrawals[0].Breach {
		t.Fatal("payment at exactly due_at is on time")
	}
	if a.Withdrawals[0].PaidAt == nil {
		t.Fatal("paid_at not set")
	}
	// Re-marking is rejected.
	if _, err := a.MarkWithdrawalPaid("prs-1-cw-1", req.Add(25*time.Hour)); !errors.Is(err, ErrWithdrawalPaid) {
		t.Fatalf("expected ErrWithdrawalPaid, got %v", err)
	}
	if _, err := a.MarkWithdrawalPaid("prs-1-cw-99", req); !errors.Is(err, ErrWithdrawalNotFound) {
		t.Fatalf("expected ErrWithdrawalNotFound, got %v", err)
	}

	// A second withdrawal paid one minute late latches the breach.
	if err := a.WithdrawContingent(money.NGN(500), req.Add(7*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.MarkWithdrawalPaid("prs-1-cw-2", req.Add(7*24*time.Hour).Add(24*time.Hour+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !a.Withdrawals[1].Breach {
		t.Fatal("late payment must latch the breach flag")
	}
}

// Legacy accounts without OwnerID mint account-local IDs.
func TestWithdrawalIDLocalWithoutOwner(t *testing.T) {
	t0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	a := Open(t0)
	a.Contribute(money.NGN(1000), t0)
	if err := a.WithdrawContingent(money.NGN(100), t0.AddDate(0, 3, 0)); err != nil {
		t.Fatal(err)
	}
	if a.Withdrawals[0].ID != "cw-1" {
		t.Fatalf("account-local ID: %s", a.Withdrawals[0].ID)
	}
}

// Wave 14 (Track B): boot restore — the durable withdrawal register is
// authoritative (DB-wins per account): a settled row restores settled,
// an open row restores open (live breaches still compute on read), the
// withdrawal-ID counter follows the restored register, and the 7-day
// cadence clock fast-forwards to the latest restored request.
func TestRestoreWithdrawalsDBWins(t *testing.T) {
	t0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	paid := t0.Add(20 * time.Hour) // on time
	durable := []Withdrawal{
		{ID: "prs-1-cw-1", Amount: money.NGN(1000), RequestedAt: t0, DueAt: t0.Add(24 * time.Hour), PaidAt: &paid},
		{ID: "prs-1-cw-2", Amount: money.NGN(500), RequestedAt: t0.Add(26 * time.Hour), DueAt: t0.Add(50 * time.Hour)},
	}
	a := Open(t0)
	a.OwnerID = "prs-1"
	// A stale in-memory register must be REPLACED (DB wins).
	a.Withdrawals = []Withdrawal{{ID: "prs-1-cw-1", Amount: 1, RequestedAt: t0, DueAt: t0.Add(24 * time.Hour)}}
	a.RestoreWithdrawals(durable)
	if len(a.Withdrawals) != 2 {
		t.Fatalf("restored register: %+v", a.Withdrawals)
	}
	settled, ok := a.Withdrawal("prs-1-cw-1")
	if !ok || settled.PaidAt == nil || !settled.PaidAt.Equal(paid) || settled.Breach {
		t.Fatalf("settled row must restore settled (on time): %+v", settled)
	}
	open, ok := a.Withdrawal("prs-1-cw-2")
	if !ok || open.PaidAt != nil {
		t.Fatalf("open row must restore open: %+v", open)
	}
	// Live breach view works off the restored register.
	if reg := a.WithdrawalRegister(t0.Add(51 * time.Hour)); !reg[1].Breach {
		t.Fatal("restored open row past due_at must surface as a live breach")
	}
	// The cadence clock fast-forwarded to the latest restored request.
	if !a.LastContingentWithdrawal.Equal(t0.Add(26 * time.Hour)) {
		t.Fatalf("cadence clock = %v", a.LastContingentWithdrawal)
	}
	// The ID counter follows the restored register (cw-<len+1>), and the
	// cadence gate applies from the restored clock.
	a.Contingent = money.NGN(10000)
	next := t0.Add(26 * time.Hour).Add(WithdrawalCadence)
	if err := a.WithdrawContingent(money.NGN(100), next.Add(-time.Second)); !errors.Is(err, ErrWithdrawalCadence) {
		t.Fatalf("inside restored cadence = %v, want ErrWithdrawalCadence", err)
	}
	if err := a.WithdrawContingent(money.NGN(100), next); err != nil {
		t.Fatal(err)
	}
	if id := a.Withdrawals[2].ID; id != "prs-1-cw-3" {
		t.Fatalf("next ID after restore = %s, want prs-1-cw-3", id)
	}
	// A re-mark on the restored settled row is still rejected (payout
	// evidence never rewrites after a restart either).
	if _, err := a.MarkWithdrawalPaid("prs-1-cw-1", next); !errors.Is(err, ErrWithdrawalPaid) {
		t.Fatalf("re-mark restored settled row = %v, want ErrWithdrawalPaid", err)
	}
}
