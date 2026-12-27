package tbledger

import (
	"context"
	"errors"
	"strings"
	"testing"

	tb "github.com/tigerbeetle/tigerbeetle-go"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/tbgate"
)

// Track B compile-time seams (internal/ledgerswitch.CtxEngine,
// internal/ledgerparity.TBJournalSource) — asserted structurally here so
// this package stays free of Track B imports.
var _ interface { // ledgerswitch.CtxEngine
	OpenAccount(context.Context, ledger.Account) error
	Post(context.Context, string, string, string, []ledger.Posting) (ledger.Entry, error)
} = (*Engine)(nil)

var _ interface { // ledgerparity.TBJournalSource
	TBJournal(context.Context, string) ([]tbgate.Entry, error)
} = (*Engine)(nil)

// fakeRegistry records MappingStore calls for the write-through tests.
type fakeRegistry struct {
	upserts []Mapping
	err     error
}

func (f *fakeRegistry) UpsertMapping(_ context.Context, _ string, m Mapping) error {
	if f.err != nil {
		return f.err
	}
	f.upserts = append(f.upserts, m)
	return nil
}

func (f *fakeRegistry) MappingByTBID(_ context.Context, _, tbID string) (Mapping, error) {
	for _, m := range f.upserts {
		if m.TBID == tbID {
			return m, nil
		}
	}
	return Mapping{}, errors.New("not found")
}

func openPair(t *testing.T, e *Engine, tenant string) {
	t.Helper()
	for _, a := range []ledger.Account{
		{ID: "cash", TenantID: tenant, Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"},
		{ID: "rsa", TenantID: tenant, Name: "Member RSA", Type: ledger.Liability, Currency: "NGN"},
		{ID: "fee", TenantID: tenant, Name: "Admin Fee Income", Type: ledger.Income, Currency: "NGN"},
	} {
		if err := e.OpenAccount(context.Background(), a); err != nil {
			t.Fatalf("OpenAccount(%s): %v", a.ID, err)
		}
	}
}

func TestEngineFailClosedWithoutClient(t *testing.T) {
	e := New(nil)
	ctx := context.Background()
	if err := e.OpenAccount(ctx, ledger.Account{ID: "x", TenantID: "t", Type: ledger.Asset, Currency: "NGN"}); !errors.Is(err, ErrNoClient) {
		t.Fatalf("OpenAccount = %v, want ErrNoClient", err)
	}
	if _, err := e.Post(ctx, "t", "m", "r", nil); !errors.Is(err, ErrNoClient) {
		t.Fatalf("Post = %v, want ErrNoClient", err)
	}
	if _, err := e.Balance(ctx, "x"); !errors.Is(err, ErrNoClient) {
		t.Fatalf("Balance = %v, want ErrNoClient", err)
	}
	if _, err := e.Journal(ctx, "t", "x"); !errors.Is(err, ErrNoClient) {
		t.Fatalf("Journal = %v, want ErrNoClient", err)
	}
}

func TestOpenAccountIdempotent(t *testing.T) {
	fc := NewFakeClient()
	reg := &fakeRegistry{}
	e := New(fc)
	e.AttachRegistry(reg)
	ctx := context.Background()
	a := ledger.Account{ID: "cash", TenantID: "t1", Name: "Cash", Type: ledger.Asset, Currency: "NGN"}
	for i := 0; i < 3; i++ {
		if err := e.OpenAccount(ctx, a); err != nil {
			t.Fatalf("re-open %d: %v", i, err)
		}
	}
	if got := len(fc.Accounts); got != 1 {
		t.Fatalf("cluster holds %d accounts, want 1 (AccountExists is idempotent success)", got)
	}
	if got := len(fc.CreateAccountsCalls); got != 3 {
		t.Fatalf("CreateAccounts called %d times, want 3", got)
	}
	if got := len(reg.upserts); got != 3 {
		t.Fatalf("registry write-through %d times, want 3 (idempotent upsert)", got)
	}
	m := reg.upserts[0]
	if m.TBID == "" || m.TBLedger != int(LedgerNGN) || m.Currency != "NGN" || m.AccountID != "cash" {
		t.Fatalf("mapping payload wrong: %+v", m)
	}
	// Reverse lookup by tb_id resolves the account.
	back, err := reg.MappingByTBID(ctx, "t1", m.TBID)
	if err != nil || back.AccountID != "cash" {
		t.Fatalf("reverse lookup = %+v, %v", back, err)
	}
}

func TestPostAtomicLinkedChain(t *testing.T) {
	fc := NewFakeClient()
	e := New(fc)
	openPair(t, e, "t1")
	ctx := context.Background()

	// One debit (cash) funding two credits (rsa + fee) -> two transfers,
	// chained: linked on all but the last event.
	ent, err := e.Post(ctx, "t1", "contribution", "ref-1", []ledger.Posting{
		{AccountID: "cash", Debit: money.NGN(100)},
		{AccountID: "rsa", Credit: money.NGN(95)},
		{AccountID: "fee", Credit: money.NGN(5)},
	})
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	if ent.ID == "" || ent.Reference != "ref-1" || len(ent.Postings) != 3 {
		t.Fatalf("entry shape: %+v", ent)
	}
	if len(fc.CreateTransfersCalls) != 1 {
		t.Fatalf("want ONE CreateTransfers batch, got %d", len(fc.CreateTransfersCalls))
	}
	chain := fc.CreateTransfersCalls[0]
	if len(chain) != 2 {
		t.Fatalf("want 2 transfers in the chain, got %d", len(chain))
	}
	for i, tr := range chain {
		if tr.Ledger != LedgerNGN || tr.Code != transferCode {
			t.Fatalf("transfer %d ledger/code wrong: %+v", i, tr)
		}
		if lo, hi := tr.Amount.Uint64(); hi != 0 || lo == 0 {
			t.Fatalf("transfer %d amount must fit u64: %+v", i, tr.Amount)
		}
		linked := tb.TransferFlags{Linked: true}.ToUint16()&tr.Flags != 0
		if i < len(chain)-1 && !linked {
			t.Fatalf("transfer %d must be linked (atomic chain)", i)
		}
		if i == len(chain)-1 && linked {
			t.Fatal("last transfer must close the chain (linked=false)")
		}
	}
	total := chain[0].Amount.BigInt().Uint64() + chain[1].Amount.BigInt().Uint64()
	if total != uint64(money.NGN(100)) {
		t.Fatalf("chain total = %d, want %d", total, money.NGN(100))
	}
	// Balances read back from the cluster, sign-normal by account type.
	if bal, err := e.Balance(ctx, "cash"); err != nil || bal != money.NGN(100) {
		t.Fatalf("cash balance = %v, %v; want 100.00", bal, err)
	}
	if bal, err := e.Balance(ctx, "rsa"); err != nil || bal != money.NGN(95) {
		t.Fatalf("rsa balance = %v, %v; want 95.00", bal, err)
	}
	if bal, err := e.Balance(ctx, "fee"); err != nil || bal != money.NGN(5) {
		t.Fatalf("fee balance = %v, %v; want 5.00", bal, err)
	}
}

func TestRepostIdempotentNoDoubleApply(t *testing.T) {
	fc := NewFakeClient()
	e := New(fc)
	openPair(t, e, "t1")
	ctx := context.Background()
	postings := []ledger.Posting{
		{AccountID: "cash", Debit: money.NGN(50)},
		{AccountID: "rsa", Credit: money.NGN(50)},
	}
	if _, err := e.Post(ctx, "t1", "dup", "ref-dup", postings); err != nil {
		t.Fatalf("first Post: %v", err)
	}
	if _, err := e.Post(ctx, "t1", "dup", "ref-dup", postings); !errors.Is(err, ErrDuplicateRef) {
		t.Fatalf("repost = %v, want ErrDuplicateRef", err)
	}
	if len(fc.Transfers) != 1 {
		t.Fatalf("cluster holds %d transfers, want 1 (no double-apply)", len(fc.Transfers))
	}
	if bal, _ := e.Balance(ctx, "cash"); bal != money.NGN(50) {
		t.Fatalf("cash balance after repost = %v, want 50.00 (no double-apply)", bal)
	}
	// Same reference with DIFFERENT content is a hard error, never a
	// silent id-conflict.
	_, err := e.Post(ctx, "t1", "dup", "ref-dup", []ledger.Posting{
		{AccountID: "cash", Debit: money.NGN(60)},
		{AccountID: "rsa", Credit: money.NGN(60)},
	})
	if err == nil || errors.Is(err, ErrDuplicateRef) {
		t.Fatalf("same-ref/different-content = %v, want hard error", err)
	}
	if bal, _ := e.Balance(ctx, "cash"); bal != money.NGN(50) {
		t.Fatalf("balance moved on conflicting repost: %v", bal)
	}
}

func TestPostValidation(t *testing.T) {
	fc := NewFakeClient()
	e := New(fc)
	openPair(t, e, "t1")
	ctx := context.Background()
	if _, err := e.Post(ctx, "t1", "m", "r1", []ledger.Posting{
		{AccountID: "ghost", Debit: money.NGN(1)},
		{AccountID: "rsa", Credit: money.NGN(1)},
	}); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("unknown account = %v, want ErrNoAccount", err)
	}
	if _, err := e.Post(ctx, "t1", "m", "r2", []ledger.Posting{
		{AccountID: "cash", Debit: money.NGN(1)},
		{AccountID: "rsa", Credit: money.NGN(2)},
	}); !errors.Is(err, ErrUnbalanced) {
		t.Fatalf("unbalanced = %v, want ErrUnbalanced", err)
	}
	if _, err := e.Post(ctx, "t1", "m", "r3", []ledger.Posting{
		{AccountID: "cash", Debit: money.NGN(1), Credit: money.NGN(1)},
	}); err == nil {
		t.Fatal("double-sided posting must be rejected")
	}
	if len(fc.Transfers) != 0 {
		t.Fatalf("rejected posts must apply nothing, cluster holds %d transfers", len(fc.Transfers))
	}
}

func TestJournalParityFeed(t *testing.T) {
	fc := NewFakeClient()
	e := New(fc)
	openPair(t, e, "t1")
	ctx := context.Background()
	for _, p := range [][]ledger.Posting{
		{{AccountID: "cash", Debit: money.NGN(100)}, {AccountID: "rsa", Credit: money.NGN(100)}},
		{{AccountID: "rsa", Debit: money.NGN(30)}, {AccountID: "cash", Credit: money.NGN(30)}},
	} {
		if _, err := e.Post(ctx, "t1", "m", "ref-"+p[0].AccountID, p); err != nil {
			t.Fatalf("Post: %v", err)
		}
	}
	lines, err := e.Journal(ctx, "t1", "cash")
	if err != nil {
		t.Fatalf("Journal: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("Journal returned %d lines, want 2", len(lines))
	}
	if lines[0].AccountID != "cash" || lines[0].Debit != money.NGN(100) || lines[0].Credit != 0 {
		t.Fatalf("line 0 = %+v, want debit 100.00 on cash", lines[0])
	}
	if lines[1].AccountID != "cash" || lines[1].Credit != money.NGN(30) || lines[1].Debit != 0 {
		t.Fatalf("line 1 = %+v, want credit 30.00 on cash", lines[1])
	}
	// The fake must have been queried with a debit+credit filter on the
	// derived account id.
	f := fc.FilterCalls[len(fc.FilterCalls)-1]
	if f.AccountID != AccountID("t1", "cash") {
		t.Fatal("filter did not target the derived account id")
	}
	flags := f.AccountFilterFlags()
	if !flags.Debits || !flags.Credits {
		t.Fatalf("filter flags = %+v, want debits+credits", flags)
	}
}

func TestTBJournalMatchesPGPostingShape(t *testing.T) {
	fc := NewFakeClient()
	e := New(fc)
	openPair(t, e, "t1")
	ctx := context.Background()
	// 1 debit : 2 credits — the parity feed must reproduce the ORIGINAL
	// posting lines (one per posting), not the raw transfer legs.
	if _, err := e.Post(ctx, "t1", "split", "ref-split", []ledger.Posting{
		{AccountID: "cash", Debit: money.NGN(100)},
		{AccountID: "rsa", Credit: money.NGN(95)},
		{AccountID: "fee", Credit: money.NGN(5)},
	}); err != nil {
		t.Fatalf("Post: %v", err)
	}
	lines, err := e.TBJournal(ctx, "t1")
	if err != nil {
		t.Fatalf("TBJournal: %v", err)
	}
	want := []tbgate.Entry{
		{AccountID: "cash", Debit: money.NGN(100)},
		{AccountID: "rsa", Credit: money.NGN(95)},
		{AccountID: "fee", Credit: money.NGN(5)},
	}
	if len(lines) != len(want) {
		t.Fatalf("TBJournal = %+v, want %+v", lines, want)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("line %d = %+v, want %+v", i, lines[i], want[i])
		}
	}
	// Tenant filter: an unknown tenant yields an empty journal, no error.
	if other, err := e.TBJournal(ctx, "t-other"); err != nil || len(other) != 0 {
		t.Fatalf("tenant filter = %+v, %v; want empty", other, err)
	}
	// Entries mirrors the posting-order journal.
	if entries := e.Entries(); len(entries) != 1 || entries[0].Reference != "ref-split" {
		t.Fatalf("Entries = %+v", entries)
	}
	// And the feed is line-for-line equal to the equivalent PG replay
	// shape — this is exactly what tbgate.LedgerParity asserts.
	pgShape := []tbgate.Entry{
		{AccountID: "cash", Debit: money.NGN(100)},
		{AccountID: "rsa", Credit: money.NGN(95)},
		{AccountID: "fee", Credit: money.NGN(5)},
	}
	if err := tbgate.LedgerParity(pgShape, lines); err != nil {
		t.Fatalf("parity against PG-shaped journal: %v", err)
	}
}

func TestMappingWriteThroughNeverFatal(t *testing.T) {
	fc := NewFakeClient()
	reg := &fakeRegistry{err: errors.New("db down")}
	var onErr []error
	old := OnError
	OnError = func(err error) { onErr = append(onErr, err) }
	defer func() { OnError = old }()

	e := New(fc)
	e.AttachRegistry(reg)
	a := ledger.Account{ID: "cash", TenantID: "t1", Type: ledger.Asset, Currency: "NGN"}
	if err := e.OpenAccount(context.Background(), a); err != nil {
		t.Fatalf("registry failure must never fail OpenAccount: %v", err)
	}
	if len(onErr) != 1 {
		t.Fatalf("OnError not called for registry failure: %v", onErr)
	}
	if len(fc.Accounts) != 1 {
		t.Fatal("account must exist in the cluster despite registry failure")
	}
}

// Wave 31: a journal entry whose pairing exceeds the v0.17.0 per-request
// event bound (8189) is rejected client-side before touching the cluster
// — the linked chain must stay one atomic request, so chunking is
// impossible and the caller must split the entry.
func TestPostRejectsOversizedBatch(t *testing.T) {
	fc := NewFakeClient()
	e := New(fc)
	openPair(t, e, "t1")
	ctx := context.Background()

	over := []ledger.Posting{{AccountID: "cash", Debit: money.Kobo(MaxBatchTransfers + 1)}}
	for i := 0; i < MaxBatchTransfers+1; i++ {
		over = append(over, ledger.Posting{AccountID: "rsa", Credit: 1})
	}
	if _, err := e.Post(ctx, "t1", "m", "too-big", over); err == nil ||
		!strings.Contains(err.Error(), "request limit") {
		t.Fatalf("oversized batch = %v, want request-limit rejection", err)
	}
	if len(fc.CreateTransfersCalls) != 0 {
		t.Fatalf("oversized batch must never reach the cluster, got %d CreateTransfers calls",
			len(fc.CreateTransfersCalls))
	}

	// Exactly at the bound is accepted: one linked request.
	atLimit := []ledger.Posting{{AccountID: "cash", Debit: money.Kobo(MaxBatchTransfers)}}
	for i := 0; i < MaxBatchTransfers; i++ {
		atLimit = append(atLimit, ledger.Posting{AccountID: "rsa", Credit: 1})
	}
	if _, err := e.Post(ctx, "t1", "m", "at-limit", atLimit); err != nil {
		t.Fatalf("at-limit batch = %v, want success", err)
	}
	if got := len(fc.CreateTransfersCalls[len(fc.CreateTransfersCalls)-1]); got != MaxBatchTransfers {
		t.Fatalf("at-limit chain = %d transfers, want %d", got, MaxBatchTransfers)
	}
}
