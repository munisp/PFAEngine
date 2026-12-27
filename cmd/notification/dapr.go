package main

// dapr.go — Wave 24: consume notification-relevant backbone events
// through the Dapr pub/sub building block (optional sidecar,
// docs/DAPR.md).
//
// GET /dapr/subscribe is Dapr's programmatic subscription discovery
// endpoint; each topic POST receives the structured CloudEvents 1.0
// envelope the internal/dapr BusAdapter publishes (.data carries the
// canonical events.Envelope unchanged). The topic handlers reuse the
// exact templated-send pipeline of POST /v1/notifications/send
// (notify.Service.Send + normalizeAlarmVars) — same handler logic,
// keyed off the event topic instead of an explicit template id.
//
// Tenant scoping: sidecar deliveries carry no X-Tenant-ID header, so
// these routes bypass the tenant middleware (same carve-out as
// /webhooks/) and take the tenant from the envelope's TenantID, which
// the publishing engine stamps authoritatively.
//
// Delivery semantics: Dapr retries non-2xx answers with backoff. The
// handlers therefore only fail (500) on malformed payloads; template /
// sender failures are answered 200 {"status":"skipped"} — a poison
// event must never hot-loop the subscription, and the direct HTTP send
// API remains the authoritative delivery surface.

import (
	"encoding/json"
	"log"
	"net/http"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/dapr"
	"github.com/munisp/pfaengine/internal/events"
)

// daprSubscriptions is the topic set the notification service consumes
// when a Dapr sidecar is attached. Every topic maps onto one registered
// template in registerTemplates.
var daprSubscriptions = []struct {
	Topic      string
	TemplateID string
}{
	// claim.decided (internal/benefit claimEvent: claim_id, rsa_id,
	// type, amount_kobo, state) → generic member notice keyed on the
	// claim reference.
	{events.TopicClaimDecided, "member-notification"},
	// retiree.liveness.due (internal/retiree: rsa_id, status,
	// next_liveness_due) → statutory I-Am-Alive reminder.
	{events.TopicLivenessDue, "liveness-reminder"},
	// contribution.posted → contrib-received (name/amount/period).
	// Canonical topic (deploy/kafka-topics.yaml); no engine publishes it
	// today, so the handler decodes tolerantly and skips incomplete
	// payloads (documented in docs/DAPR.md).
	{events.TopicContributionPosted, "contrib-received"},
	// verification.trigger.opened (Wave-30 internal/kyctrig: trigger_id,
	// subject_id, event/action) → generic member notice keyed on the
	// trigger reference. Payloads carry capture facts only — never raw
	// device ids or document material.
	{events.TopicVerificationTrigger, "member-notification"},
}

// daprSubscription is one entry of the discovery document Dapr's sidecar
// polls on GET /dapr/subscribe.
type daprSubscription struct {
	PubsubName string `json:"pubsubname"`
	Topic      string `json:"topic"`
	Route      string `json:"route"`
}

func daprRoute(topic string) string { return "/dapr/events/" + topic }

// daprSubscribeHandler answers the subscription discovery document.
func daprSubscribeHandler(w http.ResponseWriter, _ *http.Request) {
	out := make([]daprSubscription, 0, len(daprSubscriptions))
	for _, s := range daprSubscriptions {
		out = append(out, daprSubscription{
			PubsubName: dapr.DefaultPubsub,
			Topic:      s.Topic,
			Route:      daprRoute(s.Topic),
		})
	}
	appx.JSON(w, http.StatusOK, out)
}

// daprEventHandler handles one topic delivery: unwrap the CloudEvent,
// map the envelope onto the template vars, and send through the same
// pipeline as the direct send API.
func (d *deps) daprEventHandler(topic, templateID string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var ce dapr.CloudEvent
		if err := appx.Decode(r, &ce); err != nil {
			appx.Err(w, http.StatusBadRequest, "BAD_CLOUDEVENT", err)
			return
		}
		var env events.Envelope
		if err := json.Unmarshal(ce.Data, &env); err != nil {
			appx.Err(w, http.StatusBadRequest, "BAD_ENVELOPE", err)
			return
		}
		to, vars, ok := notificationForEvent(topic, templateID, env)
		if !ok {
			log.Printf("[notification] dapr event %s (id=%s) skipped: payload lacks template vars", topic, env.ID)
			appx.JSON(w, http.StatusOK, map[string]string{"status": "skipped", "event_id": env.ID})
			return
		}
		normalizeAlarmVars(templateID, vars)
		rec, err := d.svc.Send(env.TenantID, templateID, to, vars)
		if err != nil {
			// Not retryable through the broker (template/sender failure is
			// deterministic): acknowledge and skip, loudly logged.
			log.Printf("[notification] dapr event %s (id=%s) send failed: %v", topic, env.ID, err)
			appx.JSON(w, http.StatusOK, map[string]string{"status": "skipped", "event_id": env.ID})
			return
		}
		appx.JSON(w, http.StatusOK, map[string]any{"status": "sent", "event_id": env.ID, "delivery_id": rec.DeliveryID})
	}
}

// notificationForEvent maps one backbone envelope onto (recipient,
// template vars). The event payload carries entity references, not
// member PII, so the recipient token is the entity id (RSA PIN for
// member-facing channels); the channel gateway resolves the real address
// (see the resolveLocale comment on deps — same cross-service store
// limitation as phone→locale).
func notificationForEvent(topic, templateID string, env events.Envelope) (to string, vars map[string]string, ok bool) {
	var p map[string]any
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		return "", nil, false
	}
	str := func(k string) string {
		if v, okv := p[k]; okv {
			if s, okv := v.(string); okv {
				return s
			}
		}
		return ""
	}
	switch topic {
	case events.TopicLivenessDue:
		rsa := str("rsa_id")
		if rsa == "" {
			return "", nil, false
		}
		return rsa, map[string]string{"rsa_id": rsa}, true
	case events.TopicClaimDecided:
		claimID := str("claim_id")
		rsa := str("rsa_id")
		if claimID == "" || rsa == "" {
			return "", nil, false
		}
		return rsa, map[string]string{"ref": claimID}, true
	case events.TopicContributionPosted:
		name, amount, period := str("name"), str("amount"), str("period")
		to := str("rsa_pin")
		if to == "" {
			to = str("member_id")
		}
		if name == "" || amount == "" || period == "" || to == "" {
			return "", nil, false
		}
		return to, map[string]string{"name": name, "amount": amount, "period": period}, true
	case events.TopicVerificationTrigger:
		// Wave 30: verification workflow opened for the subject (re-KYC,
		// device review, KYB review). Recipient token is the subject id
		// (member/employer ref); the channel gateway resolves the address.
		subject, ref := str("subject_id"), str("trigger_id")
		if subject == "" || ref == "" {
			return "", nil, false
		}
		return subject, map[string]string{"ref": ref}, true
	default:
		return "", nil, false
	}
}

// wireDapr registers the subscription discovery endpoint and one POST
// handler per topic on mux. Called unconditionally: with no sidecar the
// routes are simply never hit (and are handy for local curl testing).
func (d *deps) wireDapr(mux *http.ServeMux) {
	mux.HandleFunc("GET /dapr/subscribe", daprSubscribeHandler)
	for _, s := range daprSubscriptions {
		mux.HandleFunc("POST "+daprRoute(s.Topic), d.daprEventHandler(s.Topic, s.TemplateID))
	}
	log.Printf("[notification] dapr pub/sub consumer wired: %d topic subscriptions (pubsub=%s)", len(daprSubscriptions), dapr.DefaultPubsub)
}
