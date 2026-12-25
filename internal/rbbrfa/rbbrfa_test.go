package rbbrfa

// Wave 15 (Track A) engine unit tests: allocation idempotency-by-ref,
// the redemption balance guard at the exact boundary, funded-ratio math
// against a stub liability source, fail-closed "unverified" behaviour
// when the LiabilitySource seam is unwired, the zero-balance close guard,
// and DB-wins restore.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// persistCapture swaps persist.OnError for a test capture and returns the
// restore function.
func persistCapture(dst *[]error) func() {
	prev := persist.OnError
	persist.OnError = func(err error) { *dst = append(*dst, err) }
	return func() { persist.OnError = prev }
}

// stubLedger records openings and postings (the engine's Ledger seam).
type stubLedger struct {
	mu       sync.Mutex
	accounts []ledger.Account
	entries  []ledger.Entry
	failPost bool
}

func (s *stubLedger) OpenAccount(a ledger.Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ex := range s.accounts {
		if ex.ID == a.ID {
			return ledger.ErrAccountExist
		}
	}
	s.accounts = append(s.accounts, a)
	return nil
}

func (s *stubLedger) Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failPost {
		return ledger.Entry{}, errors.New("stub: post failed")
	}
	var dr, cr money.Kobo
	for _, p := range postings {
		dr += p.Debit
		cr += p.Credit
	}
	if dr != cr {
		return ledger.Entry{}, ledger.ErrUnbalanced
	}
	e := ledger.Entry{TenantID: tenantID, Memo: memo, Reference: reference, Postings: postings}
	s.entries = append(s.entries, e)
	return e, nil
}

func (s *stubLedger) refCount(ref string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.entries {
		if e.Reference == ref {
			n++
		}
	}
	return n
}

// memRepo is an in-memory rbbrfa.Repo capturing write-throughs.
type memRepo struct {
	mu       sync.Mutex
	funds    map[string]Fund
	allocs   map[string]Allocation
	redeems  map[string]Redemption
	failSave bool
}

func newMemRepo() *memRepo {
	return &memRepo{
		funds:   map[string]Fund{},
		allocs:  map[string]Allocation{},
		redeems: map[string]Redemption{},
	}
}

func (m *memRepo) SaveFund(_ context.Context, f Fund) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failSave {
		return errors.New("stub: save failed")
	}
	m.funds[f.TenantID+"|"+f.EmployerID] = f
	return nil
}

func (m *memRepo) SaveAllocation(_ context.Context, a Allocation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failSave {
		return errors.New("stub: save failed")
	}
	m.allocs[a.TenantID+"|"+a.ID] = a
	return nil
}

func (m *memRepo) SaveRedemption(_ context.Context, r Redemption) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failSave {
		return errors.New("stub: save failed")
	}
	m.redeems[r.TenantID+"|"+r.ID] = r
	return nil
}

func (m *memRepo) LoadAll(_ context.Context, tenantID string) ([]Fund, []Allocation, []Redemption, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var fs []Fund
	var as []Allocation
	var rs []Redemption
	for _, f := range m.funds {
		if f.TenantID == tenantID {
			fs = append(fs, f)
		}
	}
	for _, a := range m.allocs {
		if a.TenantID == tenantID {
			as = append(as, a)
		}
	}
	for _, r := range m.redeems {
		if r.TenantID == tenantID {
			rs = append(rs, r)
		}
	}
	return fs, as, rs, nil
}

func fixedClock() func() time.Time {
	return func() time.Time { return time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC) }
}

func openTestFund(t *testing.T, e *Engine, tenant, employer string) {
	t.Helper()
	if _, err := e.OpenFund(context.Background(), tenant, employer); err != nil {
		t.Fatalf("OpenFund: %v", err)
	}
}

func TestOpenFundOnePerEmployer(t *testing.T) {
	e := NewEngine(nil, nil)
	ctx := context.Background()
	f, err := e.OpenFund(ctx, "t1", "emp-1")
	if err != nil {
		t.Fatalf("OpenFund: %v", err)
	}
	if f.Status != FundOpen || f.EmployerID != "emp-1" {
		t.Fatalf("unexpected fund %+v", f)
	}
	// Second open returns the existing fund with ErrFundExists.
	dup, err := e.OpenFund(ctx, "t1", "emp-1")
	if !errors.Is(err, ErrFundExists) {
		t.Fatalf("want ErrFundExists, got %v", err)
	}
	if dup.OpenedAt != f.OpenedAt {
		t.Fatalf("second open mutated the fund: %+v", dup)
	}
	if len(e.Funds("t1")) != 1 {
		t.Fatalf("fund count = %d, want 1", len(e.Funds("t1")))
	}
	if _, err := e.OpenFund(ctx, "t1", ""); !errors.Is(err, ErrEmployerRequired) {
		t.Fatalf("want ErrEmployerRequired, got %v", err)
	}
}

func TestRecordAllocationIdempotentByRef(t *testing.T) {
	lg := &stubLedger{}
	aud := audit.NewStore()
	e := NewEngine(aud, nil)
	e.AttachLedger(lg)
	e.SetClock(fixedClock())
	openTestFund(t, e, "t1", "emp-1")
	ctx := context.Background()
	in := AllocationInput{EmployerID: "emp-1", Source: SourceAppropriation, AmountKobo: money.NGN(5_000_000), Ref: "app-2026-q1"}
	a, dup, err := e.RecordAllocation(ctx, "t1", in)
	if err != nil || dup {
		t.Fatalf("first allocation: dup=%v err=%v", dup, err)
	}
	wantRef := "rbbrfa-alloc:t1|app-2026-q1"
	if a.LedgerRef != wantRef {
		t.Fatalf("ledger_ref = %q, want %q", a.LedgerRef, wantRef)
	}
	if lg.refCount(wantRef) != 1 {
		t.Fatalf("ledger posts for ref = %d, want 1", lg.refCount(wantRef))
	}
	// Replay: same ref returns the same allocation, no re-post.
	a2, dup, err := e.RecordAllocation(ctx, "t1", in)
	if err != nil || !dup {
		t.Fatalf("replay: dup=%v err=%v", dup, err)
	}
	if a2.ID != a.ID || lg.refCount(wantRef) != 1 {
		t.Fatalf("replay double-posted or new id: %+v posts=%d", a2, lg.refCount(wantRef))
	}
	st, err := e.FundStatus(ctx, "t1", "emp-1")
	if err != nil {
		t.Fatal(err)
	}
	if st.TotalAllocatedKobo != money.NGN(5_000_000) || st.Allocations != 1 {
		t.Fatalf("status totals wrong: %+v", st)
	}
	// Audit record emitted on the money move.
	found := false
	for _, ev := range aud.Events() {
		if ev.Action == ActionAllocation {
			found = true
		}
	}
	if !found {
		t.Fatal("missing rbbrfa.allocation audit record")
	}
	// Posting direction: Dr bond-fund / Cr employer-appropriation.
	ent := lg.entries[0]
	if ent.Postings[0].AccountID != "bond-fund:emp-1" || ent.Postings[0].Debit != money.NGN(5_000_000) ||
		ent.Postings[1].AccountID != "employer-appropriation:emp-1" || ent.Postings[1].Credit != money.NGN(5_000_000) {
		t.Fatalf("unexpected postings %+v", ent.Postings)
	}
}

func TestRecordAllocationValidation(t *testing.T) {
	e := NewEngine(nil, nil)
	openTestFund(t, e, "t1", "emp-1")
	ctx := context.Background()
	if _, _, err := e.RecordAllocation(ctx, "t1", AllocationInput{EmployerID: "emp-1", Source: SourceOther, AmountKobo: 0, Ref: "r1"}); !errors.Is(err, ErrBadAmount) {
		t.Fatalf("want ErrBadAmount, got %v", err)
	}
	if _, _, err := e.RecordAllocation(ctx, "t1", AllocationInput{EmployerID: "emp-1", Source: "MAGIC", AmountKobo: 1, Ref: "r1"}); !errors.Is(err, ErrBadSource) {
		t.Fatalf("want ErrBadSource, got %v", err)
	}
	if _, _, err := e.RecordAllocation(ctx, "t1", AllocationInput{EmployerID: "emp-1", Source: SourceOther, AmountKobo: 1}); !errors.Is(err, ErrRefRequired) {
		t.Fatalf("want ErrRefRequired, got %v", err)
	}
	if _, _, err := e.RecordAllocation(ctx, "t1", AllocationInput{EmployerID: "emp-404", Source: SourceOther, AmountKobo: 1, Ref: "r1"}); !errors.Is(err, ErrFundNotFound) {
		t.Fatalf("want ErrFundNotFound, got %v", err)
	}
}

func TestRecordRedemptionBalanceGuardExactBoundary(t *testing.T) {
	lg := &stubLedger{}
	e := NewEngine(nil, nil)
	e.AttachLedger(lg)
	openTestFund(t, e, "t1", "emp-1")
	ctx := context.Background()
	amount := money.NGN(2_000_000)
	if _, _, err := e.RecordAllocation(ctx, "t1", AllocationInput{
		EmployerID: "emp-1", Source: SourceFAACISPO, AmountKobo: amount, Ref: "faac-1"}); err != nil {
		t.Fatal(err)
	}
	// One kobo over the balance is rejected fail-closed; nothing posts.
	before := len(lg.entries)
	_, err := e.RecordRedemption(ctx, "t1", RedemptionInput{
		EmployerID: "emp-1", MemberID: "m-1", AmountKobo: amount + 1})
	if !errors.Is(err, ErrInsufficientFundBalance) {
		t.Fatalf("want ErrInsufficientFundBalance, got %v", err)
	}
	if len(lg.entries) != before {
		t.Fatal("overdraw attempt posted to the ledger")
	}
	// Exact boundary: amount == balance drains the fund to zero.
	r, err := e.RecordRedemption(ctx, "t1", RedemptionInput{
		EmployerID: "emp-1", MemberID: "m-1", AccruedRightRef: "acr-grant-7", AmountKobo: amount})
	if err != nil {
		t.Fatalf("exact-boundary redemption: %v", err)
	}
	wantRef := "rbbrfa-redeem:t1|" + r.ID
	if r.LedgerRef != wantRef {
		t.Fatalf("ledger_ref = %q, want %q", r.LedgerRef, wantRef)
	}
	ent := lg.entries[len(lg.entries)-1]
	if ent.Postings[0].AccountID != "accrued-rights-payable:m-1" || ent.Postings[0].Debit != amount ||
		ent.Postings[1].AccountID != "bond-fund:emp-1" || ent.Postings[1].Credit != amount {
		t.Fatalf("unexpected redemption postings %+v", ent.Postings)
	}
	st, err := e.FundStatus(ctx, "t1", "emp-1")
	if err != nil {
		t.Fatal(err)
	}
	if st.BalanceKobo != 0 {
		t.Fatalf("balance = %d, want 0", int64(st.BalanceKobo))
	}
	// A further redemption on the drained fund is rejected.
	if _, err := e.RecordRedemption(ctx, "t1", RedemptionInput{
		EmployerID: "emp-1", MemberID: "m-1", AmountKobo: 1}); !errors.Is(err, ErrInsufficientFundBalance) {
		t.Fatalf("want ErrInsufficientFundBalance on drained fund, got %v", err)
	}
}

func TestFundedRatioMathWithStubLiability(t *testing.T) {
	e := NewEngine(nil, nil)
	openTestFund(t, e, "t1", "emp-1")
	ctx := context.Background()
	if _, _, err := e.RecordAllocation(ctx, "t1", AllocationInput{
		EmployerID: "emp-1", Source: SourceBondIssuance, AmountKobo: money.NGN(750_000), Ref: "bond-1"}); err != nil {
		t.Fatal(err)
	}
	// Liability ₦1,000,000 -> balance ₦750,000 -> ratio 750 per-mille, underfunded.
	e.SetLiabilitySource(LiabilitySourceFunc(func(_ context.Context, tenantID, employerID string, _ time.Time) (money.Kobo, error) {
		if tenantID != "t1" || employerID != "emp-1" {
			t.Fatalf("liability seam args %s/%s", tenantID, employerID)
		}
		return money.NGN(1_000_000), nil
	}))
	st, err := e.FundStatus(ctx, "t1", "emp-1")
	if err != nil {
		t.Fatal(err)
	}
	if !st.LiabilityVerified || st.OutstandingLiability == nil || *st.OutstandingLiability != money.NGN(1_000_000) {
		t.Fatalf("liability projection wrong: %+v", st)
	}
	if st.FundedRatioMille == nil || *st.FundedRatioMille != 750 {
		t.Fatalf("funded_ratio_mille = %v, want 750", st.FundedRatioMille)
	}
	if !st.Underfunded {
		t.Fatal("underfunded flag should be true at 75% funding")
	}
	// Zero liability: verified, ratio null (nothing to fund against).
	e.SetLiabilitySource(LiabilitySourceFunc(func(context.Context, string, string, time.Time) (money.Kobo, error) {
		return 0, nil
	}))
	st, err = e.FundStatus(ctx, "t1", "emp-1")
	if err != nil {
		t.Fatal(err)
	}
	if !st.LiabilityVerified || st.FundedRatioMille != nil || st.Underfunded {
		t.Fatalf("zero-liability view wrong: %+v", st)
	}
}

func TestFundStatusUnwiredLiabilityFailsClosed(t *testing.T) {
	e := NewEngine(nil, nil)
	openTestFund(t, e, "t1", "emp-1")
	st, err := e.FundStatus(context.Background(), "t1", "emp-1")
	if err != nil {
		t.Fatal(err)
	}
	if st.LiabilityVerified || st.OutstandingLiability != nil || st.FundedRatioMille != nil {
		t.Fatalf("unwired seam must report null liability/ratio: %+v", st)
	}
	if !strings.Contains(st.LiabilityNote, "liability unverified (source not wired)") {
		t.Fatalf("note = %q", st.LiabilityNote)
	}
	// An erroring seam also fails closed.
	e.SetLiabilitySource(LiabilitySourceFunc(func(context.Context, string, string, time.Time) (money.Kobo, error) {
		return 0, errors.New("track-b not ready")
	}))
	st, err = e.FundStatus(context.Background(), "t1", "emp-1")
	if err != nil {
		t.Fatal(err)
	}
	if st.LiabilityVerified || st.FundedRatioMille != nil ||
		!strings.Contains(st.LiabilityNote, "liability unverified") {
		t.Fatalf("erroring seam must fail closed: %+v", st)
	}
}

func TestCloseFundZeroBalanceGuard(t *testing.T) {
	e := NewEngine(nil, nil)
	openTestFund(t, e, "t1", "emp-1")
	ctx := context.Background()
	if _, _, err := e.RecordAllocation(ctx, "t1", AllocationInput{
		EmployerID: "emp-1", Source: SourceAppropriation, AmountKobo: 100, Ref: "a1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CloseFund(ctx, "t1", "emp-1"); !errors.Is(err, ErrNonZeroBalance) {
		t.Fatalf("want ErrNonZeroBalance, got %v", err)
	}
	// Drain to zero, then close.
	if _, err := e.RecordRedemption(ctx, "t1", RedemptionInput{
		EmployerID: "emp-1", MemberID: "m-1", AmountKobo: 100}); err != nil {
		t.Fatal(err)
	}
	f, err := e.CloseFund(ctx, "t1", "emp-1")
	if err != nil {
		t.Fatalf("CloseFund: %v", err)
	}
	if f.Status != FundClosed || f.ClosedAt == nil {
		t.Fatalf("fund not closed: %+v", f)
	}
	// CLOSED funds take no new money moves; re-close is idempotent.
	if _, _, err := e.RecordAllocation(ctx, "t1", AllocationInput{
		EmployerID: "emp-1", Source: SourceOther, AmountKobo: 1, Ref: "a2"}); !errors.Is(err, ErrFundClosed) {
		t.Fatalf("want ErrFundClosed on allocation, got %v", err)
	}
	if _, err := e.RecordRedemption(ctx, "t1", RedemptionInput{
		EmployerID: "emp-1", MemberID: "m-1", AmountKobo: 1}); !errors.Is(err, ErrFundClosed) {
		t.Fatalf("want ErrFundClosed on redemption, got %v", err)
	}
	if _, err := e.OpenFund(ctx, "t1", "emp-1"); !errors.Is(err, ErrFundClosed) {
		t.Fatalf("want ErrFundClosed on reopen, got %v", err)
	}
	f2, err := e.CloseFund(ctx, "t1", "emp-1")
	if err != nil || f2.Status != FundClosed {
		t.Fatalf("re-close should be idempotent: %v %+v", err, f2)
	}
	if _, err := e.CloseFund(ctx, "t1", "emp-404"); !errors.Is(err, ErrFundNotFound) {
		t.Fatalf("want ErrFundNotFound, got %v", err)
	}
}

func TestRestoreDBWinsAndIdempotentRefMap(t *testing.T) {
	repo := newMemRepo()
	e1 := NewEngine(nil, repo)
	ctx := context.Background()
	openTestFund(t, e1, "t1", "emp-1")
	if _, _, err := e1.RecordAllocation(ctx, "t1", AllocationInput{
		EmployerID: "emp-1", Source: SourceAppropriation, AmountKobo: money.NGN(300_000), Ref: "a1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e1.RecordRedemption(ctx, "t1", RedemptionInput{
		EmployerID: "emp-1", MemberID: "m-1", AmountKobo: money.NGN(100_000)}); err != nil {
		t.Fatal(err)
	}
	// A fresh engine restores DB-wins: funds, allocations, redemptions and
	// the ref idempotency map all rehydrate.
	e2 := NewEngine(nil, repo)
	if err := e2.Restore(ctx, "t1"); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !e2.Restored("t1") {
		t.Fatal("Restored flag not set")
	}
	st, err := e2.FundStatus(ctx, "t1", "emp-1")
	if err != nil {
		t.Fatal(err)
	}
	if st.BalanceKobo != money.NGN(200_000) || st.TotalAllocatedKobo != money.NGN(300_000) ||
		st.TotalRedeemedKobo != money.NGN(100_000) || st.Allocations != 1 || st.Redemptions != 1 {
		t.Fatalf("restored status wrong: %+v", st)
	}
	// The restored ref map replays the same allocation as a duplicate.
	if _, dup, err := e2.RecordAllocation(ctx, "t1", AllocationInput{
		EmployerID: "emp-1", Source: SourceAppropriation, AmountKobo: money.NGN(300_000), Ref: "a1"}); err != nil || !dup {
		t.Fatalf("restored ref map lost idempotency: dup=%v err=%v", dup, err)
	}
	// Post-restore ids continue the sequence (no bal-1/brd-1 collision).
	a, dup, err := e2.RecordAllocation(ctx, "t1", AllocationInput{
		EmployerID: "emp-1", Source: SourceOther, AmountKobo: 1, Ref: "a2"})
	if err != nil || dup {
		t.Fatal(err)
	}
	if a.ID == "bal-1" {
		t.Fatalf("post-restore allocation id collided: %s", a.ID)
	}
	r, err := e2.RecordRedemption(ctx, "t1", RedemptionInput{
		EmployerID: "emp-1", MemberID: "m-2", AmountKobo: 1})
	if err != nil {
		t.Fatal(err)
	}
	if r.ID == "brd-1" {
		t.Fatalf("post-restore redemption id collided: %s", r.ID)
	}
}

func TestWriteThroughNeverFatal(t *testing.T) {
	repo := newMemRepo()
	repo.failSave = true
	captured := []error{}
	restore := persistCapture(&captured)
	defer restore()
	e := NewEngine(nil, repo)
	if _, err := e.OpenFund(context.Background(), "t1", "emp-1"); err != nil {
		t.Fatalf("repo failure must not fail the hot path: %v", err)
	}
	if len(captured) == 0 {
		t.Fatal("repo failure was not reported to persist.OnError")
	}
}

func TestNilLedgerSkipsPosting(t *testing.T) {
	e := NewEngine(nil, nil)
	openTestFund(t, e, "t1", "emp-1")
	a, dup, err := e.RecordAllocation(context.Background(), "t1", AllocationInput{
		EmployerID: "emp-1", Source: SourceOther, AmountKobo: 5, Ref: "x"})
	if err != nil || dup || a.LedgerRef == "" {
		t.Fatalf("nil ledger must keep records: %+v dup=%v err=%v", a, dup, err)
	}
}
