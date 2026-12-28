package diaspora

// Wave 33 Track 4: hermetic unit tests for the remittance rail — sponsor
// lifecycle, consent gating, FX fail-closed + quote window, settlement
// idempotent replay, refund reversal math, schedules, webhook HMAC.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
)

var railNow = time.Date(2026, 2, 10, 12, 0, 0, 0, time.UTC)

// testStatic is the deterministic test provider: 1 USD = 1500.000000 NGN.
func testStatic(t *testing.T) FXProvider {
	t.Helper()
	p, ok := staticProviderFor("USD:1500000000,GBP:1900000000")
	if !ok {
		t.Fatal("bad static spec")
	}
	return p
}

func staticProviderFor(spec string) (FXProvider, bool) {
	rates, err := parseStaticFX(spec)
	if err != nil {
		return nil, false
	}
	return staticProvider{rates: rates}, true
}

// newSettledRail builds a rail with static FX + a real (in-memory) ledger
// backend, an ACTIVE sponsor and a GRANTED link.
func newSettledRail(t *testing.T) (*Rail, *ledger.Ledger, Sponsor, Link) {
	t.Helper()
	r := NewRail()
	r.SetFXProvider(testStatic(t))
	lg := ledger.New()
	r.SetLedger(ledgerswitch.PostgresBackend{Engine: lg})
	sp, err := r.RegisterSponsor("t1", "Ada Lovelace", "GB", "ada@example.uk", "passport-1", railNow)
	if err != nil {
		t.Fatal(err)
	}
	if sp.Status != SponsorPending {
		t.Fatalf("new sponsor status = %s, want PENDING_VERIFICATION", sp.Status)
	}
	if _, err := r.ActivateSponsor("t1", sp.ID); err != nil {
		t.Fatal(err)
	}
	l, err := r.CreateLink("t1", sp.ID, "RSA-001", railNow)
	if err != nil {
		t.Fatal(err)
	}
	if l.Consent != ConsentPending {
		t.Fatalf("new link consent = %s, want PENDING", l.Consent)
	}
	if _, err := r.GrantConsent("t1", l.ID, railNow); err != nil {
		t.Fatal(err)
	}
	return r, lg, sp, l
}

func TestSponsorLifecycle(t *testing.T) {
	r := NewRail()
	sp, err := r.RegisterSponsor("t1", "  Ada  ", "gb", "ada@x.uk", "doc", railNow)
	if err != nil {
		t.Fatal(err)
	}
	if sp.Country != "GB" || sp.FullName != "Ada" {
		t.Fatalf("normalisation: %+v", sp)
	}
	// PENDING cannot be suspended; link creation requires ACTIVE.
	if _, err := r.SuspendSponsor("t1", sp.ID); !errors.Is(err, ErrBadState) {
		t.Fatalf("suspend pending = %v, want ErrBadState", err)
	}
	if _, err := r.CreateLink("t1", sp.ID, "RSA-1", railNow); !errors.Is(err, ErrSponsorNotActive) {
		t.Fatalf("link for pending sponsor = %v, want ErrSponsorNotActive", err)
	}
	if _, err := r.ActivateSponsor("t1", sp.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ActivateSponsor("t1", sp.ID); !errors.Is(err, ErrBadState) {
		t.Fatalf("double activate = %v, want ErrBadState", err)
	}
	suspended, err := r.SuspendSponsor("t1", sp.ID)
	if err != nil || suspended.Status != SponsorSuspended {
		t.Fatalf("suspend = %v %+v", err, suspended)
	}
	// Suspension stops link creation.
	if _, err := r.CreateLink("t1", sp.ID, "RSA-1", railNow); !errors.Is(err, ErrSponsorNotActive) {
		t.Fatalf("link for suspended sponsor = %v, want ErrSponsorNotActive", err)
	}
	// Re-activation from SUSPENDED is allowed.
	if _, err := r.ActivateSponsor("t1", sp.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Sponsor("t1", "ds-nope"); ok {
		t.Fatal("unknown sponsor found")
	}
	if _, err := r.RegisterSponsor("t1", "", "GB", "a@b.c", "", railNow); err == nil {
		t.Fatal("empty name accepted")
	}
}

func TestConsentGating(t *testing.T) {
	r := NewRail()
	r.SetFXProvider(testStatic(t))
	r.SetLedger(ledgerswitch.PostgresBackend{Engine: ledger.New()})
	sp, _ := r.RegisterSponsor("t1", "Ada", "GB", "ada@x.uk", "", railNow)
	if _, err := r.ActivateSponsor("t1", sp.ID); err != nil {
		t.Fatal(err)
	}
	l, err := r.CreateLink("t1", sp.ID, "RSA-001", railNow)
	if err != nil {
		t.Fatal(err)
	}
	// Duplicate pair rejected.
	if _, err := r.CreateLink("t1", sp.ID, "RSA-001", railNow); !errors.Is(err, ErrDuplicateLink) {
		t.Fatalf("duplicate link = %v, want ErrDuplicateLink", err)
	}
	q, err := r.QuoteFX(context.Background(), "t1", "USD", 100_00, railNow)
	if err != nil {
		t.Fatal(err)
	}
	// PENDING consent blocks remittance creation.
	if _, err := r.CreateRemittance("t1", l.ID, q.ID, railNow); !errors.Is(err, ErrConsentNotGranted) {
		t.Fatalf("create with PENDING consent = %v, want ErrConsentNotGranted", err)
	}
	// Grant, create, then revoke: revoke stops FUTURE remittances and
	// fails the in-flight settle closed; history is untouched.
	if _, err := r.GrantConsent("t1", l.ID, railNow); err != nil {
		t.Fatal(err)
	}
	rem, err := r.CreateRemittance("t1", l.ID, q.ID, railNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.RevokeConsent("t1", l.ID, railNow); err != nil {
		t.Fatal(err)
	}
	q2, _ := r.QuoteFX(context.Background(), "t1", "USD", 100_00, railNow)
	if _, err := r.CreateRemittance("t1", l.ID, q2.ID, railNow); !errors.Is(err, ErrConsentNotGranted) {
		t.Fatalf("create after revoke = %v, want ErrConsentNotGranted", err)
	}
	failed, err := r.SettleFunded(context.Background(), "t1", rem.ID, railNow)
	if !errors.Is(err, ErrConsentNotGranted) || failed.Status != RemitFailed {
		t.Fatalf("settle after revoke = %v %+v, want FAILED + ErrConsentNotGranted", err, failed)
	}
	// Re-grant is the member's prerogative; the FAILED row stays FAILED
	// (history is never rewritten).
	if _, err := r.GrantConsent("t1", l.ID, railNow); err != nil {
		t.Fatal(err)
	}
	after, _ := r.Remittance("t1", rem.ID)
	if after.Status != RemitFailed {
		t.Fatalf("failed row rewritten to %s", after.Status)
	}
}

func TestFXFailClosed(t *testing.T) {
	r := NewRail() // no provider configured
	if _, err := r.QuoteFX(context.Background(), "t1", "USD", 100_00, railNow); !errors.Is(err, ErrFXUnavailable) {
		t.Fatalf("quote without provider = %v, want ErrFXUnavailable", err)
	}
	st := r.FXStatus()
	if st["configured"] != false {
		t.Fatalf("fx status = %+v, want configured=false", st)
	}
	// Bad currency/amount are rejected even with a provider.
	r.SetFXProvider(testStatic(t))
	if _, err := r.QuoteFX(context.Background(), "t1", "JPY", 100_00, railNow); !errors.Is(err, ErrBadCurrency) {
		t.Fatalf("JPY quote = %v, want ErrBadCurrency", err)
	}
	if _, err := r.QuoteFX(context.Background(), "t1", "USD", 0, railNow); !errors.Is(err, ErrBadAmount) {
		t.Fatalf("zero quote = %v, want ErrBadAmount", err)
	}
	// EUR missing from the static spec fails closed.
	if _, err := r.QuoteFX(context.Background(), "t1", "EUR", 100_00, railNow); !errors.Is(err, ErrFXUnavailable) {
		t.Fatalf("EUR quote = %v, want ErrFXUnavailable", err)
	}
}

func TestConvertMath(t *testing.T) {
	// 100.00 USD @ 1500.000000 NGN = 150,000.00 NGN = 15,000,000 kobo.
	if got := Convert(100_00, 1_500_000_000); got != 15_000_000 {
		t.Fatalf("Convert = %d, want 15000000", got)
	}
	// 1 cent @ 1500 NGN/USD = 15.00 NGN = 1500 kobo; sub-kobo floors down.
	if got := Convert(1, 1_500_000_999); got != 1500 {
		t.Fatalf("floor Convert = %d, want 1500", got)
	}
	if got := Convert(0, 1); got != 0 {
		t.Fatalf("zero Convert = %d", got)
	}
}

func TestQuoteWindowSingleUse(t *testing.T) {
	r, _, _, l := newSettledRail(t)
	q, err := r.QuoteFX(context.Background(), "t1", "USD", 50_00, railNow)
	if err != nil {
		t.Fatal(err)
	}
	if q.FXRateMicros != 1_500_000_000 || q.NGNKobo != money.Kobo(7_500_000) {
		t.Fatalf("quote = %+v", q)
	}
	if !q.ExpiresAt.Equal(railNow.Add(QuoteTTL)) {
		t.Fatalf("expires = %v", q.ExpiresAt)
	}
	// Expired quote rejected.
	if _, err := r.CreateRemittance("t1", l.ID, q.ID, railNow.Add(QuoteTTL)); !errors.Is(err, ErrQuoteExpired) {
		t.Fatalf("expired quote = %v, want ErrQuoteExpired", err)
	}
	// Valid quote is single-use.
	q2, _ := r.QuoteFX(context.Background(), "t1", "USD", 50_00, railNow)
	if _, err := r.CreateRemittance("t1", l.ID, q2.ID, railNow); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateRemittance("t1", l.ID, q2.ID, railNow); !errors.Is(err, ErrQuoteUsed) {
		t.Fatalf("reused quote = %v, want ErrQuoteUsed", err)
	}
	if _, err := r.CreateRemittance("t1", l.ID, "dq-nope", railNow); !errors.Is(err, ErrQuoteNotFound) {
		t.Fatalf("unknown quote = %v, want ErrQuoteNotFound", err)
	}
}

func TestSettlementAndReplay(t *testing.T) {
	r, lg, _, l := newSettledRail(t)
	q, _ := r.QuoteFX(context.Background(), "t1", "USD", 100_00, railNow) // 100 USD
	rem, err := r.CreateRemittance("t1", l.ID, q.ID, railNow)
	if err != nil {
		t.Fatal(err)
	}
	if rem.Status != RemitInitiated || rem.LedgerRef != "diaspora:in:"+rem.ID {
		t.Fatalf("remittance = %+v", rem)
	}
	if rem.NGNKobo != money.Kobo(15_000_000) {
		t.Fatalf("ngn = %d", rem.NGNKobo)
	}
	settled, err := r.SettleFunded(context.Background(), "t1", rem.ID, railNow.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if settled.Status != RemitSettled || settled.SettledAt == nil || settled.LedgerEntryID == "" {
		t.Fatalf("settled = %+v", settled)
	}
	// Ledger truth: Dr diaspora-float / Cr member-rsa in kobo, once.
	be := ledgerswitch.PostgresBackend{Engine: lg}
	if bal := be.Balance(FloatAccountID); bal != money.Kobo(15_000_000) {
		t.Fatalf("float balance = %d", bal)
	}
	if bal := be.Balance(RSAAccountID("RSA-001")); bal != money.Kobo(15_000_000) {
		t.Fatalf("rsa balance = %d", bal)
	}
	// Idempotent replay: a second SettleFunded (webhook retry) is a no-op.
	again, err := r.SettleFunded(context.Background(), "t1", rem.ID, railNow.Add(2*time.Minute))
	if err != nil || again.Status != RemitSettled {
		t.Fatalf("replay = %v %+v", err, again)
	}
	if n := len(lg.Entries()); n != 1 {
		t.Fatalf("journal entries = %d, want 1 (no double-post)", n)
	}
	// Terminal states reject settlement.
	if _, err := r.SettleFunded(context.Background(), "t1", "dr-nope", railNow); !errors.Is(err, ErrRemittanceNotFound) {
		t.Fatalf("unknown settle = %v", err)
	}
}

func TestRefundReversalMath(t *testing.T) {
	r, lg, _, l := newSettledRail(t)
	q, _ := r.QuoteFX(context.Background(), "t1", "GBP", 200_00, railNow) // £200 @ 1900 = ₦380,000
	rem, _ := r.CreateRemittance("t1", l.ID, q.ID, railNow)
	if rem.NGNKobo != money.Kobo(38_000_000) {
		t.Fatalf("ngn = %d", rem.NGNKobo)
	}
	if _, err := r.SettleFunded(context.Background(), "t1", rem.ID, railNow); err != nil {
		t.Fatal(err)
	}
	// Only SETTLED rows can refund.
	q2, _ := r.QuoteFX(context.Background(), "t1", "GBP", 10_00, railNow)
	pending, _ := r.CreateRemittance("t1", l.ID, q2.ID, railNow)
	if _, err := r.RefundRemittance("t1", pending.ID, railNow); !errors.Is(err, ErrBadState) {
		t.Fatalf("refund initiated = %v, want ErrBadState", err)
	}
	refunded, err := r.RefundRemittance("t1", rem.ID, railNow.Add(time.Hour))
	if err != nil || refunded.Status != RemitRefunded {
		t.Fatalf("refund = %v %+v", err, refunded)
	}
	// Exact reversal (ledger.Reverse semantics): balances net to zero,
	// reversal reference is REV:+original.
	be := ledgerswitch.PostgresBackend{Engine: lg}
	if bal := be.Balance(FloatAccountID); bal != 0 {
		t.Fatalf("float balance after refund = %d, want 0", bal)
	}
	if bal := be.Balance(RSAAccountID("RSA-001")); bal != 0 {
		t.Fatalf("rsa balance after refund = %d, want 0", bal)
	}
	var sawRev bool
	for _, e := range lg.Entries() {
		if e.Reference == "REV:diaspora:in:"+rem.ID {
			sawRev = true
		}
	}
	if !sawRev {
		t.Fatal("no REV: reversal entry in journal")
	}
	// Refund replay is a no-op.
	if _, err := r.RefundRemittance("t1", rem.ID, railNow.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := len(lg.Entries()); n != 2 {
		t.Fatalf("journal entries = %d, want 2", n)
	}
}

func TestSchedules(t *testing.T) {
	r, lg, _, l := newSettledRail(t)
	ctx := context.Background()
	if _, err := r.CreateSchedule("t1", l.ID, "USD", 100_00, "DAILY", railNow, railNow); !errors.Is(err, ErrBadCadence) {
		t.Fatalf("bad cadence = %v", err)
	}
	sc, err := r.CreateSchedule("t1", l.ID, "USD", 100_00, "WEEKLY", railNow, railNow)
	if err != nil {
		t.Fatal(err)
	}
	// Not due yet.
	if got, err := r.RunDueSchedules(ctx, "t1", railNow.Add(-24*time.Hour)); err != nil || len(got) != 0 {
		t.Fatalf("early run = %v %d", err, len(got))
	}
	// Due: one INITIATED row at the current rate; next_run +7d.
	got, err := r.RunDueSchedules(ctx, "t1", railNow)
	if err != nil || len(got) != 1 {
		t.Fatalf("run = %v %d", err, len(got))
	}
	rem := got[0]
	if rem.ScheduleID != sc.ID || rem.DueDate != "2026-02-10" || rem.Status != RemitInitiated {
		t.Fatalf("scheduled remittance = %+v", rem)
	}
	after, _ := r.Schedule("t1", sc.ID)
	if !after.NextRun.Equal(dayOfUTC(railNow).AddDate(0, 0, 7)) {
		t.Fatalf("next_run = %v", after.NextRun)
	}
	// Idempotent re-run the same day: no duplicate row.
	got2, _ := r.RunDueSchedules(ctx, "t1", railNow)
	if len(got2) != 0 {
		t.Fatalf("re-run created %d rows", len(got2))
	}
	// A week later the next due date fulfils.
	got3, _ := r.RunDueSchedules(ctx, "t1", railNow.AddDate(0, 0, 7))
	if len(got3) != 1 || got3[0].DueDate != "2026-02-17" {
		t.Fatalf("weekly fulfilment = %+v", got3)
	}
	// Scheduled rows settle exactly like ad-hoc ones.
	if _, err := r.SettleFunded(ctx, "t1", rem.ID, railNow); err != nil {
		t.Fatal(err)
	}
	if bal := (ledgerswitch.PostgresBackend{Engine: lg}).Balance(RSAAccountID("RSA-001")); bal != rem.NGNKobo {
		t.Fatalf("rsa balance = %d", bal)
	}
	// Pause stops fulfilment.
	if _, err := r.SetScheduleActive("t1", sc.ID, false); err != nil {
		t.Fatal(err)
	}
	if got4, _ := r.RunDueSchedules(ctx, "t1", railNow.AddDate(0, 0, 21)); len(got4) != 0 {
		t.Fatalf("paused run created %d rows", len(got4))
	}
	// MONTHLY cadence steps a calendar month.
	sc2, _ := r.CreateSchedule("t1", l.ID, "USD", 10_00, "MONTHLY", railNow, railNow)
	if _, err := r.RunDueSchedules(ctx, "t1", railNow); err != nil {
		t.Fatal(err)
	}
	sc2After, _ := r.Schedule("t1", sc2.ID)
	if !sc2After.NextRun.Equal(dayOfUTC(railNow).AddDate(0, 1, 0)) {
		t.Fatalf("monthly next_run = %v", sc2After.NextRun)
	}
}

func TestScheduleSkipsFailClosed(t *testing.T) {
	r := NewRail() // NO FX provider — the run must skip, watermark held.
	r.SetLedger(ledgerswitch.PostgresBackend{Engine: ledger.New()})
	sp, _ := r.RegisterSponsor("t1", "Ada", "GB", "ada@x.uk", "", railNow)
	if _, err := r.ActivateSponsor("t1", sp.ID); err != nil {
		t.Fatal(err)
	}
	l, _ := r.CreateLink("t1", sp.ID, "RSA-1", railNow)
	if _, err := r.GrantConsent("t1", l.ID, railNow); err != nil {
		t.Fatal(err)
	}
	sc, _ := r.CreateSchedule("t1", l.ID, "USD", 100_00, "WEEKLY", railNow, railNow)
	var reported error
	old := OnError
	OnError = func(err error) { reported = err }
	defer func() { OnError = old }()
	got, err := r.RunDueSchedules(context.Background(), "t1", railNow)
	if err != nil || len(got) != 0 {
		t.Fatalf("run = %v %d", err, len(got))
	}
	if !errors.Is(reported, ErrFXUnavailable) {
		t.Fatalf("reported = %v, want ErrFXUnavailable", reported)
	}
	after, _ := r.Schedule("t1", sc.ID)
	if !after.NextRun.Equal(sc.NextRun) {
		t.Fatalf("watermark advanced despite FX outage: %v", after.NextRun)
	}
}

func TestWebhookHMAC(t *testing.T) {
	secret := []byte("test-secret")
	body := []byte(`{"remittance_id":"dr-000001"}`)
	sig := SignFunding(secret, body)
	if !VerifyFundingSignature(secret, body, sig) {
		t.Fatal("valid signature rejected")
	}
	if VerifyFundingSignature(secret, []byte(`{"remittance_id":"dr-000002"}`), sig) {
		t.Fatal("tampered body verified")
	}
	if VerifyFundingSignature([]byte("wrong"), body, sig) {
		t.Fatal("wrong secret verified")
	}
	// Fail closed: an empty secret never verifies.
	if VerifyFundingSignature(nil, body, sig) {
		t.Fatal("empty secret verified")
	}
}
