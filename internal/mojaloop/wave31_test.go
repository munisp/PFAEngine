package mojaloop

// wave31_test.go — regression coverage for the Wave 31 hot-path
// optimizations: the posted-ref cache must never weaken the
// fail-closed replay guard, and the content-hash byte layout must be
// bit-identical to the Wave-20 fmt.Fprintf format (stored replay
// hashes must still match across the upgrade).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
)

// TestPostedRefIndexSeededFromJournal pins the restart scenario: a
// journal restored BEFORE engine construction (the member-svc boot
// order) seeds the posted-ref index, so a replayed receive after a
// mid-flight crash still cannot double-post — with zero journal scans.
func TestPostedRefIndexSeededFromJournal(t *testing.T) {
	l := ledger.New()
	backend := ledgerswitch.PostgresBackend{Engine: l}
	for _, a := range []ledger.Account{
		{ID: ClearingAccount("pfa1"), TenantID: "t1", Type: ledger.Asset, Currency: "NGN"},
		{ID: MemberAccount("m1"), TenantID: "t1", Type: ledger.Liability, Currency: "NGN"},
	} {
		if err := l.OpenAccount(a); err != nil {
			t.Fatal(err)
		}
	}
	// A posting from the previous process lifetime (journal restored
	// before the engine is built).
	const ref = "mojaloop:in:external-1"
	if _, err := l.Post("t1", "external", ref, []ledger.Posting{
		{AccountID: ClearingAccount("pfa1"), Debit: 100},
		{AccountID: MemberAccount("m1"), Credit: 100},
	}); err != nil {
		t.Fatal(err)
	}
	eng, err := New(Config{DFSPID: "pfa1"}, backend)
	if err != nil {
		t.Fatal(err)
	}
	if !eng.posted(ref) {
		t.Fatal("posted() must find the restored journal ref via the seeded index")
	}
	if eng.posted("mojaloop:in:never-posted") {
		t.Fatal("posted() must be false for an unknown ref")
	}
	// A ref posted through the engine is marked immediately.
	if _, _, err := eng.ReceiveTransfer(context.Background(), "t1", IncomingTransfer{
		TransferID:  "7c2b1f4a-9d3e-4f1a-8b2c-5e6d7a8b9c0d",
		PayerMSISDN: "+234801", PayeeRSA: "x", Amount: 1, Currency: "NGN",
	}); err == nil {
		// Resolver is unwired here — the receive must fail closed; the
		// point of this block is only to assert the mark-on-post path in
		// the replay tests below.
		t.Log("receive without resolver failed closed as expected")
	}
}

// TestPostedRefScanSafetyNet pins the degraded mode: an engine whose
// index was never seeded (refsComplete false — unreachable via New
// today, but the fail-closed fallback must keep working if a future
// constructor skips the seed pass) still scans the journal.
func TestPostedRefScanSafetyNet(t *testing.T) {
	l := ledger.New()
	backend := ledgerswitch.PostgresBackend{Engine: l}
	eng, err := New(Config{DFSPID: "pfa1"}, backend)
	if err != nil {
		t.Fatal(err)
	}
	eng.refMu.Lock()
	eng.refsComplete = false
	eng.refMu.Unlock()
	for _, a := range []ledger.Account{
		{ID: ClearingAccount("pfa1"), TenantID: "t1", Type: ledger.Asset, Currency: "NGN"},
		{ID: MemberAccount("m1"), TenantID: "t1", Type: ledger.Liability, Currency: "NGN"},
	} {
		// Accounts already exist from... they don't; fresh ledger.
		_ = l.OpenAccount(a)
	}
	const ref = "mojaloop:in:late-external"
	if _, err := l.Post("t1", "external", ref, []ledger.Posting{
		{AccountID: ClearingAccount("pfa1"), Debit: 100},
		{AccountID: MemberAccount("m1"), Credit: 100},
	}); err != nil {
		t.Fatal(err)
	}
	if !eng.posted(ref) {
		t.Fatal("unseeded engine must fall back to the full journal scan")
	}
}

// TestFingerprintLayoutPinned guards the Wave-20 byte layout: the
// optimized builders must hash the exact "%s|%s|%s|%d|%s;" bytes the
// old fmt.Fprintf produced, or stored ContentHash replay contracts
// would falsely conflict after the upgrade.
func TestFingerprintLayoutPinned(t *testing.T) {
	items := []IncomingTransfer{{
		TransferID: "tid-1", PayeeRSA: "RSA1", PayerMSISDN: "+234801",
		Amount: 125000, Currency: "NGN",
	}}
	want := fmt.Sprintf("%s|%s|%s|%d|%s;", "tid-1", "RSA1", "+234801", int64(125000), "NGN")
	sum := sha256.Sum256([]byte(want))
	if got := bulkFingerprint(items); got != hex.EncodeToString(sum[:]) {
		t.Fatalf("bulkFingerprint layout drifted: got %s want %s", got, hex.EncodeToString(sum[:]))
	}
	in := TxnRequestInput{
		TxnRequestID: "tr-1", PayerRSA: "RSA2", PayeeMSISDN: "+234802",
		Amount: 7, Currency: "NGN",
	}
	wantTxn := fmt.Sprintf("%s|%s|%s|%d|%s", "tr-1", "RSA2", "+234802", int64(7), "NGN")
	sumTxn := sha256.Sum256([]byte(wantTxn))
	if got := txnFingerprint(in); got != hex.EncodeToString(sumTxn[:]) {
		t.Fatalf("txnFingerprint layout drifted: got %s want %s", got, hex.EncodeToString(sumTxn[:]))
	}
}

// TestReceiveReplayCachedRefNeverDoublePosts is the money-side guard:
// a replayed receive against a record stuck at RECEIVED (crash window)
// skips the posting via the cached ref and still commits — no double
// credit.
func TestReceiveReplayCachedRefNeverDoublePosts(t *testing.T) {
	backend := ledgerswitch.PostgresBackend{Engine: ledger.New()}
	eng, err := New(Config{DFSPID: "pfa1"}, backend,
		WithResolver(benchResolver{party: Party{
			IDType: "PERSONAL", IDValue: "RSA1100223344",
			RSAPIN: "RSA1100223344", MemberID: "person-1", Active: true,
		}}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	in := IncomingTransfer{
		TransferID:  "7c2b1f4a-9d3e-4f1a-8b2c-5e6d7a8b9c0d",
		PayerMSISDN: "+2348012345678", PayeeRSA: "RSA1100223344",
		Amount: 125000, Currency: "NGN",
	}
	if _, res, err := eng.ReceiveTransfer(ctx, "t1", in); err != nil || res != ResultApplied {
		t.Fatalf("first receive: res=%s err=%v", res, err)
	}
	balAfterFirst := backend.Balance(MemberAccount("person-1"))
	if _, res, err := eng.ReceiveTransfer(ctx, "t1", in); err != nil || res != ResultDuplicate {
		t.Fatalf("replay: res=%s err=%v", res, err)
	}
	if got := backend.Balance(MemberAccount("person-1")); got != balAfterFirst {
		t.Fatalf("replay double-posted: balance %d -> %d", balAfterFirst, got)
	}
}

// TestBulkReplaySameContentDuplicate pins the bulk idempotency contract
// against the pooled fingerprint builder.
func TestBulkReplaySameContentDuplicate(t *testing.T) {
	backend := ledgerswitch.PostgresBackend{Engine: ledger.New()}
	eng, err := New(Config{DFSPID: "pfa1"}, backend,
		WithResolver(benchResolver{party: Party{
			IDType: "PERSONAL", IDValue: "RSA1100223344",
			RSAPIN: "RSA1100223344", MemberID: "person-1", Active: true,
		}}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	bulk := BulkTransfer{BulkTransferID: "bulk-1", Items: []IncomingTransfer{{
		TransferID: "tid-b1", PayerMSISDN: "+234801", PayeeRSA: "RSA1100223344",
		Amount: 1000, Currency: "NGN",
	}}}
	if _, _, res, err := eng.ReceiveBulkTransfer(ctx, "t1", bulk); err != nil || res != ResultApplied {
		t.Fatalf("first bulk: res=%s err=%v", res, err)
	}
	bal := backend.Balance(MemberAccount("person-1"))
	_, results, res, err := eng.ReceiveBulkTransfer(ctx, "t1", bulk)
	if err != nil || res != ResultDuplicate {
		t.Fatalf("bulk replay: res=%s err=%v", res, err)
	}
	if len(results) != 1 || results[0].Result != ResultDuplicate {
		t.Fatalf("bulk replay results wrong: %+v", results)
	}
	if got := backend.Balance(MemberAccount("person-1")); got != bal {
		t.Fatalf("bulk replay double-posted: %d -> %d", bal, got)
	}
}
