package main

// Conversation-layer tests (INT-07, WhatsApp UX wave): first-run welcome
// and guided menu, next-best-action buttons, number-shortcut parity with
// taps, polite session resume, human-escalation routing (wired + offline
// seam), PII masking, and the safety rule that no balance amount or PIN
// ever leaves the authenticated channels.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/chatbot"
	"github.com/munisp/pfaengine/internal/i18n"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/prefs"
	"github.com/munisp/pfaengine/internal/tenancy"
	"github.com/munisp/pfaengine/internal/vendors"
)

// shippedBundles loads the real i18n/ directory so tests exercise the
// shipped en + pcm-NG copy.
func shippedBundles(t *testing.T) map[i18n.Locale]i18n.Bundle {
	t.Helper()
	b, err := i18n.LoadDir("../../i18n")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type sentInteractive struct {
	to  string
	msg notify.WAInteractive
}

// newUXDeps builds deps with the full UX layer over the shipped bundles.
func newUXDeps(t *testing.T, memberPrefs *prefs.Store) (*deps, *[]sentLog, *[]sentInteractive) {
	t.Helper()
	reg := tenancy.NewRegistry()
	if _, err := reg.Provision(tenancy.Tenant{ID: "default", Name: "platform"}); err != nil {
		t.Fatal(err)
	}
	bundles := shippedBundles(t)
	ux := newWAUX(bundles)
	if memberPrefs != nil {
		ux.memberFor = memberPrefs.MemberForPhone
	}
	var sent []sentLog
	var sentIv []sentInteractive
	d := &deps{
		svc:         notify.NewService(&notify.MockSender{}),
		wa:          &vendors.Client{AppSecret: testAppSecret, PhoneNumberID: "pn-1", AccessToken: "tok"},
		verifyToken: "verify-tok",
		tenants:     reg,
		locale:      i18n.English,
		responder:   chatbot.Responder{Bundles: bundles},
		ux:          ux,
		sendText: func(ctx context.Context, to, body string) (string, error) {
			sent = append(sent, sentLog{to, body})
			return "wamid-text", nil
		},
		sendInteractive: func(ctx context.Context, to string, msg notify.WAInteractive) (string, error) {
			sentIv = append(sentIv, sentInteractive{to, msg})
			return "wamid-iv", nil
		},
	}
	return d, &sent, &sentIv
}

func lastInteractive(t *testing.T, sent *[]sentInteractive) notify.WAInteractive {
	t.Helper()
	if len(*sent) == 0 {
		t.Fatal("no interactive message sent")
	}
	m := (*sent)[len(*sent)-1].msg
	if err := m.Validate(); err != nil {
		t.Fatalf("sent payload fails schema validation: %v", err)
	}
	return m
}

// TestFirstRunWelcomeMenu: a member's first-ever message gets the welcome
// plus the guided main menu as a Cloud API list message (7 journeys);
// later messages drop the welcome.
func TestFirstRunWelcomeMenu(t *testing.T) {
	d, _, sentIv := newUXDeps(t, nil)
	h := d.handler()

	if rr := postWebhook(t, h, inboundPayload("hi")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := lastInteractive(t, sentIv)
	if m.Kind != notify.WAKindList {
		t.Fatalf("kind = %q, want list", m.Kind)
	}
	rows := 0
	for _, s := range m.Sections {
		rows += len(s.Rows)
	}
	if rows != len(waJourneys) {
		t.Fatalf("menu rows = %d, want %d", rows, len(waJourneys))
	}
	if !strings.Contains(m.Body, "Welcome") {
		t.Errorf("first-run body missing welcome: %q", m.Body)
	}
	if m.CTA == "" {
		t.Error("list CTA must be set")
	}

	if rr := postWebhook(t, h, inboundPayload("menu")); rr.Code != http.StatusOK {
		t.Fatalf("second: status=%d", rr.Code)
	}
	m = lastInteractive(t, sentIv)
	if strings.Contains(m.Body, "Welcome") {
		t.Errorf("repeat contact must not re-welcome: %q", m.Body)
	}
}

// TestJourneyNextBestAction: the balance journey answers with the canned
// (auth-gated, amount-free) text plus next-best-action buttons ending in
// Main menu, and the footer nudges the growth journey.
func TestJourneyNextBestAction(t *testing.T) {
	d, _, sentIv := newUXDeps(t, nil)
	h := d.handler()

	if rr := postWebhook(t, h, inboundPayload("how much dey my account")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	m := lastInteractive(t, sentIv)
	if m.Kind != notify.WAKindButtons {
		t.Fatalf("kind = %q, want buttons", m.Kind)
	}
	if len(m.Buttons) > notify.WAMaxButtons {
		t.Fatalf("buttons = %d, exceeds Cloud API limit", len(m.Buttons))
	}
	var ids []string
	for _, b := range m.Buttons {
		ids = append(ids, b.ID)
	}
	want := []string{"j:projection", "j:topup", "wa:menu"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("balance next-actions = %v, want %v", ids, want)
	}
	if !strings.Contains(m.Footer, "growing") {
		t.Errorf("footer nudge missing: %q", m.Footer)
	}
	// Safety: the balance journey never discloses amounts on WhatsApp —
	// it points at the authenticated app/USSD channels.
	if strings.Contains(m.Body, "₦") {
		t.Errorf("balance reply must not carry an amount: %q", m.Body)
	}
}

// TestNumberShortcutParity: typing the option number behaves exactly like
// tapping it — the menu numbering follows the row order, and "0"/"menu"
// always returns to the main menu.
func TestNumberShortcutParity(t *testing.T) {
	d, _, sentIv := newUXDeps(t, nil)
	h := d.handler()

	postWebhook(t, h, inboundPayload("menu")) // options 1..7 = journeys
	if rr := postWebhook(t, h, inboundPayload("1")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	m := lastInteractive(t, sentIv)
	if !strings.Contains(m.Body, "RSA balance") {
		t.Fatalf(`"1" should open the balance journey, got %q`, m.Body)
	}

	// After the journey, options 1..3 mirror the buttons: 2 = Top up.
	if rr := postWebhook(t, h, inboundPayload("2")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	m = lastInteractive(t, sentIv)
	if !strings.Contains(strings.ToLower(m.Body), "top up") {
		t.Fatalf(`"2" should trigger the Top up button, got %q`, m.Body)
	}

	// "0" is the universal back affordance.
	postWebhook(t, h, inboundPayload("0"))
	m = lastInteractive(t, sentIv)
	if m.Kind != notify.WAKindList {
		t.Fatalf(`"0" should return the main menu list, got kind %q`, m.Kind)
	}
}

// TestInteractiveTapInbound: a Cloud API interactive reply (button tap)
// resolves to the same turn as typing the keyword.
func TestInteractiveTapInbound(t *testing.T) {
	d, _, sentIv := newUXDeps(t, nil)
	h := d.handler()

	body := `{"object":"whatsapp_business_account","entry":[{"id":"e1","changes":[{"field":"messages","value":{` +
		`"messages":[{"from":"2348030000000","id":"wamid.t1","timestamp":"1735689600","type":"interactive",` +
		`"interactive":{"type":"button_reply","button_reply":{"id":"j:balance","title":"My RSA balance"}}}]}}]}]}`
	if rr := postWebhook(t, h, body); rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	m := lastInteractive(t, sentIv)
	if !strings.Contains(m.Body, "RSA balance") {
		t.Fatalf("tap on j:balance should open the balance journey, got %q", m.Body)
	}

	// List-row taps resolve too.
	body = `{"object":"whatsapp_business_account","entry":[{"id":"e1","changes":[{"field":"messages","value":{` +
		`"messages":[{"from":"2348030000000","id":"wamid.t2","timestamp":"1735689601","type":"interactive",` +
		`"interactive":{"type":"list_reply","list_reply":{"id":"j:support","title":"Support"}}}]}}]}]}`
	if rr := postWebhook(t, h, body); rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	m = lastInteractive(t, sentIv)
	if !strings.Contains(m.Body, "support") {
		t.Fatalf("tap on j:support should open the support menu, got %q", m.Body)
	}
}

// TestSessionResume: after the inactivity TTL the member is welcomed back
// politely instead of dropped into a cold flow.
func TestSessionResume(t *testing.T) {
	d, sent, _ := newUXDeps(t, nil)
	now := time.Date(2025, 1, 1, 9, 0, 0, 0, time.UTC)
	d.ux.now = func() time.Time { return now }
	h := d.handler()

	postWebhook(t, h, inboundPayload("balance"))
	if len(*sent) != 0 {
		t.Fatal("interactive-capable deps should not send plain text")
	}
	now = now.Add(2 * time.Hour) // beyond the 30-minute TTL
	rep := d.ux.reply(context.Background(), "2348030000000", "balance", i18n.English)
	if !strings.Contains(rep.Text, "Welcome back") {
		t.Fatalf("resume reply missing welcome-back line: %q", rep.Text)
	}
}

// TestEscalationRoutingWired: "human"/"agent" opens a casemgmt case
// through the wired seam and tells the member the case reference.
func TestEscalationRoutingWired(t *testing.T) {
	memberPrefs := prefs.NewStore()
	memberPrefs.LinkPhone("+2348030000000", "prs-1")

	d, _, sentIv := newUXDeps(t, memberPrefs)
	var gotMember, gotSummary string
	d.ux.escalate = func(ctx context.Context, memberID, from, summary string) (string, error) {
		gotMember, gotSummary = memberID, summary
		return "cs-000123", nil
	}
	h := d.handler()

	if rr := postWebhook(t, h, inboundPayload("I want to talk to a human please")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	m := lastInteractive(t, sentIv)
	if !strings.Contains(m.Body, "cs-000123") {
		t.Fatalf("handoff reply must carry the case ref: %q", m.Body)
	}
	if gotMember != "prs-1" {
		t.Errorf("escalation memberID = %q, want prs-1", gotMember)
	}
	if gotSummary == "" {
		t.Error("escalation summary must not be empty")
	}
}

// TestEscalationOfflineSeam: with no case-management wiring the member
// still gets warm, useful support directions — never a technical error.
func TestEscalationOfflineSeam(t *testing.T) {
	d, _, sentIv := newUXDeps(t, nil)
	h := d.handler()

	if rr := postWebhook(t, h, inboundPayload("agent")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	m := lastInteractive(t, sentIv)
	if !strings.Contains(m.Body, "0800-PFA-HELP") {
		t.Fatalf("offline seam should give support channels: %q", m.Body)
	}
	if strings.Contains(strings.ToLower(m.Body), "error") {
		t.Errorf("member copy must not expose technical detail: %q", m.Body)
	}
}

// TestEscalationMasksPII: a member who pastes a PIN/OTP/RSA number never
// has it stored or echoed in full — digit runs >=4 are masked to the last
// 3 before they reach the case.
func TestEscalationMasksPII(t *testing.T) {
	memberPrefs := prefs.NewStore()
	memberPrefs.LinkPhone("+2348030000000", "prs-1")

	d, _, _ := newUXDeps(t, memberPrefs)
	var gotSummary string
	d.ux.escalate = func(ctx context.Context, memberID, from, summary string) (string, error) {
		gotSummary = summary
		return "cs-1", nil
	}
	h := d.handler()

	postWebhook(t, h, inboundPayload("talk to a human, my pin is 1234 and rsa PEN100200300"))
	if strings.Contains(gotSummary, "1234") && !strings.Contains(gotSummary, "*234") {
		t.Errorf("PIN leaked in full: %q", gotSummary)
	}
	if strings.Contains(gotSummary, "PEN100200300") {
		t.Errorf("RSA number leaked in full: %q", gotSummary)
	}
	if !strings.Contains(gotSummary, "PEN******300") {
		t.Errorf("RSA number should be masked to last 3: %q", gotSummary)
	}
}

// TestMaskPII pins the masking helper directly.
func TestMaskPII(t *testing.T) {
	cases := map[string]string{
		"my pin is 1234":        "my pin is *234",
		"otp 483920":            "otp ***920",
		"call 2348030000000":    "call **********000",
		"see you at 5 pm":       "see you at 5 pm",
		"case cs-000123 please": "case cs-***123 please",
	}
	for in, want := range cases {
		if got := maskPII(in); got != want {
			t.Errorf("maskPII(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestKeywordTapParity: every main-menu journey answers identically
// whether reached by keyword, number shortcut or tap (they all funnel
// into the same canonical trigger).
func TestKeywordTapParity(t *testing.T) {
	d, _, _ := newUXDeps(t, nil)
	for i, j := range waJourneys {
		byKeyword := d.ux.reply(context.Background(), "k"+j.ID, j.Trigger, i18n.English)
		if canon, ok := waChoiceText[j.ID]; ok && canon != j.Trigger {
			t.Errorf("journey %s: choice text %q != trigger %q", j.ID, canon, j.Trigger)
		}
		if j.Key != "" {
			canned := d.responder.Reply(i18n.English, j.Trigger)
			if !strings.Contains(byKeyword.Text, canned) {
				t.Errorf("journey %d (%s): reply %q missing canned %q", i+1, j.ID, byKeyword.Text, canned)
			}
		}
	}
}

// TestHTTPEscalatorShape: the member-svc seam posts a COMPLAINT case to
// the member self-service endpoint and reads back the case id.
func TestHTTPEscalatorShape(t *testing.T) {
	var gotPath, gotTenant, gotType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotTenant = r.URL.Path, r.Header.Get("X-Tenant-ID")
		var in struct {
			Type string `json:"type"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		gotType = in.Type
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"case":{"id":"cs-000777"},"merged":false}`))
	}))
	defer srv.Close()

	ref, err := httpEscalator(srv.URL, srv.Client())(context.Background(), "prs-1", "2348030000000", "needs help")
	if err != nil {
		t.Fatal(err)
	}
	if ref != "cs-000777" {
		t.Fatalf("case ref = %q", ref)
	}
	if gotPath != "/api/v1/members/prs-1/cases" {
		t.Errorf("path = %q", gotPath)
	}
	if gotType != "COMPLAINT" {
		t.Errorf("case type = %q, want COMPLAINT", gotType)
	}
	if gotTenant != "default" {
		t.Errorf("tenant = %q", gotTenant)
	}
}

// TestInteractiveFallbackToText: when the interactive send fails, the
// member still gets the full numbered text rendering.
func TestInteractiveFallbackToText(t *testing.T) {
	d, sent, _ := newUXDeps(t, nil)
	d.sendInteractive = func(ctx context.Context, to string, msg notify.WAInteractive) (string, error) {
		return "", io.ErrUnexpectedEOF
	}
	h := d.handler()

	if rr := postWebhook(t, h, inboundPayload("menu")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	if len(*sent) != 1 {
		t.Fatalf("text fallback sends = %d, want 1", len(*sent))
	}
	body := (*sent)[0].body
	for _, want := range []string{"1.", "2.", "7.", "MENU"} {
		if !strings.Contains(body, want) {
			t.Errorf("text fallback %q missing %q", body, want)
		}
	}
}

// ---- typed case lookup (Wave 24) -------------------------------------------

// TestCaseLookupHappyPath: a member who types a case reference gets the
// live status, last update and next step from the wired casemgmt seam,
// with agent/menu next actions.
func TestCaseLookupHappyPath(t *testing.T) {
	memberPrefs := prefs.NewStore()
	memberPrefs.LinkPhone("+2348030000000", "prs-1")

	d, _, sentIv := newUXDeps(t, memberPrefs)
	var gotMember, gotRef string
	d.ux.caseStatus = func(ctx context.Context, memberID, ref string) (waCaseInfo, bool, error) {
		gotMember, gotRef = memberID, ref
		return waCaseInfo{Ref: "cs-000123", Status: "IN_PROGRESS",
			UpdatedAt: time.Date(2025, 2, 3, 14, 30, 0, 0, time.UTC)}, true, nil
	}
	h := d.handler()

	if rr := postWebhook(t, h, inboundPayload("cs-000123")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	m := lastInteractive(t, sentIv)
	for _, want := range []string{"cs-000123", "in progress", "3 Feb 2025", "Next step"} {
		if !strings.Contains(m.Body, want) {
			t.Errorf("case reply %q missing %q", m.Body, want)
		}
	}
	if gotMember != "prs-1" || gotRef != "cs-000123" {
		t.Errorf("lookup args = (%q, %q), want (prs-1, cs-000123)", gotMember, gotRef)
	}
	// Next actions: agent + main menu.
	var ids []string
	for _, b := range m.Buttons {
		ids = append(ids, b.ID)
	}
	if strings.Join(ids, ",") != "wa:agent,wa:menu" {
		t.Errorf("case reply buttons = %v, want [wa:agent wa:menu]", ids)
	}
}

// TestCaseLookupNotFound: an unknown reference answers with the not-found
// copy — never a technical error, never a hint about other profiles.
func TestCaseLookupNotFound(t *testing.T) {
	memberPrefs := prefs.NewStore()
	memberPrefs.LinkPhone("+2348030000000", "prs-1")

	d, _, sentIv := newUXDeps(t, memberPrefs)
	d.ux.caseStatus = func(ctx context.Context, memberID, ref string) (waCaseInfo, bool, error) {
		return waCaseInfo{}, false, nil
	}
	h := d.handler()

	if rr := postWebhook(t, h, inboundPayload("cs-000999")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	m := lastInteractive(t, sentIv)
	if !strings.Contains(m.Body, "couldn't find case cs-000999") {
		t.Fatalf("not-found copy missing: %q", m.Body)
	}
	if strings.Contains(strings.ToLower(m.Body), "error") {
		t.Errorf("member copy must not expose technical detail: %q", m.Body)
	}
}

// TestCaseLookupWrongOwnerMasked: the lookup is scoped to the member
// mapped to the phone — a case that belongs to someone else is
// indistinguishable from a typo (the seam never sees other members'
// cases, and the reply never confirms the reference exists).
func TestCaseLookupWrongOwnerMasked(t *testing.T) {
	memberPrefs := prefs.NewStore()
	memberPrefs.LinkPhone("+2348030000000", "prs-1")

	// Real HTTP seam against a member-svc double: prs-1 owns cs-000123;
	// cs-000777 belongs to another member and is not in prs-1's list.
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"cases":[{"id":"cs-000123","status":"OPEN","updated_at":"2025-02-03T14:30:00Z"}]}`))
	}))
	defer srv.Close()

	d, _, sentIv := newUXDeps(t, memberPrefs)
	d.ux.caseStatus = httpCaseStatus(srv.URL, srv.Client())
	h := d.handler()

	if rr := postWebhook(t, h, inboundPayload("cs-000777")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	m := lastInteractive(t, sentIv)
	if !strings.Contains(m.Body, "couldn't find case cs-000777") {
		t.Fatalf("wrong-owner must read as not-found: %q", m.Body)
	}
	if strings.Contains(m.Body, "someone else") || strings.Contains(m.Body, "OPEN") {
		t.Errorf("reply leaks the other member's case: %q", m.Body)
	}
	if gotPath != "/api/v1/members/prs-1/cases" {
		t.Errorf("lookup path = %q, want member-scoped list", gotPath)
	}

	// …and the member's own case resolves through the same seam.
	if rr := postWebhook(t, h, inboundPayload("CS-000123")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	m = lastInteractive(t, sentIv)
	if !strings.Contains(m.Body, "Case cs-000123 is open") {
		t.Fatalf("own case should resolve: %q", m.Body)
	}
}

// TestCaseLookupServiceDownFallback: when member-svc is unreachable the
// member gets the canned case-status reply (fail-soft), never a technical
// error.
func TestCaseLookupServiceDownFallback(t *testing.T) {
	memberPrefs := prefs.NewStore()
	memberPrefs.LinkPhone("+2348030000000", "prs-1")

	d, _, sentIv := newUXDeps(t, memberPrefs)
	d.ux.caseStatus = func(ctx context.Context, memberID, ref string) (waCaseInfo, bool, error) {
		return waCaseInfo{}, false, io.ErrUnexpectedEOF
	}
	h := d.handler()

	if rr := postWebhook(t, h, inboundPayload("cs-000123")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	m := lastInteractive(t, sentIv)
	canned := d.responder.Reply(i18n.English, "case status")
	if !strings.Contains(m.Body, canned) {
		t.Fatalf("service-down should fall back to the canned reply %q, got %q", canned, m.Body)
	}
}

// TestCaseLookupUnknownSenderFallback: without a phone→member mapping the
// lookup can never be ownership-checked, so the canned reply is served.
func TestCaseLookupUnknownSenderFallback(t *testing.T) {
	d, _, sentIv := newUXDeps(t, nil)
	called := false
	d.ux.caseStatus = func(ctx context.Context, memberID, ref string) (waCaseInfo, bool, error) {
		called = true
		return waCaseInfo{}, false, nil
	}
	h := d.handler()

	if rr := postWebhook(t, h, inboundPayload("cs-000123")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	if called {
		t.Error("case seam must not be called for an unmapped sender")
	}
	m := lastInteractive(t, sentIv)
	canned := d.responder.Reply(i18n.English, "case status")
	if !strings.Contains(m.Body, canned) {
		t.Fatalf("unknown sender should get the canned reply %q, got %q", canned, m.Body)
	}
}

// TestCaseLookupPidginCopy: pcm-NG members get the Pidgin case-status
// rendering through the same lookup path.
func TestCaseLookupPidginCopy(t *testing.T) {
	memberPrefs := prefs.NewStore()
	memberPrefs.LinkPhone("+2348030000000", "prs-1")
	memberPrefs.Set("prs-1", i18n.Pidgin)

	d, _, sentIv := newUXDeps(t, memberPrefs)
	d.resolveLocale = memberPrefs.LocaleForPhone
	d.ux.caseStatus = func(ctx context.Context, memberID, ref string) (waCaseInfo, bool, error) {
		return waCaseInfo{Ref: ref, Status: "RESOLVED",
			UpdatedAt: time.Date(2025, 2, 3, 14, 30, 0, 0, time.UTC)}, true, nil
	}
	h := d.handler()

	if rr := postWebhook(t, h, inboundPayload("cs-000123")); rr.Code != http.StatusOK {
		t.Fatalf("status=%d", rr.Code)
	}
	m := lastInteractive(t, sentIv)
	if !strings.Contains(m.Body, "Case cs-000123 dey resolved") {
		t.Fatalf("Pidgin case reply = %q", m.Body)
	}
	if !strings.Contains(m.Body, "don close") {
		t.Errorf("Pidgin next-step copy missing: %q", m.Body)
	}
}

// TestHTTPCaseStatusShape: the member-svc seam GETs the member-scoped
// case list with the same tenant transport as the escalation POST.
func TestHTTPCaseStatusShape(t *testing.T) {
	var gotMethod, gotPath, gotTenant string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotTenant = r.Method, r.URL.Path, r.Header.Get("X-Tenant-ID")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"cases":[{"id":"cs-000777","status":"PENDING_MEMBER","updated_at":"2025-02-03T14:30:00Z"}]}`))
	}))
	defer srv.Close()

	info, found, err := httpCaseStatus(srv.URL, srv.Client())(context.Background(), "prs-1", "cs-000777")
	if err != nil || !found {
		t.Fatalf("lookup = (%v, %v)", found, err)
	}
	if info.Status != "PENDING_MEMBER" || info.UpdatedAt.IsZero() {
		t.Errorf("info = %+v", info)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/v1/members/prs-1/cases" || gotTenant != "default" {
		t.Errorf("request = %s %s tenant=%q", gotMethod, gotPath, gotTenant)
	}

	// Reference casing is normalized (members type CS-000777 too).
	if _, found, err = httpCaseStatus(srv.URL, srv.Client())(context.Background(), "prs-1", "CS-000777"); err != nil || !found {
		t.Errorf("case-insensitive match = (%v, %v)", found, err)
	}
}

// TestPidginJourneyCopy: pcm-NG members get the warm Pidgin copy through
// the same journeys, including button titles.
func TestPidginJourneyCopy(t *testing.T) {
	memberPrefs := prefs.NewStore()
	memberPrefs.LinkPhone("+2348030000000", "prs-1")
	memberPrefs.Set("prs-1", i18n.Pidgin)

	d, _, sentIv := newUXDeps(t, memberPrefs)
	d.resolveLocale = memberPrefs.LocaleForPhone
	h := d.handler()

	postWebhook(t, h, inboundPayload("menu"))
	m := lastInteractive(t, sentIv)
	if !strings.Contains(m.Body, "Wetin you wan do") {
		t.Errorf("Pidgin menu body = %q", m.Body)
	}

	postWebhook(t, h, inboundPayload("1"))
	m = lastInteractive(t, sentIv)
	if !strings.Contains(m.Footer, "dey grow") {
		t.Errorf("Pidgin footer nudge = %q", m.Footer)
	}
	found := false
	for _, b := range m.Buttons {
		if b.ID == "wa:menu" && b.Title == "Menu" {
			found = true
		}
	}
	if !found {
		t.Errorf("Pidgin buttons missing localized menu title: %+v", m.Buttons)
	}
}
