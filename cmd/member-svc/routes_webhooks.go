package main

// routes_webhooks.go — Wave 10 (Track C): signed settlement callbacks for
// the G9 instant top-up rails (POST /api/v1/webhooks/instant-rails).
//
// Wave 9 shipped instant top-ups webhook-free: PENDING rode the recon
// flow via the deterministic rail reference / NIP session id. This route
// adds the rail-side confirmation path. It is mounted PUBLIC (no bearer
// token — the rail cannot hold one) but is SIGNATURE-VERIFIED: every
// callback must carry X-InstantRail-Signature: sha256=<hex HMAC-SHA256 of
// the raw body> keyed by INSTANT_RAIL_WEBHOOK_SECRET (see
// internal/vendors/webhooks.go). Unsigned or mis-signed callbacks are
// 401; an unset secret fails closed with 503 (never accept unsigned).
//
// Replay safety: the event's event_id is the idempotency anchor —
// internal/contribution InstantStore.Settle records applied event ids and
// treats a replay as a duplicate no-op. Amount mismatches and opposite
// terminal states are 409 conflicts and never silently applied.
//
// On a CONFIRMED settlement the member-RSA credit posts here (the Wave-9
// flow deferred it to recon): debit custody-cash / credit
// member-rsa:{member} under the idempotent ledger reference
// "instant:{rail-reference}", following the contribution posting
// convention (integer kobo). The recon fallback stays intact — a
// custodian statement line still confirms anything the webhook missed.

import (
	"errors"
	"net/http"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/vendors"
)

var errWebhookUnconfigured = errors.New("instant rail webhook secret not configured (set INSTANT_RAIL_WEBHOOK_SECRET)")

// instantRailWebhookSecret resolves the shared webhook secret. A var so
// tests can stub it without touching process env; production reads
// INSTANT_RAIL_WEBHOOK_SECRET.
var instantRailWebhookSecret = func() []byte {
	return []byte(httpsrv.Getenv("INSTANT_RAIL_WEBHOOK_SECRET", ""))
}

// instantRailWebhook handles POST /api/v1/webhooks/instant-rails.
func (d *deps) instantRailWebhook(w http.ResponseWriter, r *http.Request) {
	secret := instantRailWebhookSecret()
	if len(secret) == 0 {
		// Fail-closed: with no secret configured NO callback can be
		// verified, so none may be accepted.
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "WEBHOOK_UNCONFIGURED", errWebhookUnconfigured)
		return
	}
	body, err := vendors.ReadInstantRailBody(r.Body)
	if err != nil {
		httpsrv.WriteError(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", err)
		return
	}
	if !vendors.VerifyInstantRailSignature(secret, body, r.Header.Get(vendors.InstantRailSignatureHeader)) {
		httpsrv.WriteError(w, http.StatusUnauthorized, "BAD_SIGNATURE",
			errors.New("missing or invalid instant rail webhook signature"))
		return
	}
	ev, err := vendors.ParseInstantRailEvent(body)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_EVENT", err)
		return
	}
	target := contribution.InstantConfirmed
	if ev.Type == vendors.InstantRailEventFailed {
		target = contribution.InstantFailed
	}
	tenant := httpsrv.TenantOf(r)
	// Pre-open the ledger accounts for a confirmable top-up so the
	// settlement post below cannot fail AFTER the state transition is
	// recorded (postings are kobo-balanced by construction; the only
	// failure mode was a missing account).
	if target == contribution.InstantConfirmed {
		if tp, ok := instantTopups.ByReference(ev.Reference); ok &&
			tp.Status == contribution.InstantPending && tp.Amount == ev.AmountKobo {
			d.openMemberAccounts(tenant, tp.MemberID)
		}
	}
	topup, res := instantTopups.Settle(ev.EventID, ev.Reference, ev.AmountKobo, target, ev.Reason, ev.SettledAt)
	switch res {
	case contribution.ConfirmDuplicate:
		// Idempotent replay: acknowledge without re-posting anything.
		httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"status": "DUPLICATE", "reference": ev.Reference})
		return
	case contribution.ConfirmUnknown:
		// Fail-closed but retryable: the rail may re-deliver after the
		// initiating side is durable (recon fallback stays the anchor).
		httpsrv.WriteError(w, http.StatusNotFound, "UNKNOWN_REFERENCE",
			errors.New("no instant top-up under this rail reference"))
		return
	case contribution.ConfirmConflict:
		httpsrv.WriteError(w, http.StatusConflict, "EVENT_CONFLICT",
			errors.New("settlement event contradicts the stored top-up (amount or terminal state)"))
		return
	}

	// ConfirmApplied: transition PENDING → target applied. Only CONFIRMED
	// posts money; FAILED just records the terminal failure.
	posted := false
	if target == contribution.InstantConfirmed {
		ref := "instant:" + topup.Reference
		if !ledgerReferences(d.ledger, "instant:")[ref] {
			d.openMemberAccounts(tenant, topup.MemberID)
			if _, err := d.moneyLedger().Post(tenant, "instant top-up settlement "+topup.Reference, ref, []ledger.Posting{
				{AccountID: "custody-cash", Debit: topup.Amount},
				{AccountID: rsaAccount(topup.MemberID), Credit: topup.Amount},
			}); err != nil {
				httpsrv.WriteError(w, http.StatusInternalServerError, "POST_FAILED", err)
				return
			}
			posted = true
		}
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
			Action: "contribution.instant.settled", EntityType: "instant_topup", EntityID: topup.Reference,
			After: map[string]any{
				"member_id": topup.MemberID, "rail": topup.Rail, "amount_kobo": int64(topup.Amount),
				"status": target, "event_id": ev.EventID, "ledger_posted": posted,
				"efcc_reportable": topup.EFCCReportable, "failure_reason": topup.FailureReason,
			}})
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"reference":     topup.Reference,
		"status":        topup.Status,
		"ledger_posted": posted,
	})
}
