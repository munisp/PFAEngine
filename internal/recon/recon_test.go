package recon

import (
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
)

func cleanSchedule() *contribution.Schedule {
	return &contribution.Schedule{
		ID: "s1", TenantID: "t1", EmployerID: "emp1", Period: "2026-11",
		Lines: []contribution.Line{
			contribution.SplitLine("PEN100", money.NGN(800000), 0, false),
			contribution.SplitLine("PEN200", money.NGN(500000), 0, false),
		},
	}
}

func TestAutoMatch100OnCleanFiles(t *testing.T) {
	e := NewEngine()
	s := cleanSchedule()
	receipts := []Receipt{
		{ID: "r1", TenantID: "t1", EmployerID: "emp1", RSAPIN: "PEN100", Amount: money.NGN(144000), ValueDate: "2026-11-05", Source: "PCRS"},
		{ID: "r2", TenantID: "t1", EmployerID: "emp1", RSAPIN: "PEN200", Amount: money.NGN(90000), ValueDate: "2026-11-05", Source: "PCRS"},
	}
	res := e.Reconcile(s, receipts)
	if res.AutoMatched != 2 || res.ExceptionCnt != 0 {
		t.Fatalf("expected full auto-match, got %+v", res)
	}
	if res.AutoMatchRate() < 0.95 {
		t.Fatalf("BR-03 target missed: %.2f", res.AutoMatchRate())
	}
	if e.Suspense("emp1") != 0 {
		t.Fatal("suspense should be zero on clean match")
	}
}

func TestAmountMismatchRaisesExceptionAndSuspense(t *testing.T) {
	e := NewEngine()
	s := cleanSchedule()
	receipts := []Receipt{
		{ID: "r1", TenantID: "t1", EmployerID: "emp1", RSAPIN: "PEN100", Amount: money.NGN(140000), ValueDate: "2026-11-05", Source: "CUSTODIAN"},
		{ID: "r2", TenantID: "t1", EmployerID: "emp1", RSAPIN: "PEN200", Amount: money.NGN(90000), ValueDate: "2026-11-05", Source: "CUSTODIAN"},
	}
	res := e.Reconcile(s, receipts)
	if res.ExceptionCnt != 1 {
		t.Fatalf("expected 1 exception, got %d", res.ExceptionCnt)
	}
	if e.Suspense("emp1") != money.NGN(4000) {
		t.Fatalf("suspense %s", e.Suspense("emp1").Naira())
	}
	excs := e.Exceptions("t1")
	if len(excs) != 1 || excs[0].Reason != ReasonAmountMismatch {
		t.Fatalf("bad exception: %+v", excs)
	}
	if err := e.Resolve(excs[0].ID, "RECLASSIFY", "ops-user"); err != nil {
		t.Fatal(err)
	}
	if e.Suspense("emp1") != 0 {
		t.Fatal("resolution should release suspense")
	}
}

func TestEmployerDefaultDetection(t *testing.T) {
	s := cleanSchedule()
	receipts := []Receipt{} // employer deducted, never remitted
	alerts := DetectDefaults([]*contribution.Schedule{s}, receipts, 10)
	if len(alerts) != 1 || alerts[0].ShortfallPct != 100 {
		t.Fatalf("expected 100%% shortfall alert, got %+v", alerts)
	}
}

func TestAgedBuckets(t *testing.T) {
	e := NewEngine()
	s := cleanSchedule()
	e.Reconcile(s, nil)
	b := e.AgedBuckets("t1", time.Now())
	if b["0-7"] != 2 {
		t.Fatalf("expected 2 fresh exceptions, got %v", b)
	}
}

// ledgerWithAccounts returns a ledger with the custody cash and PEN100 RSA
// accounts opened (mirroring member-svc onboarding).
func ledgerWithAccounts(t *testing.T) *ledger.Ledger {
	t.Helper()
	l := ledger.New()
	for _, a := range []ledger.Account{
		{ID: "custody-cash", TenantID: "t1", Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"},
		{ID: "member-rsa:PEN100", TenantID: "t1", Name: "RSA PEN100", Type: ledger.Liability, Currency: "NGN"},
		{ID: SuspenseAccountID("t1"), TenantID: "t1", Name: "Recon Suspense", Type: ledger.Suspense, Currency: "NGN"},
	} {
		if err := l.OpenAccount(a); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

// TestResolvePostsLedgerMovements asserts the Wave-2 money path: a
// RECLASSIFY resolution moves the received cash out of the real suspense
// account into the member RSA, records the entry IDs, and a posting
// failure leaves the exception open.
func TestResolvePostsLedgerMovements(t *testing.T) {
	l := ledgerWithAccounts(t)
	e := NewEngine()
	e.AttachLedger(ledgerswitch.PostgresBackend{Engine: l}, func(pin string) string { return "member-rsa:" + pin })

	s := cleanSchedule()
	receipts := []Receipt{
		{ID: "r1", TenantID: "t1", EmployerID: "emp1", RSAPIN: "PEN100", Amount: money.NGN(140000), ValueDate: "2026-11-05", Source: "CUSTODIAN"},
		{ID: "r2", TenantID: "t1", EmployerID: "emp1", RSAPIN: "PEN200", Amount: money.NGN(90000), ValueDate: "2026-11-05", Source: "CUSTODIAN"},
	}
	res := e.Reconcile(s, receipts)
	if res.ExceptionCnt != 1 || len(res.ExceptionIDs) != 1 {
		t.Fatalf("result = %+v", res)
	}
	exID := res.ExceptionIDs[0]

	// Simulate the upload-path suspense funding (custody -> suspense).
	if _, err := l.Post("t1", "recon suspense "+exID, "recon-suspense:"+exID, []ledger.Posting{
		{AccountID: "custody-cash", Debit: money.NGN(140000)},
		{AccountID: SuspenseAccountID("t1"), Credit: money.NGN(140000)},
	}); err != nil {
		t.Fatal(err)
	}
	if bal := l.Balance(SuspenseAccountID("t1")); bal != money.NGN(-140000) {
		t.Fatalf("suspense balance = %s", bal.Naira())
	}

	if err := e.Resolve(exID, "RECLASSIFY", "ops-ada"); err != nil {
		t.Fatal(err)
	}
	// Member credited the received cash; suspense drained.
	if bal := l.Balance("member-rsa:PEN100"); bal != money.NGN(140000) {
		t.Fatalf("member balance = %s", bal.Naira())
	}
	if bal := l.Balance(SuspenseAccountID("t1")); bal != 0 {
		t.Fatalf("suspense after resolve = %s", bal.Naira())
	}
	// Metadata records the ledger entry IDs.
	ex, ok := e.Exception(exID)
	if !ok || len(ex.LedgerEntries) != 1 {
		t.Fatalf("exception metadata = %+v", ex)
	}
	// The recorded entry exists in the journal.
	found := false
	for _, ent := range l.Entries() {
		if ent.ID == ex.LedgerEntries[0] && ent.Reference == "recon-resolve:"+exID {
			found = true
		}
	}
	if !found {
		t.Fatalf("entry %s not found in journal", ex.LedgerEntries[0])
	}
}

// TestResolvePostingFailureLeavesExceptionOpen: resolution against an
// RSA account that does not exist must fail and leave the exception open
// (member-visible credit only after the posting succeeds).
func TestResolvePostingFailureLeavesExceptionOpen(t *testing.T) {
	l := ledger.New() // no accounts at all
	e := NewEngine()
	e.AttachLedger(ledgerswitch.PostgresBackend{Engine: l}, func(pin string) string { return "member-rsa:" + pin })
	s := cleanSchedule()
	receipts := []Receipt{
		{ID: "r1", TenantID: "t1", EmployerID: "emp1", RSAPIN: "PEN100", Amount: money.NGN(140000), ValueDate: "2026-11-05", Source: "CUSTODIAN"},
		{ID: "r2", TenantID: "t1", EmployerID: "emp1", RSAPIN: "PEN200", Amount: money.NGN(90000), ValueDate: "2026-11-05", Source: "CUSTODIAN"},
	}
	res := e.Reconcile(s, receipts)
	if err := e.Resolve(res.ExceptionIDs[0], "RECLASSIFY", "ops-ada"); err == nil {
		t.Fatal("expected posting failure")
	}
	if open := e.Exceptions("t1"); len(open) != 1 {
		t.Fatalf("exception must remain open after a failed posting: %+v", open)
	}
}

// TestDefaultsFromUploadHistory feeds the engine's recorded schedule /
// remittance aggregates into employer-default detection (FR-305).
func TestDefaultsFromUploadHistory(t *testing.T) {
	e := NewEngine()
	s := cleanSchedule()
	receipts := []Receipt{
		{ID: "r1", TenantID: "t1", EmployerID: "emp1", RSAPIN: "PEN100", Amount: money.NGN(144000), ValueDate: "2026-11-05", Source: "CUSTODIAN"},
	} // PEN200's 90,000 never remitted
	e.Reconcile(s, receipts)
	defs := e.Defaults("t1", "2026-11")
	if len(defs) != 1 {
		t.Fatalf("defaults = %+v", defs)
	}
	d := defs[0]
	if d.EmployerID != "emp1" || d.Period != "2026-11" {
		t.Fatalf("default = %+v", d)
	}
	if d.Scheduled-d.Remitted != money.NGN(90000) {
		t.Fatalf("shortfall = %s", (d.Scheduled - d.Remitted).Naira())
	}
	if got := e.Defaults("t1", "2026-12"); len(got) != 0 {
		t.Fatalf("other period must be empty: %+v", got)
	}
	if got := e.Defaults("other-tenant", "2026-11"); len(got) != 0 {
		t.Fatalf("other tenant must be empty: %+v", got)
	}
}
