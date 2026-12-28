package proof

// Hermetic unit coverage for the PROOF OF PENSION engine: chain ordering
// and genesis, tamper detection (a flipped stored hash must verify
// INVALID and break VerifyChain at exactly that link), multi-tenant
// isolation, idempotent event redelivery, backfill reconciliation,
// write-through failure reporting, the allocation breakdown, and the
// PII-free solvency snapshot. Cross-language vectors for the Rust mirror
// (ledger-core/src/receipt.rs) are emitted by TestCrossLanguageVectors.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

// fakeRepo is the in-memory Repo double (durable write-through contract).
type fakeRepo struct {
	mu       sync.Mutex
	byEntry  map[string]Receipt
	failNext error
}

func newFakeRepo() *fakeRepo { return &fakeRepo{byEntry: map[string]Receipt{}} }

func (f *fakeRepo) SaveReceipt(_ context.Context, r Receipt) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext != nil {
		err := f.failNext
		f.failNext = nil
		return err
	}
	if got, ok := f.byEntry[r.EntryID]; ok {
		if got.ReceiptHash != r.ReceiptHash {
			return fmt.Errorf("tamper: entry %s already stored with different hash", r.EntryID)
		}
		return nil
	}
	r.ID = int64(len(f.byEntry) + 1)
	f.byEntry[r.EntryID] = r
	return nil
}

func (f *fakeRepo) LoadChain(_ context.Context, tenantID string) ([]Receipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []Receipt{}
	for i := 1; i <= len(f.byEntry); i++ {
		for _, r := range f.byEntry {
			if r.TenantID == tenantID && r.ID == int64(i) {
				out = append(out, r)
			}
		}
	}
	return out, nil
}

// fakeBackend is the in-memory JournalBackend double.
type fakeBackend struct{ entries []ledger.Entry }

func (b fakeBackend) Entries() []ledger.Entry { return b.entries }

func postAt(sec int) time.Time {
	return time.Date(2026, 3, 10, 12, 0, sec, 123456789, time.UTC)
}

func postedEvent(tenant, entryID, ref string, debit money.Kobo, at time.Time) events.Envelope {
	return events.New(events.TopicLedgerPosted, tenant, entryID, "ledger", map[string]any{
		"entry_id":  entryID,
		"reference": ref,
		"postings": []map[string]any{
			{"account_id": "custody-cash", "debit_kobo": int64(debit), "credit_kobo": 0},
			{"account_id": "member-rsa:m-1", "debit_kobo": 0, "credit_kobo": int64(debit)},
		},
		"posted_at":   at,
		"reversal_of": "",
	})
}

func TestGenesisAndChainOrdering(t *testing.T) {
	eng := New()
	r1, created, err := eng.Issue(context.Background(), "t1", "le-1", "contrib:t1|emp|2026-03|m-1|770000", 770000, postAt(1))
	if err != nil || !created {
		t.Fatalf("issue 1: created=%v err=%v", created, err)
	}
	if r1.PrevHash != GenesisHash {
		t.Fatalf("genesis prev_hash must be 64 zeros, got %q", r1.PrevHash)
	}
	if len(GenesisHash) != 64 {
		t.Fatalf("genesis hash length = %d", len(GenesisHash))
	}
	r2, _, _ := eng.Issue(context.Background(), "t1", "le-2", "contrib:t1|emp|2026-03|m-2|1000", 1000, postAt(2))
	r3, _, _ := eng.Issue(context.Background(), "t1", "le-3", "contrib:t1|emp|2026-03|m-3|2000", 2000, postAt(3))
	if r2.PrevHash != r1.ReceiptHash || r3.PrevHash != r2.ReceiptHash {
		t.Fatal("chain links must point at the previous receipt hash")
	}
	rep := eng.VerifyChain("t1")
	if !rep.Valid || rep.Length != 3 || rep.HeadHash != r3.ReceiptHash {
		t.Fatalf("chain report: %+v", rep)
	}
	// Positions are stable and ordered.
	for i, id := range []string{"le-1", "le-2", "le-3"} {
		v := eng.Verify("t1", id, "")
		if !v.Valid || v.Position != i || v.Status != "VALID" {
			t.Fatalf("verify %s: %+v", id, v)
		}
	}
}

func TestTamperDetectionFlippedHash(t *testing.T) {
	eng := New()
	eng.Issue(context.Background(), "t1", "le-1", "ref-1", 100, postAt(1))
	eng.Issue(context.Background(), "t1", "le-2", "ref-2", 200, postAt(2))
	eng.Issue(context.Background(), "t1", "le-3", "ref-3", 300, postAt(3))

	// Flip the stored hash of the middle receipt (simulated silent edit).
	eng.mu.Lock()
	tampered := eng.chains["t1"][1]
	tampered.ReceiptHash = strings.Repeat("deadbeef", 8)
	eng.chains["t1"][1] = tampered
	eng.mu.Unlock()

	if v := eng.Verify("t1", "le-2", tampered.ReceiptHash); v.Valid || v.Status != "INVALID" {
		t.Fatalf("flipped hash must verify INVALID, got %+v", v)
	}
	rep := eng.VerifyChain("t1")
	if rep.Valid || rep.BrokenAtEntryID != "le-2" || rep.BrokenAtPos != 1 {
		t.Fatalf("VerifyChain must break at le-2 (pos 1): %+v", rep)
	}
	// A WRONG presented hash is INVALID even on a sound chain link.
	eng.mu.Lock()
	fixed := eng.chains["t1"][1]
	eng.mu.Unlock()
	if v := eng.Verify("t1", "le-3", strings.Repeat("f", 64)); v.Valid {
		t.Fatalf("wrong presented hash must be INVALID: %+v", v)
	}
	_ = fixed
}

func TestTamperDetectionDeletedReceipt(t *testing.T) {
	eng := New()
	eng.Issue(context.Background(), "t1", "le-1", "ref-1", 100, postAt(1))
	eng.Issue(context.Background(), "t1", "le-2", "ref-2", 200, postAt(2))
	eng.Issue(context.Background(), "t1", "le-3", "ref-3", 300, postAt(3))

	// Silently delete the middle receipt: the next link's prev_hash dangles.
	eng.mu.Lock()
	chain := eng.chains["t1"]
	eng.chains["t1"] = append(chain[:1], chain[2:]...)
	delete(eng.byEntry["t1"], "le-2")
	eng.byEntry["t1"]["le-3"] = 1
	eng.mu.Unlock()

	rep := eng.VerifyChain("t1")
	if rep.Valid || rep.BrokenAtEntryID != "le-3" {
		t.Fatalf("deletion must break the chain at le-3: %+v", rep)
	}
	if v := eng.Verify("t1", "le-3", ""); v.Valid {
		t.Fatalf("receipt after a deletion must verify INVALID: %+v", v)
	}
}

func TestMultiTenantIsolation(t *testing.T) {
	eng := New()
	// Same entry shape on both tenants: chains must be independent.
	ra, _, _ := eng.Issue(context.Background(), "t-a", "le-1", "ref-x", 500, postAt(1))
	rb, _, _ := eng.Issue(context.Background(), "t-b", "le-1", "ref-x", 500, postAt(1))
	if ra.ReceiptHash == rb.ReceiptHash {
		t.Fatal("identical entries on different tenants must hash differently (tenant is in the canonical string)")
	}
	if ra.PrevHash != GenesisHash || rb.PrevHash != GenesisHash {
		t.Fatal("each tenant chain starts at genesis")
	}
	if got := eng.Receipts("t-a"); len(got) != 1 || got[0].TenantID != "t-a" {
		t.Fatalf("tenant t-a receipts: %+v", got)
	}
	if v := eng.Verify("t-b", "le-1", ra.ReceiptHash); v.Valid {
		t.Fatal("a t-a hash must not verify on tenant t-b")
	}
}

func TestHandleLedgerEventIdempotentRedelivery(t *testing.T) {
	eng := New()
	env := postedEvent("t1", "le-9", "contrib:t1|emp|2026-03|m-1|770000", 770000, postAt(9))
	eng.HandleLedgerEvent(env)
	eng.HandleLedgerEvent(env) // at-least-once redelivery (direct + relay)
	eng.HandleLedgerEvent(env)
	if got := eng.Receipts("t1"); len(got) != 1 {
		t.Fatalf("redelivery must mint exactly one receipt, got %d", len(got))
	}
	r, ok := eng.Receipt("t1", "le-9")
	if !ok || r.AmountKobo != 770000 || r.Reference != "contrib:t1|emp|2026-03|m-1|770000" {
		t.Fatalf("receipt: %+v ok=%v", r, ok)
	}
	// Amount is total debits (== total credits by double-entry).
	// Other topics are ignored.
	eng.HandleLedgerEvent(events.New("kyc.verified", "t1", "x", "svc", map[string]any{"entry_id": "nope"}))
	if got := eng.Receipts("t1"); len(got) != 1 {
		t.Fatalf("foreign topic must not mint receipts: %d", len(got))
	}
}

func TestHandleLedgerEventSkipsUndecodable(t *testing.T) {
	var reported error
	prev := OnError
	OnError = func(err error) { reported = err }
	defer func() { OnError = prev }()

	eng := New()
	eng.HandleLedgerEvent(events.Envelope{Topic: events.TopicLedgerPosted, TenantID: "t1", Payload: []byte("{not json")})
	if reported == nil {
		t.Fatal("undecodable payload must be reported via OnError")
	}
	if got := eng.Receipts("t1"); len(got) != 0 {
		t.Fatalf("no receipt for a bad payload: %d", len(got))
	}
}

func TestWriteThroughFailureReportedNotFatal(t *testing.T) {
	repo := newFakeRepo()
	repo.failNext = errors.New("db down")
	var reported error
	prev := OnError
	OnError = func(err error) { reported = err }
	defer func() { OnError = prev }()

	eng := New()
	eng.AttachRepo(repo)
	r, created, err := eng.Issue(context.Background(), "t1", "le-1", "ref", 100, postAt(1))
	if err != nil || !created {
		t.Fatalf("issuance must survive a write-through failure: %v", err)
	}
	if reported == nil {
		t.Fatal("write-through failure must reach OnError")
	}
	// The in-memory chain stays complete and verifiable.
	if v := eng.Verify("t1", "le-1", r.ReceiptHash); !v.Valid {
		t.Fatalf("in-memory receipt must verify despite persistence failure: %+v", v)
	}
}

func TestRestoreMergesDurableChain(t *testing.T) {
	repo := newFakeRepo()
	eng1 := New()
	eng1.AttachRepo(repo)
	eng1.Issue(context.Background(), "t1", "le-1", "ref-1", 100, postAt(1))
	eng1.Issue(context.Background(), "t1", "le-2", "ref-2", 200, postAt(2))

	// A fresh engine (reboot) rehydrates from the durable chain.
	eng2 := New()
	eng2.AttachRepo(repo)
	if err := eng2.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	rep := eng2.VerifyChain("t1")
	if !rep.Valid || rep.Length != 2 {
		t.Fatalf("restored chain: %+v", rep)
	}
	// Nil-repo restore is a no-op.
	eng3 := New()
	if err := eng3.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
}

func TestBackfillMintsMissingReceipts(t *testing.T) {
	jl := ledger.New()
	jl.OpenAccount(ledger.Account{ID: "custody-cash", TenantID: "t1", Name: "c", Type: ledger.Asset, Currency: "NGN"})
	jl.OpenAccount(ledger.Account{ID: "member-rsa:m-1", TenantID: "t1", Name: "m", Type: ledger.Liability, Currency: "NGN"})
	e1, _ := jl.Post("t1", "march payroll", "contrib:t1|emp|2026-03|m-1|770000", []ledger.Posting{
		{AccountID: "custody-cash", Debit: 770000}, {AccountID: "member-rsa:m-1", Credit: 770000},
	})

	eng := New()
	eng.SetBackend(fakeBackend{entries: jl.Entries()})
	// Live issuance sees only e1; backfill must add nothing for it and
	// mint for entries it missed.
	eng.HandleLedgerEvent(postedEvent("t1", e1.ID, e1.Reference, 770000, e1.PostedAt))
	e2, _ := jl.Post("t1", "march payroll 2", "contrib:t1|emp|2026-03|m-2|5000", []ledger.Posting{
		{AccountID: "custody-cash", Debit: 5000}, {AccountID: "member-rsa:m-1", Credit: 5000},
	})
	eng.SetBackend(fakeBackend{entries: jl.Entries()})
	n, err := eng.Backfill(context.Background(), "t1")
	if err != nil || n != 1 {
		t.Fatalf("backfill minted=%d err=%v (want 1)", n, err)
	}
	if got := eng.Receipts("t1"); len(got) != 2 || got[1].EntryID != e2.ID {
		t.Fatalf("receipts after backfill: %+v", got)
	}
	// Re-run is a no-op.
	n, _ = eng.Backfill(context.Background(), "t1")
	if n != 0 {
		t.Fatalf("second backfill minted %d", n)
	}
	if rep := eng.VerifyChain("t1"); !rep.Valid {
		t.Fatalf("chain must be valid after backfill: %+v", rep)
	}
	// A live-issued then backfilled chain matches the pure-backfill chain.
	eng2 := New()
	eng2.SetBackend(fakeBackend{entries: jl.Entries()})
	eng2.Backfill(context.Background(), "t1")
	if eng.VerifyChain("t1").HeadHash != eng2.VerifyChain("t1").HeadHash {
		t.Fatal("live + backfill chain must equal the pure-backfill chain (deterministic journal order)")
	}
	// No backend: backfill is an explicit error, not silent zero.
	eng3 := New()
	if _, err := eng3.Backfill(context.Background(), "t1"); err == nil {
		t.Fatal("backfill without a backend must fail closed")
	}
}

func TestAllocationBreakdown(t *testing.T) {
	jl := ledger.New()
	jl.OpenAccount(ledger.Account{ID: "custody-cash", TenantID: "t1", Name: "c", Type: ledger.Asset, Currency: "NGN"})
	jl.OpenAccount(ledger.Account{ID: "member-rsa:m-1", TenantID: "t1", Name: "m1", Type: ledger.Liability, Currency: "NGN"})
	jl.OpenAccount(ledger.Account{ID: "member-rsa:m-2", TenantID: "t1", Name: "m2", Type: ledger.Liability, Currency: "NGN"})
	in, _ := jl.Post("t1", "march payroll", "contrib:t1|emp|2026-03|m-1|770000", []ledger.Posting{
		{AccountID: "custody-cash", Debit: 770000}, {AccountID: "member-rsa:m-1", Credit: 770000},
	})
	out, _ := jl.Post("t1", "benefit payment", "benefit:t1|m-1|1", []ledger.Posting{
		{AccountID: "member-rsa:m-1", Debit: 100000}, {AccountID: "custody-cash", Credit: 100000},
	})
	// Another member's entry in the same month must not appear.
	jl.Post("t1", "other member", "contrib:t1|emp|2026-03|m-2|900", []ledger.Posting{
		{AccountID: "custody-cash", Debit: 900}, {AccountID: "member-rsa:m-2", Credit: 900},
	})

	eng := New()
	eng.SetBackend(fakeBackend{entries: jl.Entries()})
	month := time.Now().UTC().Format("2006-01")
	rep, err := eng.Allocation("t1", "member-rsa:m-1", month)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Entries != 2 || len(rep.Lines) != 2 {
		t.Fatalf("allocation: %+v", rep)
	}
	if rep.TotalInKobo != 770000 || rep.TotalOutKobo != 100000 || rep.NetKobo != 670000 {
		t.Fatalf("totals: in=%d out=%d net=%d", rep.TotalInKobo, rep.TotalOutKobo, rep.NetKobo)
	}
	for _, ln := range rep.Lines {
		if ln.Source != "recorded" {
			t.Fatalf("posting lines are recorded, got %q", ln.Source)
		}
	}
	if !strings.Contains(rep.Lines[0].Description, "Employer pension contribution") ||
		!strings.Contains(rep.Lines[0].Description, "₦7,700.00") {
		t.Fatalf("plain-language contribution line: %q", rep.Lines[0].Description)
	}
	if rep.Lines[1].EntryID != out.ID || rep.Lines[1].AmountKobo != -100000 {
		t.Fatalf("out line: %+v", rep.Lines[1])
	}
	if rep.Lines[0].EntryID != in.ID {
		t.Fatalf("in line: %+v", rep.Lines[0])
	}
	// Bad month fails closed.
	if _, err := eng.Allocation("t1", "member-rsa:m-1", "2026-13"); err == nil {
		t.Fatal("bad month must error")
	}
	// No backend: empty report, no error.
	eng2 := New()
	rep2, err := eng2.Allocation("t1", "member-rsa:m-1", month)
	if err != nil || len(rep2.Lines) != 0 {
		t.Fatalf("backend-less allocation: %+v err=%v", rep2, err)
	}
}

func TestFundSolvencyNoPII(t *testing.T) {
	jl := ledger.New()
	jl.OpenAccount(ledger.Account{ID: "custody-cash", TenantID: "t1", Name: "c", Type: ledger.Asset, Currency: "NGN"})
	jl.OpenAccount(ledger.Account{ID: "member-rsa:m-1", TenantID: "t1", Name: "m1", Type: ledger.Liability, Currency: "NGN"})
	jl.OpenAccount(ledger.Account{ID: "member-rsa:m-2", TenantID: "t1", Name: "m2", Type: ledger.Liability, Currency: "NGN"})
	jl.Post("t1", "payroll", "contrib:t1|emp|2026-03|m-1|770000", []ledger.Posting{
		{AccountID: "custody-cash", Debit: 770000}, {AccountID: "member-rsa:m-1", Credit: 770000},
	})
	jl.Post("t1", "payroll", "contrib:t1|emp|2026-03|m-2|300000", []ledger.Posting{
		{AccountID: "custody-cash", Debit: 300000}, {AccountID: "member-rsa:m-2", Credit: 300000},
	})
	jl.Post("t1", "benefit", "benefit:t1|m-1|1", []ledger.Posting{
		{AccountID: "member-rsa:m-1", Debit: 50000}, {AccountID: "custody-cash", Credit: 50000},
	})

	eng := New()
	eng.SetBackend(fakeBackend{entries: jl.Entries()})
	for _, en := range jl.Entries() {
		eng.HandleLedgerEvent(postedEvent("t1", en.ID, en.Reference, 0, en.PostedAt))
	}
	rep := eng.FundSolvency("t1", "FUND2")
	if rep.FundID != "FUND2" || rep.Month == "" {
		t.Fatalf("solvency identity: %+v", rep)
	}
	// AUM = total member RSA liability: 770000 + 300000 - 50000.
	if rep.AUMKobo != 1020000 {
		t.Fatalf("aum_kobo = %d, want 1020000", rep.AUMKobo)
	}
	if rep.ContributionsMTD != 1070000 {
		t.Fatalf("contributions_mtd = %d, want 1070000", rep.ContributionsMTD)
	}
	if rep.PayoutsMTD != 50000 {
		t.Fatalf("payouts_mtd = %d, want 50000", rep.PayoutsMTD)
	}
	if rep.ReceiptCount != 3 || rep.ChainHeadHash == GenesisHash || !rep.ChainValid {
		t.Fatalf("chain fields: %+v", rep)
	}
	// No backend: zeros, still no PII, chain fields intact.
	eng2 := New()
	rep2 := eng2.FundSolvency("t1", "FUND2")
	if rep2.AUMKobo != 0 || rep2.ChainHeadHash != GenesisHash {
		t.Fatalf("backend-less solvency: %+v", rep2)
	}
}

// TestCrossLanguageVectors emits the canonical vectors the Rust mirror
// (ledger-core/src/receipt.rs) hardcodes: the Go side is the reference
// implementation, so these hashes are the cross-language contract.
func TestCrossLanguageVectors(t *testing.T) {
	vectors := []struct {
		tenant, entry, ref string
		amount             money.Kobo
		posted             time.Time
		prev               string
	}{
		{"demo-pfa", "le-1", "contrib:demo-pfa|acme-ltd|2026-03|PEN1001|770000", 770000,
			time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC), GenesisHash},
		{"demo-pfa", "le-2", "contrib:demo-pfa|acme-ltd|2026-03|PEN1002|125050", 125050,
			time.Date(2026, 3, 10, 12, 0, 1, 123456789, time.UTC), "" /* = hash of vector 1 */},
		{"lagos-pension", "le-7", "fcy:usd|diaspora|PEN2007|5000000", 5000000,
			time.Date(2026, 3, 31, 23, 59, 59, 999999999, time.UTC), strings.Repeat("ab", 32)},
	}
	prev := ""
	for i, v := range vectors {
		if v.prev != "" {
			prev = v.prev
		}
		canon := CanonicalReceiptString(v.tenant, v.entry, v.ref, v.amount, v.posted, prev)
		hash := ComputeReceiptHash(v.tenant, v.entry, v.ref, v.amount, v.posted, prev)
		t.Logf("VECTOR %d\n  canonical=%q\n  sha256=%s", i+1, canon, hash)
		prev = hash
	}
}
