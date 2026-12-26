// notification-service: templated SMS/email/push/WhatsApp with audit
// trail (§4, FR-503, INT-07) and the Meta WhatsApp Cloud API webhook:
// GET verifies the subscription challenge, POST receives inbound member
// messages (signature-verified) and replies through the chatbot intent
// engine. The webhook is gated by the per-tenant "whatsapp" feature flag
// (opt-out, NFR-20).
package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/chatbot"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/i18n"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/prefs"
	"github.com/munisp/pfaengine/internal/store"
	"github.com/munisp/pfaengine/internal/tenancy"
	"github.com/munisp/pfaengine/internal/vendors"
)

// deps bundles the collaborators the handlers operate on, so the mux is
// testable without env vars or network access.
type deps struct {
	svc         *notify.Service
	wa          *vendors.Client
	verifyToken string
	tenants     *tenancy.Registry
	responder   chatbot.Responder
	locale      i18n.Locale
	// resolveLocale maps an inbound WhatsApp sender ("from", bare digits)
	// to the member's preferred locale via the phone→member mapping in
	// prefs. When nil (or the number is unknown) replies fall back to
	// d.locale. NOTE: prefs.Store is in-memory per process — member-svc
	// links phones in its own process, so cross-service resolution needs a
	// shared store (Postgres/Redis) in production.
	resolveLocale func(from string) i18n.Locale
	// sendText delivers a chatbot reply; injectable for tests. When nil the
	// reply is computed but not sent (WhatsApp send not configured).
	sendText func(ctx context.Context, to, body string) (string, error)
	// sendInteractive delivers a rich Cloud API interactive message (reply
	// buttons / list); when nil, replies degrade to the numbered text
	// fallback (see waReply).
	sendInteractive func(ctx context.Context, to string, msg notify.WAInteractive) (string, error)
	// ux is the WhatsApp conversation layer (welcome menu, journeys,
	// shortcuts, escalation). Nil keeps the legacy canned-reply behavior.
	ux *waUX
	// ready is the /readyz probe (DB liveness when DATABASE_URL is wired);
	// nil means always ready (in-memory mode).
	ready func(context.Context) error
}

func main() {
	var sender notify.Sender = &notify.MockSender{}
	if os.Getenv("TERMII_API_KEY") != "" { // INT-07
		sender = &vendors.Termii{
			APIKey: os.Getenv("TERMII_API_KEY"), SenderID: appx.Env("TERMII_SENDER_ID", "PFAEngine"),
			BaseURL: appx.Env("TERMII_BASE_URL", "https://v3.api.termii.com"),
		}
	}
	svc := notify.NewService(sender)
	registerTemplates(svc)

	wa := &vendors.Client{
		PhoneNumberID: os.Getenv("WHATSAPP_PHONE_NUMBER_ID"),
		AccessToken:   os.Getenv("WHATSAPP_ACCESS_TOKEN"),
		AppSecret:     os.Getenv("WHATSAPP_APP_SECRET"),
		BaseURL:       appx.Env("WHATSAPP_BASE_URL", "https://graph.facebook.com/v21.0"),
	}
	d := &deps{
		svc:         svc,
		wa:          wa,
		verifyToken: os.Getenv("WHATSAPP_VERIFY_TOKEN"),
		tenants:     tenancy.NewRegistry(),
		locale:      i18n.English,
	}
	// Phone→locale resolution shared with member-svc (in-memory; see the
	// resolveLocale field comment for the cross-service limitation).
	memberPrefs := prefs.NewStore()
	d.resolveLocale = memberPrefs.LocaleForPhone
	if bundles, err := i18n.LoadDir(appx.Env("I18N_DIR", "i18n")); err != nil {
		log.Printf("[notification] i18n bundles unavailable (%v); replies fall back to message keys", err)
	} else {
		d.responder = chatbot.Responder{Bundles: bundles}
		d.ux = newWAUX(bundles)
		// Human-escalation seam: the phone→member mapping resolves the
		// sender; the case is opened in member-svc's casemgmt engine when
		// MEMBER_SVC_URL is set, else the UX layer serves the documented
		// support-channels fallback (see docs/UX-WHATSAPP.md).
		d.ux.memberFor = memberPrefs.MemberForPhone
		if base := os.Getenv("MEMBER_SVC_URL"); base != "" {
			d.ux.escalate = httpEscalator(base, nil)
			d.ux.caseStatus = httpCaseStatus(base, nil)
			log.Printf("[notification] whatsapp human escalation + case lookup -> %s (casemgmt)", base)
		}
	}
	if wa.AccessToken != "" {
		d.sendText = wa.SendText
		d.sendInteractive = waInteractiveSender(wa)
		svc.SendWhatsApp = func(ctx context.Context, to, template string, params []string) error {
			_, err := wa.SendTemplate(ctx, to, template, "en", params)
			return err
		}
	}
	// The platform tenant: webhook callbacks carry no tenant header, so the
	// "default" tenant's flags govern the WhatsApp channel unless a caller
	// pins X-Tenant-ID.
	if _, err := d.tenants.Provision(tenancy.Tenant{ID: "default", Name: "PFAEngine platform"}); err != nil {
		log.Fatalf("[notification] provision default tenant: %v", err)
	}

	// DATABASE_URL wiring (remediation wave): open+ping the pool at boot so
	// deploy healthchecks are honest. The notify service has no store repo
	// adapter yet, so the pool feeds the /readyz probe only.
	if dsn := appx.Env("DATABASE_URL", ""); dsn != "" {
		pool, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("[notification] DATABASE_URL set but store.Open failed: %v", err)
		}
		defer pool.Close()
		d.ready = httpsrv.DBReady(pool)
		log.Printf("[notification] db: connected (DATABASE_URL set)")
	} else {
		log.Printf("[notification] DATABASE_URL unset — sender is in-memory only")
	}

	appx.Serve("notification", appx.Env("PORT", "8089"), d.handler())
}

// registerTemplates registers the full notification-svc template registry
// (FR-503). The bodies reference exactly the vars the Wave-6 workflow
// activities (internal/workflow/activities.go) send — notify.Render only
// substitutes keys present in the vars map and leaves unknown {{placeholders}}
// literal, so no body may reference a var no caller sends.
//
//	ID                  Channel  Meta name          Vars sent by callers
//	contrib-received    SMS      —                  name, amount, period (ledger/contribution flow)
//	liveness-reminder   WHATSAPP liveness_reminder  rsa_id            (SendLivenessReminder)
//	member-notification SMS      member_notification ref             (NotifyMember)
//	nok-notification    SMS      nok_notification   nok_id, claim_id  (NotifyNOK)
//	sla-alarm           EMAIL    sla_alarm          subject + ONE of transfer_id / claim_id / ref
//	                                                       (RaiseSLAAlarm, EscalateClaim,
//	                                                       CompensateClaimApproval, EscalateDeathClaim,
//	                                                       RaiseFCYSLAAlarm — normalized to ref, see handler)
//
// Awkwardness documented (activities are another track's file — templates
// must fit the params as sent):
//   - liveness-reminder: the activity sends only rsa_id (no member name, no
//     deadline), so the body states the statutory 3-month grace period
//     generically instead of interpolating a date.
//   - member-notification: the activity sends only ref (no title/body), so
//     this is a generic "there is an update" notice keyed on the reference.
//   - sla-alarm: callers use three different id keys; the send handler
//     normalizes them into ref before rendering.
func registerTemplates(svc *notify.Service) {
	svc.RegisterTemplate(notify.Template{
		ID: "contrib-received", Channel: notify.SMS, Name: "Contribution received", Version: 1,
		Body: "Dear {{name}}, your RSA received NGN {{amount}} for {{period}}.",
	})
	// WhatsApp: Meta requires pre-approved template "liveness_reminder"
	// (one positional body variable — rsa_id — passed positionally by
	// notify.Service.dispatch). Ops must register the name with Meta; the
	// Body below is the fallback text when the WhatsApp hook is unwired.
	svc.RegisterTemplate(notify.Template{
		ID: "liveness-reminder", Channel: notify.WhatsApp, Name: "liveness_reminder", Version: 2,
		Body: "Dear retiree, your annual I-Am-Alive (liveness) verification for RSA {{rsa_id}} is due. " +
			"Please complete it in the PFAEngine app within 3 months of the due date to avoid suspension of your pension payments.",
	})
	svc.RegisterTemplate(notify.Template{
		ID: "member-notification", Channel: notify.SMS, Name: "member_notification", Version: 1,
		Body: "Dear customer, there is an update on your pension account regarding {{ref}}. " +
			"Sign in to the PFAEngine app or dial the USSD code for details. Never share your PIN or OTP — our staff will never ask for it.",
	})
	svc.RegisterTemplate(notify.Template{
		ID: "nok-notification", Channel: notify.SMS, Name: "nok_notification", Version: 1,
		Body: "Dear next-of-kin (ref {{nok_id}}), there is an update on death-benefit claim {{claim_id}}. " +
			"Payments on the late retiree's RSA remain suspended pending documentation. Please contact your PFA quoting the claim reference.",
	})
	// Internal ops alarm (not member-facing): Email channel, ref normalized
	// from transfer_id/claim_id/ref by the send handler.
	svc.RegisterTemplate(notify.Template{
		ID: "sla-alarm", Channel: notify.Email, Name: "sla_alarm", Version: 1,
		Body: "[SLA ALARM] {{subject}} — reference {{ref}} has breached its regulatory SLA. " +
			"Ops: investigate the queue and action immediately; PenCom reporting timelines apply.",
	})
}

// normalizeAlarmVars maps the heterogeneous entity-id keys the Wave-6 SLA
// alarm callers send (transfer_id for RaiseSLAAlarm, claim_id for the
// claim escalations, ref for RaiseFCYSLAAlarm) onto the single {{ref}} var
// the sla-alarm template renders. Callers' maps are decoded fresh per
// request, so mutating is safe.
func normalizeAlarmVars(templateID string, vars map[string]string) {
	if templateID != "sla-alarm" || vars == nil || vars["ref"] != "" {
		return
	}
	for _, k := range []string{"transfer_id", "claim_id"} {
		if v := vars[k]; v != "" {
			vars["ref"] = v
			return
		}
	}
}

// handler routes Meta webhook callbacks and health probes around the
// tenant middleware (they carry no X-Tenant-ID) while every API endpoint
// stays tenant-scoped.
func (d *deps) handler() http.Handler {
	mux := http.NewServeMux()
	httpsrv.HealthProbes(mux, "notification", d.ready)

	mux.HandleFunc("POST /v1/notifications/send", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			TemplateID string            `json:"template_id"`
			To         string            `json:"to"`
			Vars       map[string]string `json:"vars"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		normalizeAlarmVars(in.TemplateID, in.Vars)
		rec, err := d.svc.Send(appx.TenantOf(r), in.TemplateID, in.To, in.Vars)
		if err != nil {
			appx.Err(w, 422, "SEND_FAILED", err)
			return
		}
		appx.JSON(w, 200, rec)
	})

	mux.HandleFunc("GET /v1/notifications/audit", func(w http.ResponseWriter, r *http.Request) {
		appx.JSON(w, 200, d.svc.AuditTrail(appx.TenantOf(r)))
	})

	mux.HandleFunc("GET /webhooks/whatsapp", d.whatsappChallenge)
	mux.HandleFunc("POST /webhooks/whatsapp", d.whatsappInbound)

	// Wave 24 (Dapr, optional): subscription discovery + per-topic
	// delivery handlers (dapr.go). Sidecar deliveries carry no
	// X-Tenant-ID, so /dapr/* joins the webhook/health carve-out below
	// and the tenant comes from the envelope.
	d.wireDapr(mux)

	api := appx.TenantMiddleware(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/webhooks/") ||
			strings.HasPrefix(r.URL.Path, "/dapr/") ||
			r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			mux.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	})
}

// whatsappEnabled gates the webhook on the tenant's "whatsapp" feature flag
// (opt-out: absent flag means enabled). The tenant comes from X-Tenant-ID
// when present, else the platform "default" tenant.
func (d *deps) whatsappEnabled(r *http.Request) bool {
	tid := r.Header.Get("X-Tenant-ID")
	if tid == "" {
		tid = "default"
	}
	if d.tenants == nil {
		return true
	}
	if t, ok := d.tenants.Get(tid); ok {
		return t.FeatureEnabled("whatsapp")
	}
	return true
}

// whatsappChallenge answers Meta's subscription handshake:
// GET ?hub.mode=subscribe&hub.verify_token=...&hub.challenge=...
func (d *deps) whatsappChallenge(w http.ResponseWriter, r *http.Request) {
	if !d.whatsappEnabled(r) {
		appx.Err(w, http.StatusForbidden, "FEATURE_DISABLED", errors.New("whatsapp channel disabled for tenant"))
		return
	}
	challenge, ok := d.wa.VerifyChallenge(r.URL.Query(), d.verifyToken)
	if !ok {
		appx.Err(w, http.StatusForbidden, "CHALLENGE_FAILED", errors.New("webhook verification failed"))
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(challenge))
}

// whatsappInbound receives Cloud API webhook deliveries: the
// X-Hub-Signature-256 HMAC is verified against the app secret (401 on
// mismatch), then each inbound text message is classified by the chatbot
// and answered via SendText inside the 24-hour service window.
func (d *deps) whatsappInbound(w http.ResponseWriter, r *http.Request) {
	if !d.whatsappEnabled(r) {
		appx.Err(w, http.StatusForbidden, "FEATURE_DISABLED", errors.New("whatsapp channel disabled for tenant"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		appx.Err(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if !d.wa.VerifyWebhookSignature(body, r.Header.Get("X-Hub-Signature-256")) {
		appx.Err(w, http.StatusUnauthorized, "BAD_SIGNATURE", errors.New("invalid X-Hub-Signature-256"))
		return
	}
	msgs, err := d.wa.ParseInbound(body)
	if err != nil {
		appx.Err(w, http.StatusBadRequest, "BAD_PAYLOAD", err)
		return
	}
	// Interactive replies (button/list taps) arrive as type=interactive;
	// resolve them to the same canonical text the member could have typed
	// so taps, number shortcuts and keywords share one pipeline.
	waResolveInteractiveTaps(body, msgs)
	replies := 0
	for _, m := range msgs {
		if m.Type != "text" {
			continue
		}
		loc := d.locale
		if d.resolveLocale != nil {
			loc = d.resolveLocale(m.From)
		}
		reply := d.chatReply(r.Context(), loc, m)
		if err := d.deliver(r.Context(), m.From, reply); err != nil {
			appx.Err(w, http.StatusBadGateway, "WHATSAPP_SEND_FAILED", err)
			return
		}
		replies++
	}
	appx.JSON(w, http.StatusOK, map[string]any{"status": "ok", "messages": len(msgs), "replies": replies})
}
