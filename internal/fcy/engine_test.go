package fcy

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
)

// fakeSink captures SaveSnapshot calls for persistence assertions.
type fakeSink struct {
	saved map[string]persist.Snapshot
}

func newFakeSink() *fakeSink { return &fakeSink{saved: map[string]persist.Snapshot{}} }

func (f *fakeSink) SaveSnapshot(kind, tenantID, entityID string, payload []byte) error {
	f.saved[kind+"|"+tenantID+"|"+entityID] = persist.Snapshot{
		Kind: kind, TenantID: tenantID, EntityID: entityID, Payload: append([]byte{}, payload...),
	}
	return nil
}

func (f *fakeSink) DeleteSnapshot(kind, tenantID, entityID string) error {
	delete(f.saved, kind+"|"+tenantID+"|"+entityID)
	return nil
}

func (f *fakeSink) snapshots() []persist.Snapshot {
	out := make([]persist.Snapshot, 0, len(f.saved))
	for _, v := range f.saved {
		out = append(out, v)
	}
	return out
}

func TestEngineOpenIdempotent(t *testing.T) {
	e := NewEngine()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a, created, err := e.Open("t1", "mem-1", at, Source{Type: SourceNRNOA, Ref: "GTB-123"})
	if err != nil || !created || a.Retirement != 0 || a.Contingent != 0 {
		t.Fatalf("first open: %+v created=%v err=%v", a, created, err)
	}
	if a.SourceType != SourceNRNOA || a.SourceRef != "GTB-123" {
		t.Fatalf("source binding at open: %+v", a)
	}
	a2, created2, err := e.Open("t1", "mem-1", at.AddDate(1, 0, 0), Source{Type: SourceDomiciliary, Ref: "ZB-9"})
	if err != nil || created2 {
		t.Fatal("re-open must be idempotent (created=false)")
	}
	if !a2.OpenedAt.Equal(at) {
		t.Fatalf("re-open reset OpenedAt: %v", a2.OpenedAt)
	}
	if a2.SourceType != SourceNRNOA {
		t.Fatal("re-open must not rebind the source account")
	}
	// Invalid source at open is rejected.
	if _, _, err := e.Open("t1", "mem-x", at, Source{Type: "BANK", Ref: "x"}); !errors.Is(err, ErrBadSource) {
		t.Fatalf("bad source: %v", err)
	}
	// Tenant scoping: same member ID under another tenant is distinct.
	if _, created, _ := e.Open("t2", "mem-1", at, Source{}); !created {
		t.Fatal("tenant scoping lost")
	}
}

func TestEngineContributeAtomicPost(t *testing.T) {
	e := NewEngine()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e.Open("t1", "mem-1", at, Source{})

	postErr := errors.New("ledger down")
	if _, err := e.Contribute("t1", "mem-1", 10000, at, Source{}, func() error { return postErr }); !errors.Is(err, postErr) {
		t.Fatalf("expected post error, got %v", err)
	}
	a, _ := e.Account("t1", "mem-1")
	if a.Retirement != 0 || a.Contingent != 0 {
		t.Fatalf("failed post must leave account untouched: %+v", a)
	}
	if _, err := e.Contribute("t1", "mem-1", 10000, at, Source{Type: SourceNRNOA, Ref: "GTB-123"}, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	a, _ = e.Account("t1", "mem-1")
	if a.Contingent != 6000 || a.Retirement != 4000 {
		t.Fatalf("split: %+v", a)
	}
	if a.SourceType != SourceNRNOA || a.SourceRef != "GTB-123" {
		t.Fatalf("first contribution must bind the source: %+v", a)
	}
	// Bound: same source passes, mixed source rejected BEFORE the ledger.
	posted := false
	if _, err := e.Contribute("t1", "mem-1", 10000, at, Source{Type: SourceDomiciliary, Ref: "ZB-9"},
		func() error { posted = true; return nil }); !errors.Is(err, ErrSourceMismatch) {
		t.Fatalf("mixed source: %v", err)
	}
	if posted {
		t.Fatal("source mismatch must never reach the ledger")
	}
	if _, err := e.Contribute("t1", "mem-1", 10000, at, Source{Type: SourceNRNOA, Ref: "GTB-123"}, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Contribute("t1", "ghost", 100, at, Source{}, nil); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("missing account: %v", err)
	}
	if _, err := e.Contribute("t1", "mem-1", 0, at, Source{}, nil); !errors.Is(err, ErrNonPositive) {
		t.Fatalf("non-positive: %v", err)
	}
}

func TestEngineWithdrawAtomicRules(t *testing.T) {
	e := NewEngine()
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e.Open("t1", "mem-1", opened, Source{})
	e.Contribute("t1", "mem-1", 100000, opened, Source{}, nil)

	// Seasoning violation: no ledger post attempted, account untouched.
	posted := false
	_, _, err := e.Withdraw("t1", "mem-1", 1000, opened.AddDate(0, 3, 0), 0, func() error { posted = true; return nil })
	if !errors.Is(err, ErrSeasoning) {
		t.Fatalf("expected seasoning, got %v", err)
	}
	if posted {
		t.Fatal("rule violation must never reach the ledger")
	}
	// Ledger failure after validation: withdrawal not committed.
	postErr := errors.New("post failed")
	_, _, err = e.Withdraw("t1", "mem-1", 1000, opened.AddDate(0, 6, 0), 0, func() error { return postErr })
	if !errors.Is(err, postErr) {
		t.Fatalf("expected post error, got %v", err)
	}
	a, _ := e.Account("t1", "mem-1")
	if a.Contingent != 60000 || a.TotalWithdrawals != 0 {
		t.Fatalf("failed post committed withdrawal: %+v", a)
	}
	// Happy path (inside the 5-year window, 10% rate: tax recorded).
	_, tax, err := e.Withdraw("t1", "mem-1", 1000, opened.AddDate(0, 6, 0), 100, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if tax.TaxCents != 100 || tax.DueAt.IsZero() {
		t.Fatalf("early-withdrawal tax: %+v", tax)
	}
	a, _ = e.Account("t1", "mem-1")
	if a.Contingent != 59000 || a.TotalWithdrawals != 1 {
		t.Fatalf("withdraw: %+v", a)
	}
	// The remittance record is visible to the rendition and can be remitted.
	rems := e.TaxRemittances("t1")
	if len(rems) != 1 || rems[0].MemberID != "mem-1" || rems[0].TaxCents != 100 {
		t.Fatalf("tax remittances: %+v", rems)
	}
	done, err := e.MarkTaxRemitted("t1", "mem-1", rems[0].ID, opened.AddDate(0, 6, 10))
	if err != nil || !done.Remitted {
		t.Fatalf("mark remitted: %+v %v", done, err)
	}
	// Idempotent re-mark.
	if _, err := e.MarkTaxRemitted("t1", "mem-1", rems[0].ID, opened.AddDate(0, 6, 11)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.MarkTaxRemitted("t1", "mem-1", "ghost", opened); !errors.Is(err, ErrNoTaxRemittance) {
		t.Fatalf("missing remittance: %v", err)
	}
}

func TestEngineRetirementNoticeAndWithdrawal(t *testing.T) {
	e := NewEngine()
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e.Open("t1", "mem-1", opened, Source{})
	e.Contribute("t1", "mem-1", 1000000, opened, Source{}, nil)

	// Notice on a missing account.
	if _, err := e.RecordRetirementNotice("t1", "ghost", opened); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("notice missing account: %v", err)
	}
	at := opened.AddDate(0, 7, 0)
	// Retirement withdrawal without notice: rejected, nothing posted.
	posted := false
	_, _, err := e.WithdrawRetirement("t1", "mem-1", 1000, at, 0, func() error { posted = true; return nil })
	if !errors.Is(err, ErrRetirementNotice) {
		t.Fatalf("expected notice error, got %v", err)
	}
	if posted {
		t.Fatal("rule violation reached the ledger")
	}
	a, err := e.RecordRetirementNotice("t1", "mem-1", at)
	if err != nil || !a.RetirementNoticeSet {
		t.Fatalf("notice: %+v %v", a, err)
	}
	// Immature notice: rejected.
	if _, _, err := e.WithdrawRetirement("t1", "mem-1", 1000, at.AddDate(0, 0, 15), 0, nil); !errors.Is(err, ErrNoticeImmature) {
		t.Fatalf("expected immature, got %v", err)
	}
	// Matured: posts and consumes the notice.
	_, _, err = e.WithdrawRetirement("t1", "mem-1", 1000, at.AddDate(0, 1, 0), 0, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	a, _ = e.Account("t1", "mem-1")
	if a.Retirement != 399000 || a.RetirementNoticeSet {
		t.Fatalf("retirement withdrawal: %+v", a)
	}
}

func TestEngineReturnLifecycle(t *testing.T) {
	e := NewEngine()
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if _, err := e.InitiateReturn("t1", "", 100, at, nil); !errors.Is(err, ErrBadRef) {
		t.Fatalf("empty ref: %v", err)
	}
	if _, err := e.InitiateReturn("t1", "r1", 0, at, nil); !errors.Is(err, ErrNonPositive) {
		t.Fatalf("non-positive: %v", err)
	}
	ret, err := e.InitiateReturn("t1", "r1", 250000, at, func() error { return nil })
	if err != nil || ret.State != ReturnInitiated {
		t.Fatalf("initiate: %+v %v", ret, err)
	}
	if _, err := e.InitiateReturn("t1", "r1", 250000, at, nil); !errors.Is(err, ErrReturnExists) {
		t.Fatalf("duplicate: %v", err)
	}
	// Post failure records nothing.
	if _, err := e.InitiateReturn("t1", "r2", 100, at, func() error { return errors.New("x") }); err == nil {
		t.Fatal("post failure must surface")
	}
	if _, ok := e.Return("t1", "r2"); ok {
		t.Fatal("failed post left a return record")
	}
	done, err := e.MarkReturned("t1", "r1", at.Add(24*time.Hour))
	if err != nil || done.State != ReturnReturned {
		t.Fatalf("mark returned: %+v %v", done, err)
	}
	if _, err := e.MarkReturned("t1", "ghost", at); !errors.Is(err, ErrNoReturn) {
		t.Fatalf("missing return: %v", err)
	}
	// Returns listing is tenant-scoped.
	if rets := e.Returns("t1"); len(rets) != 1 || rets[0].Ref != "r1" {
		t.Fatalf("returns: %+v", rets)
	}
	if rets := e.Returns("t2"); len(rets) != 0 {
		t.Fatalf("tenant leak: %+v", rets)
	}
}

func TestEngineAccountsAndTaxListings(t *testing.T) {
	e := NewEngine()
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e.Open("t1", "mem-1", opened, Source{})
	e.Open("t1", "mem-2", opened, Source{})
	e.Open("t2", "mem-3", opened, Source{})
	e.Contribute("t1", "mem-1", 100000, opened, Source{}, nil)
	e.Contribute("t1", "mem-2", 50000, opened, Source{}, nil)

	accts := e.Accounts("t1")
	if len(accts) != 2 {
		t.Fatalf("accounts: %d", len(accts))
	}
	if accts["mem-1"].Contingent != 60000 || accts["mem-2"].Retirement != 20000 {
		t.Fatalf("account copies: %+v", accts)
	}
	if got := e.Accounts("t2"); len(got) != 1 {
		t.Fatalf("tenant scoping: %+v", got)
	}
	// Returned copies are detached from engine state.
	a := accts["mem-1"]
	a.Contingent = 0
	if again := e.Accounts("t1")["mem-1"]; again.Contingent != 60000 {
		t.Fatal("Accounts must return copies")
	}
}

func TestEnginePersistenceRoundTrip(t *testing.T) {
	sink := newFakeSink()
	e := NewEngine()
	e.AttachSink(sink)
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	e.Open("t1", "mem-1", opened, Source{Type: SourceNRNOA, Ref: "GTB-123"})
	e.Contribute("t1", "mem-1", 100000, opened, Source{Type: SourceNRNOA, Ref: "GTB-123"}, nil)
	e.Withdraw("t1", "mem-1", 1000, opened.AddDate(0, 6, 0), 100, nil)
	e.RecordRetirementNotice("t1", "mem-1", opened.AddDate(0, 6, 0))
	e.InitiateReturn("t1", "r1", 500, opened, nil)

	// Rehydrate a fresh engine from the same snapshots.
	e2 := NewEngine()
	if err := e2.Restore(sink.snapshots()); err != nil {
		t.Fatal(err)
	}
	a, ok := e2.Account("t1", "mem-1")
	if !ok || a.Retirement != 40000 || a.Contingent != 59000 || a.TotalWithdrawals != 1 {
		t.Fatalf("restored account: %+v ok=%v", a, ok)
	}
	if a.SourceType != SourceNRNOA || a.SourceRef != "GTB-123" {
		t.Fatalf("restored source binding: %+v", a)
	}
	if !a.RetirementNoticeSet {
		t.Fatal("restored notice lost")
	}
	if len(a.TaxRemittances) != 1 || a.TaxRemittances[0].TaxCents != 100 {
		t.Fatalf("restored tax remittances: %+v", a.TaxRemittances)
	}
	ret, ok := e2.Return("t1", "r1")
	if !ok || ret.State != ReturnInitiated || ret.AmountCents != 500 {
		t.Fatalf("restored return: %+v ok=%v", ret, ok)
	}
	// Restore tolerates foreign kinds.
	if err := e2.Restore([]persist.Snapshot{{Kind: "other.kind", Payload: []byte(`{}`)}}); err != nil {
		t.Fatal(err)
	}
}

// TestEarlyWithdrawalTaxPurePreview covers the Wave-9 withholding export:
// the pure preview matches the tax the engine records on commit (so the
// withholding ledger entry always reconciles gross = net + tax) and never
// mutates the account.
func TestEarlyWithdrawalTaxPurePreview(t *testing.T) {
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := NewAccount(opened)
	a.Contribute(100000, opened) // stamps FirstContributionAt
	beforeJSON, _ := json.Marshal(a)

	// Inside the 5-year window: 10% (100 permille).
	at := opened.AddDate(0, 6, 0)
	if got := EarlyWithdrawalTax(*a, 10000, at, 100); got != 1000 {
		t.Fatalf("preview tax = %d, want 1000", got)
	}
	// Outside the window and with a non-positive rate: zero.
	if got := EarlyWithdrawalTax(*a, 10000, opened.AddDate(5, 6, 1), 100); got != 0 {
		t.Fatalf("preview tax outside window = %d, want 0", got)
	}
	if got := EarlyWithdrawalTax(*a, 10000, at, 0); got != 0 {
		t.Fatalf("preview tax disabled rate = %d, want 0", got)
	}
	// Pure: no mutation.
	afterJSON, _ := json.Marshal(a)
	if string(afterJSON) != string(beforeJSON) {
		t.Fatal("EarlyWithdrawalTax must not mutate the account")
	}

	// The engine's recorded tax equals the preview.
	e := NewEngine()
	if _, _, err := e.Open("t1", "mem-1", opened, Source{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Contribute("t1", "mem-1", 100000, opened, Source{}, nil); err != nil {
		t.Fatal(err)
	}
	cur, _ := e.Account("t1", "mem-1")
	preview := EarlyWithdrawalTax(cur, 10000, at, 100)
	_, tr, err := e.Withdraw("t1", "mem-1", 10000, at, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tr.TaxCents != preview || tr.TaxCents != 1000 {
		t.Fatalf("engine tax %d must equal preview %d", tr.TaxCents, preview)
	}
}

// TestLinkTaxLedgerRef covers the Wave-9 withholding link: the remittance
// record binds the withholding ledger entry reference, idempotently, and
// the link survives snapshot restore.
func TestLinkTaxLedgerRef(t *testing.T) {
	e := NewEngine()
	sink := newFakeSink()
	e.AttachSink(sink)
	opened := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, _, err := e.Open("t1", "mem-1", opened, Source{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Contribute("t1", "mem-1", 100000, opened, Source{}, nil); err != nil {
		t.Fatal(err)
	}
	at := opened.AddDate(0, 6, 0)
	_, tr, err := e.Withdraw("t1", "mem-1", 10000, at, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	ref := "fcy:t1|mem-1|tx-1"
	if err := e.LinkTaxLedgerRef("t1", "mem-1", tr.ID, ref); err != nil {
		t.Fatal(err)
	}
	// Idempotent relink with the same reference.
	if err := e.LinkTaxLedgerRef("t1", "mem-1", tr.ID, ref); err != nil {
		t.Fatalf("relink must be a no-op: %v", err)
	}
	a, _ := e.Account("t1", "mem-1")
	if a.TaxRemittances[0].LedgerRef != ref {
		t.Fatalf("ledger ref not linked: %+v", a.TaxRemittances[0])
	}
	// Unknown records fail closed.
	if err := e.LinkTaxLedgerRef("t1", "mem-1", "ghost", ref); !errors.Is(err, ErrNoTaxRemittance) {
		t.Fatalf("ghost link = %v, want ErrNoTaxRemittance", err)
	}
	if err := e.LinkTaxLedgerRef("t1", "ghost", tr.ID, ref); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("ghost account link = %v, want ErrNoAccount", err)
	}
	// The link survives restore.
	e2 := NewEngine()
	if err := e2.Restore(sink.snapshots()); err != nil {
		t.Fatal(err)
	}
	a2, _ := e2.Account("t1", "mem-1")
	if len(a2.TaxRemittances) != 1 || a2.TaxRemittances[0].LedgerRef != ref {
		t.Fatalf("restored link lost: %+v", a2.TaxRemittances)
	}
}
