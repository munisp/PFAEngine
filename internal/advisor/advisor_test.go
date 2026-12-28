package advisor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
)

// fakeBackend is a hermetic ledgerswitch.Backend.
type fakeBackend struct {
	balances map[string]money.Kobo
	entries  []ledger.Entry
}

func (f *fakeBackend) OpenAccount(a ledger.Account) error { return nil }

func (f *fakeBackend) Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error) {
	return ledger.Entry{}, errors.New("fakeBackend: writes unsupported")
}

func (f *fakeBackend) Balance(accountID string) money.Kobo { return f.balances[accountID] }

func (f *fakeBackend) Entries() []ledger.Entry { return f.entries }

func (f *fakeBackend) TrialBalance() map[string]money.Kobo { return nil }

func (f *fakeBackend) Status() ledgerswitch.Status {
	return ledgerswitch.Status{Mode: "fake", PrimaryOK: true}
}

var _ ledgerswitch.Backend = (*fakeBackend)(nil)

func newTestEngine() *Engine {
	e, err := New(Config{
		Backend: &fakeBackend{
			balances: map[string]money.Kobo{"member-rsa:m-1": money.NGN(1234567)},
			entries: []ledger.Entry{
				{
					ID: "le-1", TenantID: "t1", Memo: "contribution 2025-06",
					Reference: "contrib:t1|e1|2025-06|PEN1|7000000",
					Postings:  []ledger.Posting{{AccountID: "member-rsa:m-1", Credit: money.NGN(70000)}},
					PostedAt:  time.Date(2025, 6, 25, 0, 0, 0, 0, time.UTC),
				},
				{
					ID: "le-2", TenantID: "t1", Memo: "contribution 2025-07",
					Reference: "contrib:t1|e1|2025-07|PEN1|7000000",
					Postings:  []ledger.Posting{{AccountID: "member-rsa:m-1", Credit: money.NGN(70000)}},
					PostedAt:  time.Date(2025, 7, 25, 0, 0, 0, 0, time.UTC),
				},
				{
					// Other tenant — must be ignored.
					ID: "le-3", TenantID: "t2", Reference: "contrib:t2|e9|2025-07|PEN9|100",
					Postings: []ledger.Posting{{AccountID: "member-rsa:m-1", Credit: money.NGN(999)}},
					PostedAt: time.Date(2025, 7, 26, 0, 0, 0, 0, time.UTC),
				},
				{
					// Not a contribution ref — must be ignored.
					ID: "le-4", TenantID: "t1", Reference: "instant:m-1|x",
					Postings: []ledger.Posting{{AccountID: "member-rsa:m-1", Credit: money.NGN(5000)}},
					PostedAt: time.Date(2025, 7, 27, 0, 0, 0, 0, time.UTC),
				},
			},
		},
		Now: func() time.Time { return time.Date(2025, 8, 1, 12, 0, 0, 0, time.UTC) },
		AgeOf: func(tenantID, memberID string) (int, bool) {
			if memberID == "m-1" {
				return 40, true
			}
			return 0, false
		},
	})
	if err != nil {
		panic(err)
	}
	return e
}

func TestNewRequiresBackend(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("expected error for nil backend")
	}
}

func TestChatBalanceEnglish(t *testing.T) {
	e := newTestEngine()
	r, err := e.Chat(context.Background(), "t1", "m-1", "what is my balance?", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Intent != IntentBalanceInquiry {
		t.Fatalf("intent = %s", r.Intent)
	}
	if r.Lang != "en" {
		t.Fatalf("lang = %s", r.Lang)
	}
	if !strings.Contains(r.Text, "₦1,234,567.00") {
		t.Fatalf("reply missing formatted balance: %q", r.Text)
	}
	if r.TemplateKey != "balance_inquiry.en" {
		t.Fatalf("template key = %s", r.TemplateKey)
	}
}

func TestChatBalancePidgin(t *testing.T) {
	e := newTestEngine()
	r, err := e.Chat(context.Background(), "t1", "m-1", "wetin dey my account balance?", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Intent != IntentBalanceInquiry || r.Lang != "pcm" {
		t.Fatalf("got %s/%s", r.Intent, r.Lang)
	}
	if !strings.Contains(r.Text, "na ₦1,234,567.00") {
		t.Fatalf("pidgin reply: %q", r.Text)
	}
}

func TestChatBalanceYorubaHint(t *testing.T) {
	e := newTestEngine()
	r, err := e.Chat(context.Background(), "t1", "m-1", "balance", "yo")
	if err != nil {
		t.Fatal(err)
	}
	if r.Lang != "yo" || !strings.Contains(r.Text, "{{") && !strings.Contains(r.Text, "₦1,234,567.00") {
		t.Fatalf("yo reply: %q", r.Text)
	}
	if !strings.Contains(r.Text, "Bálàńsì") {
		t.Fatalf("yo reply: %q", r.Text)
	}
}

func TestChatContributionHistory(t *testing.T) {
	e := newTestEngine()
	r, err := e.Chat(context.Background(), "t1", "m-1", "show my contribution history", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Intent != IntentContributionHistory {
		t.Fatalf("intent = %s", r.Intent)
	}
	// Two t1 contributions of ₦70,000; the t2 and non-contrib entries ignored.
	if !strings.Contains(r.Text, "2 contribution(s)") || !strings.Contains(r.Text, "₦140,000.00") {
		t.Fatalf("history reply: %q", r.Text)
	}
	if !strings.Contains(r.Text, "2025-07-25") {
		t.Fatalf("last date missing: %q", r.Text)
	}
}

func TestChatNextContributionDue(t *testing.T) {
	e := newTestEngine()
	r, err := e.Chat(context.Background(), "t1", "m-1", "when is my next contribution due?", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Intent != IntentNextContributionDue {
		t.Fatalf("intent = %s", r.Intent)
	}
	if !strings.Contains(r.Text, "August 2025") {
		t.Fatalf("next due reply: %q", r.Text)
	}
}

func TestChatRetirementProjectionWithAge(t *testing.T) {
	e := newTestEngine()
	r, err := e.Chat(context.Background(), "t1", "m-1", "what pension when I retire in 10 years?", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Intent != IntentRetirementProjection {
		t.Fatalf("intent = %s", r.Intent)
	}
	if !strings.Contains(r.Text, "₦") || !strings.Contains(r.Text, "10 more year") {
		t.Fatalf("projection reply: %q", r.Text)
	}
	summary, _ := r.Slots["projection"].(map[string]any)
	if summary["method"] != "programmed_withdrawal" {
		t.Fatalf("method = %v", summary["method"])
	}
	if p, _ := summary["monthly_pension_kobo"].(int64); p <= 0 {
		t.Fatalf("pension = %v", p)
	}
}

func TestChatRetirementProjectionAnnuityFallback(t *testing.T) {
	e := newTestEngine()
	// m-2 has no age on file → documented annuity-certain estimate.
	r, err := e.Chat(context.Background(), "t1", "m-2", "projection when I retire", "")
	if err != nil {
		t.Fatal(err)
	}
	summary, _ := r.Slots["projection"].(map[string]any)
	if summary["method"] != "annuity_certain_estimate" {
		t.Fatalf("method = %v", summary["method"])
	}
}

func TestChatComplaintAndGeneral(t *testing.T) {
	e := newTestEngine()
	r, err := e.Chat(context.Background(), "t1", "m-1", "abeg I get wahala, I wan complain", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Intent != IntentComplaint || r.Lang != "pcm" {
		t.Fatalf("got %s/%s: %q", r.Intent, r.Lang, r.Text)
	}
	r2, err := e.Chat(context.Background(), "t1", "m-1", "hello", "")
	if err != nil {
		t.Fatal(err)
	}
	if r2.Intent != IntentGeneralInfo {
		t.Fatalf("intent = %s", r2.Intent)
	}
}

func TestChatEmptyText(t *testing.T) {
	e := newTestEngine()
	if _, err := e.Chat(context.Background(), "t1", "m-1", "   ", ""); err == nil {
		t.Fatal("expected error for empty text")
	}
}

func TestVoiceUnsetNLUFailsClosed(t *testing.T) {
	e := newTestEngine()
	_, err := e.Voice(context.Background(), "t1", "m-1", "QUJD", "")
	if !errors.Is(err, ErrVoiceProviderUnset) {
		t.Fatalf("err = %v", err)
	}
	if _, err := e.Voice(context.Background(), "t1", "m-1", "", ""); err == nil {
		t.Fatal("expected error for empty audio")
	}
}

func TestNextContributionMonth(t *testing.T) {
	now := time.Date(2025, 8, 10, 0, 0, 0, 0, time.UTC)
	got := nextContributionMonth(time.Date(2025, 7, 25, 0, 0, 0, 0, time.UTC), now)
	if got.Format("2006-01") != "2025-08" {
		t.Fatalf("got %s", got)
	}
	// Stale last contribution → current month.
	got = nextContributionMonth(time.Date(2024, 1, 25, 0, 0, 0, 0, time.UTC), now)
	if got.Format("2006-01") != "2025-08" {
		t.Fatalf("stale: got %s", got)
	}
	// No history → current month.
	if got := nextContributionMonth(time.Time{}, now); got.Format("2006-01") != "2025-08" {
		t.Fatalf("empty: got %s", got)
	}
}

func TestAnnuityCertain(t *testing.T) {
	pot, pension := annuityCertain(money.NGN(1_000_000), money.NGN(50_000), 10)
	if pot <= money.NGN(1_000_000) {
		t.Fatalf("pot did not grow: %d", pot)
	}
	if pension != pot/180 {
		t.Fatalf("pension = %d, pot = %d", pension, pot)
	}
	if p0, _ := annuityCertain(0, 0, 10); p0 != 0 {
		t.Fatalf("zero inputs: %d", p0)
	}
}

func TestFormatNaira(t *testing.T) {
	cases := map[money.Kobo]string{
		0:                  "₦0.00",
		money.Kobo(50):     "₦0.50",
		money.NGN(1234):    "₦1,234.00",
		money.NGN(1234567): "₦1,234,567.00",
		money.Kobo(-250):   "-₦2.50",
	}
	for in, want := range cases {
		if got := FormatNaira(in); got != want {
			t.Errorf("FormatNaira(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestRedact(t *testing.T) {
	if got := Redact("PIN 12345678901 here"); got != "PIN ••••8901 here" {
		t.Fatalf("redact: %q", got)
	}
	if got := Redact("call 0803"); got != "call 0803" { // short runs kept
		t.Fatalf("short run: %q", got)
	}
	if got := Redact("no digits"); got != "no digits" {
		t.Fatalf("plain: %q", got)
	}
	if got := Redact("0123456789"); got != "••••6789" {
		t.Fatalf("account: %q", got)
	}
}

func TestFallbackSlots(t *testing.T) {
	s := fallbackSlots("what pension in 12 years")
	if s["years"] != 12 {
		t.Fatalf("years = %v", s["years"])
	}
	s = fallbackSlots("I pay ₦25,000 naira monthly")
	if s["amount_naira"] != 25000.0 {
		t.Fatalf("amount = %v", s["amount_naira"])
	}
	s = fallbackSlots("payment for 2025-03")
	if s["period"] != "2025-03" {
		t.Fatalf("period = %v", s["period"])
	}
	if _, ok := fallbackSlots("in 12 years")["amount_naira"]; ok {
		t.Fatal("amount must require a naira marker")
	}
}
