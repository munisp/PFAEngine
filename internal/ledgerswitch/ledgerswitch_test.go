package ledgerswitch

import (
	"errors"
	"fmt"
	"testing"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

// testAccounts opens the standard two-account fixture on l.
func testAccounts(t *testing.T, l *ledger.Ledger) {
	t.Helper()
	for _, a := range []ledger.Account{
		{ID: "custody-cash", TenantID: "t1", Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"},
		{ID: "member-rsa:m1", TenantID: "t1", Name: "RSA m1", Type: ledger.Liability, Currency: "NGN"},
	} {
		if err := l.OpenAccount(a); err != nil {
			t.Fatalf("fixture open %s: %v", a.ID, err)
		}
	}
}

func contribPostings() []ledger.Posting {
	return []ledger.Posting{
		{AccountID: "custody-cash", Debit: 12500},
		{AccountID: "member-rsa:m1", Credit: 12500},
	}
}

// TestPostgresBackendConformance proves the wrapping backend is
// behavior-identical to the engine on a fixture: same balances, same
// journal, same validation errors.
func TestPostgresBackendConformance(t *testing.T) {
	direct := ledger.New()
	testAccounts(t, direct)
	wrappedEng := ledger.New()
	testAccounts(t, wrappedEng)
	b := PostgresBackend{Engine: wrappedEng}

	if _, err := direct.Post("t1", "contribution", "contrib:1", contribPostings()); err != nil {
		t.Fatalf("direct post: %v", err)
	}
	e, err := b.Post("t1", "contribution", "contrib:1", contribPostings())
	if err != nil {
		t.Fatalf("wrapped post: %v", err)
	}
	if e.Reference != "contrib:1" || e.TenantID != "t1" {
		t.Fatalf("wrapped entry mismatch: %+v", e)
	}
	if got, want := b.Balance("member-rsa:m1"), direct.Balance("member-rsa:m1"); got != want {
		t.Fatalf("balance: wrapped=%d direct=%d", got, want)
	}
	if got := len(b.Entries()); got != len(direct.Entries()) {
		t.Fatalf("entries: wrapped=%d direct=%d", got, len(direct.Entries()))
	}
	wt, dt := b.TrialBalance(), direct.TrialBalance()
	if fmt.Sprint(wt) != fmt.Sprint(dt) {
		t.Fatalf("trial balance: wrapped=%v direct=%v", wt, dt)
	}
	// Same validation semantics.
	if _, err := b.Post("t1", "bad", "bad:1", []ledger.Posting{{AccountID: "custody-cash", Debit: 5}}); !errors.Is(err, ledger.ErrUnbalanced) {
		t.Fatalf("want ErrUnbalanced, got %v", err)
	}
	if err := b.OpenAccount(ledger.Account{ID: "custody-cash", TenantID: "t1", Type: ledger.Asset}); !errors.Is(err, ledger.ErrAccountExist) {
		t.Fatalf("want ErrAccountExist, got %v", err)
	}
	if st := b.Status(); st.Mode != ModePostgres || !st.PrimaryOK || st.ShadowLag != 0 {
		t.Fatalf("status: %+v", st)
	}
}

// recordingPrimary fakes the TigerBeetle primary, recording call order
// against a shared log and failing on demand.
type recordingPrimary struct {
	log       *[]string
	postErr   error
	openErr   error
	postCalls int
	openCalls int
	entries   []ledger.Entry
}

func (p *recordingPrimary) OpenAccount(a ledger.Account) error {
	p.openCalls++
	*p.log = append(*p.log, "primary:open:"+a.ID)
	return p.openErr
}

func (p *recordingPrimary) Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error) {
	p.postCalls++
	*p.log = append(*p.log, "primary:post:"+reference)
	if p.postErr != nil {
		return ledger.Entry{}, p.postErr
	}
	e := ledger.Entry{ID: fmt.Sprintf("tb-%d", p.postCalls), TenantID: tenantID, Memo: memo, Reference: reference, Postings: postings}
	p.entries = append(p.entries, e)
	return e, nil
}

func (p *recordingPrimary) Balance(accountID string) money.Kobo { return 0 }
func (p *recordingPrimary) Entries() []ledger.Entry {
	return append([]ledger.Entry{}, p.entries...)
}
func (p *recordingPrimary) TrialBalance() map[string]money.Kobo { return nil }

// shadowProbe wraps nothing — the shadow is the concrete engine; order
// is proven by scanning the shadow inside the primary hook.
type orderProbe struct {
	*recordingPrimary
	shadow *ledger.Ledger
	sawRef bool // shadow already held the ref when primary ran
}

func (p *orderProbe) Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error) {
	for _, e := range p.shadow.Entries() {
		if e.Reference == reference {
			p.sawRef = true
		}
	}
	return p.recordingPrimary.Post(tenantID, memo, reference, postings)
}

func newDualFixture(t *testing.T) (*ledger.Ledger, *[]string) {
	t.Helper()
	shadow := ledger.New()
	testAccounts(t, shadow)
	return shadow, &[]string{}
}

// TestDualPrimaryFirstOrdering proves the primary sees the write before
// the shadow: the primary hook observes the ref is NOT yet in the
// shadow, and after Post returns the shadow holds exactly one mirror.
func TestDualPrimaryFirstOrdering(t *testing.T) {
	shadow, log := newDualFixture(t)
	probe := &orderProbe{recordingPrimary: &recordingPrimary{log: log}, shadow: shadow}
	b := NewDualBackend(ModeTigerBeetle, probe, shadow)

	e, err := b.Post("t1", "contribution", "contrib:1", contribPostings())
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if e.ID != "tb-1" {
		t.Fatalf("returned entry must be the primary's, got %+v", e)
	}
	if probe.sawRef {
		t.Fatal("shadow held the ref BEFORE the primary post — shadow must be written after the primary")
	}
	n := 0
	for _, se := range shadow.Entries() {
		if se.Reference == "contrib:1" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("shadow must mirror the entry once, got %d", n)
	}
	if st := b.Status(); st.Mode != ModeTigerBeetle || !st.PrimaryOK || st.ShadowLag != 0 {
		t.Fatalf("status: %+v", st)
	}
}

// TestDualPrimaryErrorShadowUntouched proves fail-closed: a primary
// failure returns the error and the shadow is never written.
func TestDualPrimaryErrorShadowUntouched(t *testing.T) {
	shadow, log := newDualFixture(t)
	primary := &recordingPrimary{log: log, postErr: errors.New("tb cluster unreachable")}
	b := NewDualBackend(ModeTigerBeetle, primary, shadow)

	if _, err := b.Post("t1", "contribution", "contrib:1", contribPostings()); err == nil {
		t.Fatal("want primary error")
	}
	if got := len(shadow.Entries()); got != 0 {
		t.Fatalf("shadow must be untouched on primary error, got %d entries", got)
	}
	if st := b.Status(); st.PrimaryOK {
		t.Fatal("status must report primary failure")
	}
	// OpenAccount: same fail-closed rule.
	primary.openErr = errors.New("tb cluster unreachable")
	err := b.OpenAccount(ledger.Account{ID: "new-acct", TenantID: "t1", Type: ledger.Asset})
	if err == nil {
		t.Fatal("want primary open error")
	}
	if got := shadow.Balance("new-acct"); got != 0 {
		t.Fatalf("shadow must be untouched, balance=%d", got)
	}
	for _, a := range shadow.Accounts() {
		if a.ID == "new-acct" {
			t.Fatal("shadow must not gain the account on primary error")
		}
	}
}

// TestDualShadowFailureReturnsSuccessWithLag proves a shadow write
// failure never breaks the money path: success is returned, the failure
// is reported via OnError and counted in ShadowLag.
func TestDualShadowFailureReturnsSuccessWithLag(t *testing.T) {
	shadow, log := newDualFixture(t)
	primary := &recordingPrimary{log: log}
	b := NewDualBackend(ModeTigerBeetle, primary, shadow)

	var reported []error
	old := OnError
	OnError = func(err error) { reported = append(reported, err) }
	defer func() { OnError = old }()

	// The shadow lacks the accounts the primary accepted → shadow write
	// fails with ErrNoAccount while the primary succeeds.
	bad := []ledger.Posting{
		{AccountID: "tb-only-asset", Debit: 700},
		{AccountID: "tb-only-liability", Credit: 700},
	}
	e, err := b.Post("t1", "orphan", "orphan:1", bad)
	if err != nil {
		t.Fatalf("shadow failure must not fail the money path: %v", err)
	}
	if e.ID != "tb-1" {
		t.Fatalf("primary entry expected, got %+v", e)
	}
	if len(reported) != 1 {
		t.Fatalf("OnError must fire once, got %d", len(reported))
	}
	st := b.Status()
	if !st.PrimaryOK || st.ShadowLag != 1 {
		t.Fatalf("status: %+v", st)
	}
	if got := len(shadow.Entries()); got != 0 {
		t.Fatalf("shadow holds no mirror, got %d entries", got)
	}
}

// TestDualShadowRefDedupe proves a retried primary post does not
// double-post the shadow journal.
func TestDualShadowRefDedupe(t *testing.T) {
	shadow, log := newDualFixture(t)
	primary := &recordingPrimary{log: log}
	b := NewDualBackend(ModeTigerBeetle, primary, shadow)

	for i := 0; i < 2; i++ {
		if _, err := b.Post("t1", "contribution", "contrib:1", contribPostings()); err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
	}
	if primary.postCalls != 2 {
		t.Fatalf("primary must see both attempts, got %d", primary.postCalls)
	}
	n := 0
	for _, e := range shadow.Entries() {
		if e.Reference == "contrib:1" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("shadow must dedupe by ref, got %d entries", n)
	}
	if got := shadow.Balance("member-rsa:m1"); got != 12500 {
		t.Fatalf("shadow balance must reflect one mirror, got %d", got)
	}
}

// TestDualReadsFromShadow proves reads are served from the shadow even
// when the primary diverges.
func TestDualReadsFromShadow(t *testing.T) {
	shadow, log := newDualFixture(t)
	primary := &recordingPrimary{log: log}
	b := NewDualBackend(ModeTigerBeetle, primary, shadow)

	if _, err := b.Post("t1", "contribution", "contrib:1", contribPostings()); err != nil {
		t.Fatalf("post: %v", err)
	}
	// Primary-only activity the shadow never saw.
	if _, err := primary.Post("t1", "primary-only", "po:1", contribPostings()); err != nil {
		t.Fatalf("primary-only post: %v", err)
	}
	if got := b.Balance("member-rsa:m1"); got != 12500 {
		t.Fatalf("Balance must come from the shadow (12500), got %d", got)
	}
	if got := len(b.Entries()); got != 1 {
		t.Fatalf("Entries must be the shadow journal (1), got %d", got)
	}
	if got := b.TrialBalance()["member-rsa:m1"]; got != 12500 {
		t.Fatalf("TrialBalance must come from the shadow, got %d", got)
	}
}

// TestDualOpenAccountIdempotent proves re-opens are idempotent on both
// sides (ErrAccountExist tolerated), mirroring the engine contract.
func TestDualOpenAccountIdempotent(t *testing.T) {
	shadow, log := newDualFixture(t)
	primary := &recordingPrimary{log: log, openErr: ledger.ErrAccountExist}
	b := NewDualBackend(ModeDual, primary, shadow)

	a := ledger.Account{ID: "custody-cash", TenantID: "t1", Type: ledger.Asset, Currency: "NGN"}
	if err := b.OpenAccount(a); err != nil {
		t.Fatalf("idempotent re-open must succeed, got %v", err)
	}
	if primary.openCalls != 1 {
		t.Fatalf("primary open calls: %d", primary.openCalls)
	}
	if st := b.Status(); st.Mode != ModeDual || !st.PrimaryOK || st.ShadowLag != 0 {
		t.Fatalf("status: %+v", st)
	}
}

// TestShadowDedupeSeesRestoredRefs proves the shadow-mirror dedupe
// (Wave 31: O(1) reference index) still dedupes refs that entered the
// shadow journal OUTSIDE the switch — e.g. a cross-engine Restore merge
// — not just refs the switch itself mirrored. A retry after such a merge
// must not double-post the backup journal.
func TestShadowDedupeSeesRestoredRefs(t *testing.T) {
	primary := ledger.New()
	shadow := ledger.New()
	testAccounts(t, primary)
	testAccounts(t, shadow)
	// Simulate a Restore-merged entry: appended directly to the shadow
	// (the switch never saw it).
	if _, err := shadow.Post("t1", "merged", "RESTORED-1", contribPostings()); err != nil {
		t.Fatal(err)
	}
	before := len(shadow.Entries())
	b := NewDualBackend(ModeTigerBeetle, primary, shadow)
	if _, err := b.Post("t1", "merged", "RESTORED-1", contribPostings()); err != nil {
		t.Fatal(err)
	}
	if got := len(shadow.Entries()); got != before {
		t.Fatalf("restored ref double-posted the shadow: entries %d -> %d", before, got)
	}
	// The primary still applied it (fail-closed primary-first semantics).
	if got := len(primary.Entries()); got != 1 {
		t.Fatalf("primary entries = %d, want 1", got)
	}
}
