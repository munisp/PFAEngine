// whatsapp_ux.go: the member-facing WhatsApp conversation layer (INT-07).
// It turns the T19 keyword intent engine into a guided, human-centered
// chat experience:
//
//   - first-run welcome with a guided main menu (Cloud API list message,
//     7 journeys), consistent "menu / back" affordance from anywhere;
//   - reply buttons (<=3) after every journey with the next-best action
//     (e.g. balance -> "See my growth"), so every answer ends one tap away
//     from the next step;
//   - number-shortcut parity: the plain-text fallback numbers every
//     option, and typing the number does exactly what tapping it does
//     (feature phones, interactive-disabled clients);
//   - polite session resume after inactivity;
//   - human escalation ("agent" / "human" / "person") into casemgmt
//     (COMPLAINT case via member-svc when MEMBER_SVC_URL is wired, with a
//     graceful documented fallback when the seam is unwired);
//   - typed case lookup: a case reference (cs-000123) is answered with
//     the live casemgmt status/last-update/next-step via the member-svc
//     self-service case list, scoped to the member mapped to this phone
//     (another member's case reads as not-found; the canned reply is the
//     fail-soft fallback when member-svc is unreachable);
//   - safety: balance replies never carry amounts (the balance journey
//     points at the authenticated app/USSD channels, matching the existing
//     auth gate), member-supplied digits (PIN/OTP-looking) are masked
//     before anything echoes or escalates them, and the I-Am-Alive journey
//     points to the existing PWA liveness pairing flow instead of
//     reimplementing it.
//
// The layer is deliberately layered: internal/chatbot stays the
// deterministic classifier and canned-reply source of truth; this file
// only orchestrates sessions, menus, buttons and delivery.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/munisp/pfaengine/internal/chatbot"
	"github.com/munisp/pfaengine/internal/i18n"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/vendors"
)

// waReply is one outbound turn: Text is always the complete plain-text
// rendering (sent as-is when interactive is unavailable or fails);
// Interactive, when set, is the rich Cloud API version of the same turn.
type waReply struct {
	Text        string
	Interactive *notify.WAInteractive
}

// waChoice is one selectable option (button or list row). ID is the
// stateless reply id sent to Meta and echoed back on tap; Text is the
// canonical trigger the choice is equivalent to typing.
type waChoice struct {
	ID    string
	Title string
	Text  string
}

// waSession is the per-sender conversation state. Sessions live in
// process memory (same model as prefs.Store — see deps.resolveLocale):
// they carry no PII, expire after the TTL, and a cold session simply
// re-welcomes the member.
type waSession struct {
	greeted bool
	lastAt  time.Time
	options []waChoice // numbered options of the last turn (1-based)
}

// waUX is the WhatsApp conversation engine. It is safe for concurrent
// use; all member-facing copy comes from the i18n bundles with English
// built-in defaults, so a missing bundle degrades gracefully.
type waUX struct {
	responder chatbot.Responder
	bundles   map[i18n.Locale]i18n.Bundle
	ttl       time.Duration
	now       func() time.Time

	// memberFor resolves a WhatsApp sender (E.164 digits) to a member ID
	// via the shared prefs phone mapping. escalate opens a human-handoff
	// case; caseStatus reads back a typed case reference. Both are
	// injectable seams (wired in main); the case lookup is scoped to the
	// member mapped to this phone, so another member's case is
	// indistinguishable from a typo (never a cross-member leak).
	memberFor  func(from string) (string, bool)
	escalate   func(ctx context.Context, memberID, from, summary string) (caseRef string, err error)
	caseStatus func(ctx context.Context, memberID, ref string) (info waCaseInfo, found bool, err error)

	mu       sync.Mutex
	sessions map[string]*waSession
}

func newWAUX(bundles map[i18n.Locale]i18n.Bundle) *waUX {
	return &waUX{
		responder: chatbot.Responder{Bundles: bundles},
		bundles:   bundles,
		ttl:       30 * time.Minute,
		now:       time.Now,
		sessions:  map[string]*waSession{},
	}
}

// ---- copy -----------------------------------------------------------------

// defaultWACopy holds the built-in English copy used when a bundle (or an
// individual key) is missing. The shipped i18n/en.json and
// i18n/pcm-NG.json override these; every key here must exist in both
// shipped bundles (pinned by the parity test).
var defaultWACopy = map[string]string{
	"wa.welcome":     "Welcome to PFAEngine! I'm your pension guide here on WhatsApp.",
	"wa.resume":      "Welcome back! Let's pick up where we left off.",
	"wa.menu_body":   "What would you like to do? Tap an option below, or reply with its number.",
	"wa.menu_cta":    "View options",
	"wa.footer_menu": "Reply 0 or MENU anytime to see this menu again.",

	"wa.row_balance":       "My RSA balance",
	"wa.desc_balance":      "See what is in your RSA today",
	"wa.row_contribution":  "My contributions",
	"wa.desc_contribution": "Your latest payments, explained",
	"wa.row_claims":        "Claims & benefits",
	"wa.desc_claims":       "Start or track a retirement claim",
	"wa.row_transfers":     "RSA transfer",
	"wa.desc_transfers":    "Follow your transfer, step by step",
	"wa.row_alive":         "I-Am-Alive check",
	"wa.desc_alive":        "Confirm you are alive this year",
	"wa.row_family":        "Family & next-of-kin",
	"wa.desc_family":       "Who inherits your pension",
	"wa.row_support":       "Support",
	"wa.desc_support":      "Talk to a real person",

	"wa.btn_growth":  "See my growth",
	"wa.btn_topup":   "Top up",
	"wa.btn_menu":    "Main menu",
	"wa.btn_agent":   "Talk to an agent",
	"wa.btn_balance": "My balance",
	"wa.btn_autopay": "Set up autopay",
	"wa.btn_case":    "Track my case",

	"wa.next_balance": "Want to see how your fund is growing?",
	"wa.next_contrib": "Tip: autopay keeps your savings moving.",
	// The Alive journey links out to the existing PWA liveness pairing
	// flow (Home -> I-Am-Alive -> /api/v1/liveness/challenges); it is
	// never reimplemented in chat.
	"wa.next_alive": "Finish it in the app: Home > I-Am-Alive.",

	// Typed case lookup (Wave 24): a member who sends a case reference
	// gets the live status, last update and next step; the not-found copy
	// deliberately never confirms whether the reference exists on someone
	// else's profile.
	"wa.case_status_line":     "Case %s is %s. Last update: %s. %s",
	"wa.case_updated_unknown": "just now",
	"wa.case_not_found": "I couldn't find case %s on your profile. Check the number and try again, " +
		"or see all your cases in the app under Support.",
	"wa.case_next_open":     "Next step: our team will pick it up — you don't need to do anything.",
	"wa.case_next_progress": "Next step: an agent is working on it and will reach out if anything is needed.",
	"wa.case_next_member":   "Next step: it's waiting on you — open the app under Support to continue.",
	"wa.case_next_third":    "Next step: we're waiting on a third party; we'll keep you posted.",
	"wa.case_next_done":     "Next step: this case is closed — reply AGENT if anything is still unresolved.",

	"wa.support_body": "You're through to support. A human agent is one tap away — or track a case you already opened.",
	"wa.agent_handoff": "Done — I've passed you to our support team. Your case number is %s. " +
		"A real person will reach out shortly; keep the number to track it.",
	"wa.agent_offline": "I couldn't open a case just now, but our team is ready to help: call 0800-PFA-HELP " +
		"(Mon-Fri, 8am-5pm WAT) or use Support in the app. Never share your PIN — we will never ask for it.",
}

// t resolves copy: member locale -> English bundle -> built-in default ->
// the key itself (never panics, mirroring i18n.Bundle.T semantics).
func (u *waUX) t(loc i18n.Locale, key string, args ...any) string {
	if b, ok := u.bundles[loc]; ok {
		if s := b.T(key, args...); s != key {
			return s
		}
	}
	if loc != i18n.English {
		if b, ok := u.bundles[i18n.English]; ok {
			if s := b.T(key, args...); s != key {
				return s
			}
		}
	}
	if s, ok := defaultWACopy[key]; ok {
		if len(args) > 0 {
			return fmt.Sprintf(s, args...)
		}
		return s
	}
	return key
}

// ---- journeys -------------------------------------------------------------

// waJourney is one main-menu journey. Key mirrors chatbot's canned-reply
// key for the same intent (chatbot.intentKey is unexported; the parity is
// pinned by tests asserting identical replies for keyword vs. tap).
type waJourney struct {
	ID      string // stateless reply id ("j:balance")
	Key     string // canned reply key (as used by internal/chatbot)
	RowKey  string // i18n key for the menu row title
	DescKey string // i18n key for the menu row description
	Trigger string // canonical text equivalent of choosing this journey
}

// waJourneys is the main menu, in display order: the number shortcut is
// the 1-based position, so "1" == tapping "My RSA balance".
var waJourneys = []waJourney{
	{ID: "j:balance", Key: "chat.balance", RowKey: "wa.row_balance", DescKey: "wa.desc_balance", Trigger: "balance"},
	{ID: "j:contributions", Key: "chat.last_contribution", RowKey: "wa.row_contribution", DescKey: "wa.desc_contribution", Trigger: "contribution"},
	{ID: "j:claims", Key: "chat.claims", RowKey: "wa.row_claims", DescKey: "wa.desc_claims", Trigger: "retirement claim"},
	{ID: "j:transfers", Key: "chat.transfer_status", RowKey: "wa.row_transfers", DescKey: "wa.desc_transfers", Trigger: "transfer"},
	{ID: "j:alive", Key: "chat.i_am_alive", RowKey: "wa.row_alive", DescKey: "wa.desc_alive", Trigger: "alive"},
	{ID: "j:family", Key: "chat.nominee", RowKey: "wa.row_family", DescKey: "wa.desc_family", Trigger: "next of kin"},
	{ID: "j:support", RowKey: "wa.row_support", DescKey: "wa.desc_support", Trigger: "support"},
}

// waNext holds the next-best-action buttons (<=3, Cloud API limit) shown
// after each journey, keyed by journey/extra id. Every journey ends with
// "Main menu" so the affordance is consistent.
var waNext = map[string][]waChoice{
	"j:balance": {
		{ID: "j:projection", Title: "", Text: "projection"}, // title key wa.btn_growth
		{ID: "j:topup", Title: "", Text: "top up"},          // wa.btn_topup
		{ID: "wa:menu", Title: "", Text: "menu"},            // wa.btn_menu
	},
	"j:contributions": {
		{ID: "j:balance", Title: "", Text: "balance"},
		{ID: "j:autopay", Title: "", Text: "autopay"},
		{ID: "wa:menu", Title: "", Text: "menu"},
	},
	"j:claims": {
		{ID: "wa:case", Title: "", Text: "case status"},
		{ID: "wa:agent", Title: "", Text: "agent"},
		{ID: "wa:menu", Title: "", Text: "menu"},
	},
	"j:transfers": {
		{ID: "wa:agent", Title: "", Text: "agent"},
		{ID: "wa:menu", Title: "", Text: "menu"},
	},
	"j:alive": {
		{ID: "wa:agent", Title: "", Text: "agent"},
		{ID: "wa:menu", Title: "", Text: "menu"},
	},
	"j:family": {
		{ID: "wa:agent", Title: "", Text: "agent"},
		{ID: "wa:menu", Title: "", Text: "menu"},
	},
	"j:complaint": {
		{ID: "wa:agent", Title: "", Text: "agent"},
		{ID: "wa:case", Title: "", Text: "case status"},
		{ID: "wa:menu", Title: "", Text: "menu"},
	},
	"j:case": {
		{ID: "wa:agent", Title: "", Text: "agent"},
		{ID: "wa:menu", Title: "", Text: "menu"},
	},
}

// waNextTitles localizes the button titles for the choices above.
var waNextTitles = map[string]string{
	"j:projection": "wa.btn_growth",
	"j:topup":      "wa.btn_topup",
	"j:balance":    "wa.btn_balance",
	"j:autopay":    "wa.btn_autopay",
	"wa:menu":      "wa.btn_menu",
	"wa:agent":     "wa.btn_agent",
	"wa:case":      "wa.btn_case",
}

// waFooter picks the closing line (next-best-action nudge where one is
// defined) per journey.
var waFooter = map[string]string{
	"j:balance":       "wa.next_balance",
	"j:contributions": "wa.next_contrib",
	"j:alive":         "wa.next_alive",
}

// waIntentJourney maps chatbot intents onto journey ids so a typed keyword
// gets the same buttons as a tapped row. Duplicates chatbot's intentKey
// (unexported); the keyword-vs-tap parity test pins the mapping.
var waIntentJourney = map[chatbot.Intent]string{
	chatbot.IntentBalance:          "j:balance",
	chatbot.IntentLastContribution: "j:contributions",
	chatbot.IntentClaims:           "j:claims",
	chatbot.IntentTransferStatus:   "j:transfers",
	chatbot.IntentIAmAlive:         "j:alive",
	chatbot.IntentNominee:          "j:family",
	chatbot.IntentComplaint:        "j:complaint",
	chatbot.IntentCaseStatus:       "j:case",
}

// waChoiceText maps every reply id we send to its canonical text, so a
// tap (interactive reply), a number shortcut and a typed keyword all flow
// through the one pipeline.
var waChoiceText = map[string]string{
	"wa:menu":         "menu",
	"wa:agent":        "agent",
	"wa:case":         "case status",
	"j:balance":       "balance",
	"j:contributions": "contribution",
	"j:claims":        "retirement claim",
	"j:transfers":     "transfer",
	"j:alive":         "alive",
	"j:family":        "next of kin",
	"j:support":       "support",
	"j:projection":    "projection",
	"j:topup":         "top up",
	"j:autopay":       "autopay",
}

// ---- session handling ------------------------------------------------------

// touch returns whether this is the first-ever contact (welcome) or a
// resume after the TTL, and refreshes the last-activity timestamp.
func (u *waUX) touch(from string) (welcome, resumed bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	s, ok := u.sessions[from]
	if !ok {
		s = &waSession{}
		u.sessions[from] = s
	}
	now := u.now()
	if !s.greeted {
		welcome = true
		s.greeted = true
	} else if now.Sub(s.lastAt) > u.ttl {
		resumed = true
	}
	s.lastAt = now
	return welcome, resumed
}

// setOptions records the numbered options of the outgoing turn.
func (u *waUX) setOptions(from string, choices []waChoice) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if s, ok := u.sessions[from]; ok {
		s.options = choices
	}
}

// options reads the pending numbered options.
func (u *waUX) options(from string) []waChoice {
	u.mu.Lock()
	defer u.mu.Unlock()
	if s, ok := u.sessions[from]; ok {
		return append([]waChoice(nil), s.options...)
	}
	return nil
}

// ---- the pipeline ----------------------------------------------------------

// reply computes the outbound turn for one inbound text. raw may already
// be canonicalized (taps/numbers resolved by the caller through
// resolveInput).
func (u *waUX) reply(ctx context.Context, from, raw string, loc i18n.Locale) waReply {
	welcome, resumed := u.touch(from)
	canonical := u.resolveInput(from, raw)
	rep := u.dispatch(ctx, from, canonical, loc)
	if welcome {
		rep = u.prepend(loc, rep, u.t(loc, "wa.welcome"))
	} else if resumed {
		rep = u.prepend(loc, rep, u.t(loc, "wa.resume"))
	}
	return rep
}

// resolveInput maps number shortcuts onto the pending options and is a
// no-op for everything else. Typing a number is identical to tapping the
// option of the same position (feature-phone parity).
func (u *waUX) resolveInput(from, raw string) string {
	t := strings.TrimSpace(raw)
	if t == "0" {
		return "menu"
	}
	if len(t) > 2 {
		return t
	}
	n := 0
	for _, r := range t {
		if r < '0' || r > '9' {
			return t
		}
		n = n*10 + int(r-'0')
	}
	if n == 0 {
		return t
	}
	opts := u.options(from)
	if n >= 1 && n <= len(opts) {
		return opts[n-1].Text
	}
	// No pending options: numbers follow the main-menu order.
	if n >= 1 && n <= len(waJourneys) {
		return waJourneys[n-1].Trigger
	}
	return t
}

var waMenuKeywords = map[string]bool{
	"menu": true, "back": true, "start": true, "options": true,
	"hi": true, "hello": true, "hey": true, "good morning": true,
	"good afternoon": true, "good evening": true,
	// Pidgin/common Nigerian greetings.
	"how far": true, "howfa": true, "sannu": true, "bawo": true,
}

var waSupportKeywords = map[string]bool{
	"support": true, "help": true, "customer care": true,
}

// waAgentKeywords escalate straight to a human-handoff case.
var waAgentKeywords = []string{
	"agent", "human", "operator", "real person", "talk to someone",
	"speak to someone", "speak to a person", "talk to a person",
	"follow person talk", "person wey sabi",
}

// waCaseRefRe detects a typed case reference (cs-000123) anywhere in the
// message — bare or embedded in a phrase ("wetin happen to cs-000123").
// Three digits minimum keeps casual chat ("cs-5") out of the lookup path.
var waCaseRefRe = regexp.MustCompile(`\bcs-\d{3,}\b`)

func (u *waUX) dispatch(ctx context.Context, from, text string, loc i18n.Locale) waReply {
	low := strings.ToLower(strings.TrimSpace(text))
	switch {
	case low == "":
		// Non-text or empty: keep the pre-UX behavior (canned help reply).
		return waReply{Text: u.responder.Reply(loc, text)}
	case waMenuKeywords[low]:
		return u.menu(loc, from)
	case waSupportKeywords[low]:
		return u.supportMenu(loc, from)
	case containsAny(low, waAgentKeywords):
		return u.escalateReply(ctx, from, text, loc)
	case waCaseRefRe.MatchString(low):
		// Typed case reference: live status lookup (member-scoped), with
		// the canned reply as the fail-soft fallback.
		return u.caseReply(ctx, from, waCaseRefRe.FindString(low), loc)
	default:
		intent := chatbot.Classify(text)
		if intent == chatbot.IntentUnknown {
			return u.unknownReply(loc, text, from)
		}
		return u.journeyReply(loc, text, from, waIntentJourney[intent])
	}
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// prepend adds a greeting line to both renderings of the turn.
func (u *waUX) prepend(loc i18n.Locale, rep waReply, line string) waReply {
	rep.Text = line + "\n\n" + rep.Text
	if rep.Interactive != nil {
		iv := *rep.Interactive
		iv.Body = line + "\n\n" + iv.Body
		if utf8.RuneCountInString(iv.Body) > notify.WAMaxBodyRunes {
			iv.Body = rep.Text // stay within the schema limit
		}
		rep.Interactive = &iv
	}
	return rep
}

// menu renders the main menu as a Cloud API list message plus its numbered
// text fallback.
func (u *waUX) menu(loc i18n.Locale, from string) waReply {
	rows := make([]notify.WARow, 0, len(waJourneys))
	choices := make([]waChoice, 0, len(waJourneys))
	for _, j := range waJourneys {
		title := u.t(loc, j.RowKey)
		rows = append(rows, notify.WARow{ID: j.ID, Title: title, Description: u.t(loc, j.DescKey)})
		choices = append(choices, waChoice{ID: j.ID, Title: title, Text: j.Trigger})
	}
	iv := notify.ListMessage(
		u.t(loc, "wa.menu_body"), u.t(loc, "wa.footer_menu"),
		u.t(loc, "wa.menu_cta"), rows...)
	u.setOptions(from, choices)
	return waReply{Text: iv.TextFallback(), Interactive: &iv}
}

// supportMenu is the support journey: human handoff, case tracking, or
// back to the menu.
func (u *waUX) supportMenu(loc i18n.Locale, from string) waReply {
	choices := []waChoice{
		{ID: "wa:agent", Title: u.t(loc, "wa.btn_agent"), Text: "agent"},
		{ID: "wa:case", Title: u.t(loc, "wa.btn_case"), Text: "case status"},
		{ID: "wa:menu", Title: u.t(loc, "wa.btn_menu"), Text: "menu"},
	}
	iv := notify.ReplyButtons(u.t(loc, "wa.support_body"), u.t(loc, "wa.footer_menu"), buttonsOf(choices)...)
	u.setOptions(from, choices)
	return waReply{Text: iv.TextFallback(), Interactive: &iv}
}

// unknownReply keeps the canned help text and attaches the guided menu so
// a confused member is one tap from a valid path.
func (u *waUX) unknownReply(loc i18n.Locale, text, from string) waReply {
	canned := u.responder.Reply(loc, text)
	rep := u.menu(loc, from)
	rep.Text = canned + "\n\n" + rep.Text
	iv := *rep.Interactive
	iv.Body = canned + "\n\n" + iv.Body
	if utf8.RuneCountInString(iv.Body) > notify.WAMaxBodyRunes {
		iv.Body = canned
	}
	rep.Interactive = &iv
	return rep
}

// journeyReply renders a journey answer: the existing canned reply (same
// text the chatbot has always sent — no balances or PINs ever leave the
// authenticated channels) plus next-best-action buttons.
func (u *waUX) journeyReply(loc i18n.Locale, text, from, jid string) waReply {
	canned := u.responder.Reply(loc, text)
	next, ok := waNext[jid]
	if !ok {
		next = []waChoice{{ID: "wa:menu", Text: "menu"}}
	}
	choices := make([]waChoice, 0, len(next))
	for _, c := range next {
		title := u.t(loc, waNextTitles[c.ID])
		choices = append(choices, waChoice{ID: c.ID, Title: title, Text: c.Text})
	}
	footerKey, ok := waFooter[jid]
	if !ok {
		footerKey = "wa.footer_menu"
	}
	iv := notify.ReplyButtons(canned, u.t(loc, footerKey), buttonsOf(choices)...)
	u.setOptions(from, choices)
	return waReply{Text: iv.TextFallback(), Interactive: &iv}
}

// escalateReply routes "agent"/"human" to human handoff: it opens a
// casemgmt COMPLAINT case via the wired seam, or — when the seam is
// unwired (no member mapping or no MEMBER_SVC_URL) — answers with the
// support-channels fallback. Member-supplied digits are masked before they
// reach the case (never echo a PIN/OTP).
func (u *waUX) escalateReply(ctx context.Context, from, text string, loc i18n.Locale) waReply {
	memberID, known := "", false
	if u.memberFor != nil {
		memberID, known = u.memberFor(from)
	}
	if known && u.escalate != nil {
		summary := maskPII(truncateRunes(text, 300))
		if ref, err := u.escalate(ctx, memberID, from, summary); err == nil {
			return u.closing(loc, from, u.t(loc, "wa.agent_handoff", ref))
		}
		// Fall through to the offline copy: never surface technical detail.
	}
	return u.closing(loc, from, u.t(loc, "wa.agent_offline"))
}

// waCaseInfo is the member-safe projection of a casemgmt case: the
// canonical reference, the lifecycle status and the last-update time.
// Nothing else (descriptions, comments, internal queue data) ever leaves
// member-svc through this seam.
type waCaseInfo struct {
	Ref       string
	Status    string
	UpdatedAt time.Time
}

// caseReply answers a typed case reference with the live casemgmt status
// when the member↔phone mapping and the member-svc seam are both wired.
// Everything fails SOFT: an unknown sender, an unwired seam or an
// unreachable member-svc fall back to the canned case-status journey
// (which points at the app); a reference not found FOR THIS MEMBER
// (absent or someone else's — the lookup is member-scoped, so the two
// are indistinguishable by design) gets the not-found copy, which never
// confirms whether the reference exists on another profile.
func (u *waUX) caseReply(ctx context.Context, from, ref string, loc i18n.Locale) waReply {
	memberID, known := "", false
	if u.memberFor != nil {
		memberID, known = u.memberFor(from)
	}
	if known && u.caseStatus != nil {
		info, found, err := u.caseStatus(ctx, memberID, ref)
		switch {
		case err != nil:
			// member-svc unreachable: fall through to the canned reply.
		case !found:
			return u.caseClosing(loc, from, u.t(loc, "wa.case_not_found", ref))
		default:
			return u.caseClosing(loc, from, u.caseLine(loc, info))
		}
	}
	return u.journeyReply(loc, "case status", from, "j:case")
}

// caseClosing renders a case-lookup turn with the two next-best actions:
// talk to an agent, or back to the menu.
func (u *waUX) caseClosing(loc i18n.Locale, from, body string) waReply {
	choices := []waChoice{
		{ID: "wa:agent", Title: u.t(loc, "wa.btn_agent"), Text: "agent"},
		{ID: "wa:menu", Title: u.t(loc, "wa.btn_menu"), Text: "menu"},
	}
	iv := notify.ReplyButtons(body, u.t(loc, "wa.footer_menu"), buttonsOf(choices)...)
	u.setOptions(from, choices)
	return waReply{Text: iv.TextFallback(), Interactive: &iv}
}

// caseLine renders the human status summary: status, last update and the
// next step derived from the status.
func (u *waUX) caseLine(loc i18n.Locale, info waCaseInfo) string {
	status := strings.ToLower(strings.ReplaceAll(info.Status, "_", " "))
	if status == "" {
		status = "open"
	}
	updated := u.t(loc, "wa.case_updated_unknown")
	if !info.UpdatedAt.IsZero() {
		updated = info.UpdatedAt.Format("2 Jan 2006, 3:04 PM MST")
	}
	return u.t(loc, "wa.case_status_line", info.Ref, status, updated, u.t(loc, waCaseNextKey(info.Status)))
}

// waCaseNextKey maps the casemgmt lifecycle status onto the member-facing
// next-step copy key.
func waCaseNextKey(status string) string {
	switch strings.ToUpper(status) {
	case "TRIAGED", "IN_PROGRESS", "ESCALATED":
		return "wa.case_next_progress"
	case "PENDING_MEMBER":
		return "wa.case_next_member"
	case "PENDING_THIRD_PARTY":
		return "wa.case_next_third"
	case "RESOLVED", "CLOSED":
		return "wa.case_next_done"
	default: // OPEN, REOPENED, anything new
		return "wa.case_next_open"
	}
}

// closing renders a terminal turn with just the Main menu affordance.
func (u *waUX) closing(loc i18n.Locale, from, body string) waReply {
	choices := []waChoice{{ID: "wa:menu", Title: u.t(loc, "wa.btn_menu"), Text: "menu"}}
	iv := notify.ReplyButtons(body, u.t(loc, "wa.footer_menu"), buttonsOf(choices)...)
	u.setOptions(from, choices)
	return waReply{Text: iv.TextFallback(), Interactive: &iv}
}

// buttonsOf converts choices to Cloud API reply buttons.
func buttonsOf(choices []waChoice) []notify.WAButton {
	out := make([]notify.WAButton, 0, len(choices))
	for _, c := range choices {
		out = append(out, notify.WAButton{ID: c.ID, Title: c.Title})
	}
	return out
}

// ---- inbound taps ----------------------------------------------------------

// waResolveInteractiveTaps converts Cloud API interactive replies (button
// / list taps) into the same canonical text the member could have typed,
// in place. vendors.ParseInbound keeps the message but leaves Text empty
// for type=interactive; this bridge recovers the tap from the raw payload
// so taps, numbers and keywords share one pipeline.
func waResolveInteractiveTaps(body []byte, msgs []vendors.InboundMessage) {
	var p struct {
		Entry []struct {
			Changes []struct {
				Value struct {
					Messages []struct {
						From        string `json:"from"`
						Type        string `json:"type"`
						Interactive *struct {
							ButtonReply *struct {
								ID    string `json:"id"`
								Title string `json:"title"`
							} `json:"button_reply"`
							ListReply *struct {
								ID    string `json:"id"`
								Title string `json:"title"`
							} `json:"list_reply"`
						} `json:"interactive"`
					} `json:"messages"`
				} `json:"value"`
			} `json:"changes"`
		} `json:"entry"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return
	}
	type tap struct{ id, title string }
	taps := map[string][]tap{}
	for _, e := range p.Entry {
		for _, ch := range e.Changes {
			for _, m := range ch.Value.Messages {
				if m.Type != "interactive" || m.Interactive == nil {
					continue
				}
				switch {
				case m.Interactive.ButtonReply != nil:
					taps[m.From] = append(taps[m.From], tap{m.Interactive.ButtonReply.ID, m.Interactive.ButtonReply.Title})
				case m.Interactive.ListReply != nil:
					taps[m.From] = append(taps[m.From], tap{m.Interactive.ListReply.ID, m.Interactive.ListReply.Title})
				}
			}
		}
	}
	if len(taps) == 0 {
		return
	}
	used := map[string]int{}
	for i := range msgs {
		if msgs[i].Type != "interactive" {
			continue
		}
		q := taps[msgs[i].From]
		idx := used[msgs[i].From]
		used[msgs[i].From]++
		if idx >= len(q) {
			continue
		}
		if canon, ok := waChoiceText[q[idx].id]; ok {
			msgs[i].Text = canon
			msgs[i].Type = "text"
		} else if q[idx].title != "" {
			// Unknown id: fall back to the tapped title so the keyword
			// classifier still has a chance.
			msgs[i].Text = q[idx].title
			msgs[i].Type = "text"
		}
	}
}

// ---- PII masking -----------------------------------------------------------

// maskPII masks every run of >=4 digits with notify.MaskPIN semantics
// (show last 3) so a member who pastes a PIN, OTP or RSA number never has
// it echoed back or stored in full in a support case.
func maskPII(s string) string {
	var b strings.Builder
	runes := []rune(s)
	for i := 0; i < len(runes); {
		if runes[i] < '0' || runes[i] > '9' {
			b.WriteRune(runes[i])
			i++
			continue
		}
		j := i
		for j < len(runes) && runes[j] >= '0' && runes[j] <= '9' {
			j++
		}
		run := string(runes[i:j])
		if len(run) >= 4 {
			b.WriteString(notify.MaskPIN(run))
		} else {
			b.WriteString(run)
		}
		i = j
	}
	return b.String()
}

// truncateRunes caps s at n runes (case summaries stay tidy).
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

// ---- delivery + wiring seams ------------------------------------------------

// chatReply computes the reply for one inbound message: the full UX layer
// when wired, else the legacy canned responder (nil-safe for tests that
// construct deps without the UX layer).
func (d *deps) chatReply(ctx context.Context, loc i18n.Locale, m vendors.InboundMessage) waReply {
	if d.ux == nil {
		return waReply{Text: d.responder.HandleWhatsApp(loc, m)}
	}
	return d.ux.reply(ctx, m.From, m.Text, loc)
}

// deliver sends one turn: rich interactive payload when possible, the
// numbered plain-text fallback otherwise (or when Meta rejects the
// interactive send).
func (d *deps) deliver(ctx context.Context, to string, rep waReply) error {
	if rep.Interactive != nil && d.sendInteractive != nil {
		if _, err := d.sendInteractive(ctx, to, *rep.Interactive); err == nil {
			return nil
		} else {
			log.Printf("[notification] interactive send to %s failed (%v); falling back to text", to, err)
		}
	}
	if d.sendText == nil {
		return nil
	}
	_, err := d.sendText(ctx, to, rep.Text)
	return err
}

// waInteractiveSender posts interactive payloads to the Cloud API using
// the exported fields of the vendors client (the vendors package is
// another track's file; this sender mirrors its SendText transport).
func waInteractiveSender(c *vendors.Client) func(ctx context.Context, to string, msg notify.WAInteractive) (string, error) {
	return func(ctx context.Context, to string, msg notify.WAInteractive) (string, error) {
		if err := msg.Validate(); err != nil {
			return "", err
		}
		b, err := json.Marshal(msg.Payload(to))
		if err != nil {
			return "", err
		}
		base := strings.TrimSuffix(c.BaseURL, "/")
		if base == "" {
			base = "https://graph.facebook.com/v21.0"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			base+"/"+c.PhoneNumberID+"/messages", bytes.NewReader(b))
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+c.AccessToken)
		req.Header.Set("Content-Type", "application/json")
		hc := c.HTTP
		if hc == nil {
			hc = &http.Client{Timeout: 15 * time.Second}
		}
		resp, err := hc.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 300 {
			return "", fmt.Errorf("whatsapp interactive: %s: %s", resp.Status, string(raw))
		}
		var out struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || len(out.Messages) == 0 {
			return "", fmt.Errorf("whatsapp interactive: bad response: %s", string(raw))
		}
		return out.Messages[0].ID, nil
	}
}

// httpEscalator wires human escalation to the existing case management
// engine: POST {MEMBER_SVC_URL}/api/v1/members/{id}/cases (the member
// self-service case endpoint, casemgmt TypeComplaint, SourceMember). It is
// the cheap integration path; when MEMBER_SVC_URL is unset the UX layer
// serves the documented support-channels fallback instead.
func httpEscalator(base string, hc *http.Client) func(ctx context.Context, memberID, from, summary string) (string, error) {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return func(ctx context.Context, memberID, from, summary string) (string, error) {
		payload := map[string]any{
			"type":        "COMPLAINT",
			"subject":     "WhatsApp: member asked for a human agent",
			"description": summary,
			"tags":        []string{"whatsapp", "chatbot-escalation"},
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost,
			strings.TrimSuffix(base, "/")+"/api/v1/members/"+url.PathEscape(memberID)+"/cases",
			bytes.NewReader(b))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-ID", "default")
		resp, err := hc.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			raw, _ := io.ReadAll(resp.Body)
			return "", fmt.Errorf("escalation: %s: %s", resp.Status, string(raw))
		}
		var out struct {
			Case struct {
				ID string `json:"id"`
			} `json:"case"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Case.ID == "" {
			return "", fmt.Errorf("escalation: unreadable case response")
		}
		return out.Case.ID, nil
	}
}

// httpCaseStatus wires typed case lookups to member-svc casemgmt reads:
// GET {MEMBER_SVC_URL}/api/v1/members/{id}/cases — the member
// self-service case list, same endpoint family and transport as the
// escalation POST above (tenant header only, no member PII beyond the
// path). The typed reference is matched within THAT member's case list:
// scoping the read to the member mapped to the phone IS the ownership
// check, so a case belonging to someone else is indistinguishable from a
// typo (found=false) and nothing ever leaks across members.
func httpCaseStatus(base string, hc *http.Client) func(ctx context.Context, memberID, ref string) (waCaseInfo, bool, error) {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return func(ctx context.Context, memberID, ref string) (waCaseInfo, bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			strings.TrimSuffix(base, "/")+"/api/v1/members/"+url.PathEscape(memberID)+"/cases", nil)
		if err != nil {
			return waCaseInfo{}, false, err
		}
		req.Header.Set("X-Tenant-ID", "default")
		resp, err := hc.Do(req)
		if err != nil {
			return waCaseInfo{}, false, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			return waCaseInfo{}, false, fmt.Errorf("case lookup: %s: %s", resp.Status, string(raw))
		}
		var out struct {
			Cases []struct {
				ID        string    `json:"id"`
				Status    string    `json:"status"`
				UpdatedAt time.Time `json:"updated_at"`
			} `json:"cases"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return waCaseInfo{}, false, fmt.Errorf("case lookup: unreadable response")
		}
		for _, c := range out.Cases {
			if strings.EqualFold(c.ID, ref) {
				return waCaseInfo{Ref: c.ID, Status: c.Status, UpdatedAt: c.UpdatedAt}, true, nil
			}
		}
		return waCaseInfo{}, false, nil
	}
}
