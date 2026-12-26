package main

// instant.go — G9: instant PPP/VC top-up rails
// (POST /api/v1/contributions/instant).
//
// The member (or staff on their behalf) initiates an instant voluntary /
// micro-pension (PPP) top-up on one of three Nigerian collection rails:
//
//	paystack → hosted checkout URL (authorization_url)
//	opay     → dialable USSD code (ussd_code)
//	nip      → NIBSS Instant Payment bank-transfer instruction
//	           (nip_instruction, session-id tracked)
//
// Rails are env-configured and FAIL CLOSED: an unconfigured rail answers
// 503 RAIL_UNCONFIGURED (never a mock success). Confirmation is
// dual-path: the response is PENDING and settlement lands either on the
// signed instant-rail webhook (POST /api/v1/webhooks/instant-rails,
// HMAC-verified; see routes_webhooks.go) or on the existing
// recon/settlement fallback when the custodian statement line arrives —
// the rail reference is the recon anchor in both (docs/RAILS.md).
//
// Amount cap: single instant lodgments are capped at ₦5,000,000
// (500,000,000 kobo) — larger lodgments route through the
// employer/bank-transfer flow. A lodgment of exactly ₦5m is allowed but
// flagged efcc_reportable per the Jun-2024 VC circular (≥ ₦5m voluntary
// contributions are reportable to the EFCC).
//
// Idempotency: the same member + amount + idempotency_key always returns
// the same reference without re-calling the rail (the deterministic
// reference is the durable anchor; the in-memory store avoids duplicate
// rail calls in-process).
//
// Auth: member self-service — staff, or the member topping up their OWN
// account (Wave-6 OwnsRSA on member_id; unknown linkage fails closed).

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/vendors"
)

// InstantLodgmentCapKobo is the ₦5,000,000 single-lodgment cap (kobo);
// lodgments equal to it are allowed but EFCC-reportable (Jun-2024 VC
// circular).
const InstantLodgmentCapKobo = 500_000_000

// instantTopups is the process-wide idempotency ledger (the durable
// anchor is the deterministic reference + recon).
var instantTopups = contribution.NewInstantStore()

// instantRails resolves the configured rails. A var so tests can stub the
// env without touching process env; production reads vendors.FromEnv().
var instantRails = func() map[string]vendors.Rail {
	return vendors.FromEnv().Rails()
}

// instantReference derives the deterministic top-up reference. With an
// idempotency key the reference is a pure function of
// tenant|member|amount|key — a retry re-derives it even after a restart.
func instantReference(tenant, memberID string, amount money.Kobo, key string) string {
	if key == "" {
		b := make([]byte, 12)
		_, _ = rand.Read(b)
		return "inst-" + hex.EncodeToString(b)
	}
	sum := sha256.Sum256([]byte(tenant + "|" + memberID + "|" + strconv.FormatInt(int64(amount), 10) + "|" + key))
	return "inst-" + hex.EncodeToString(sum[:])[:24]
}

// instantHTTP runs the rail call with a bounded context.
func instantHTTP(rail vendors.Rail, req vendors.RailRequest) (vendors.RailResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return rail.Initiate(ctx, req)
}

// instantTopup handles POST /api/v1/contributions/instant.
func (d *deps) instantTopup(w http.ResponseWriter, r *http.Request) {
	var in struct {
		MemberID       string     `json:"member_id"`
		AmountKobo     money.Kobo `json:"amount_kobo"`
		Rail           string     `json:"rail"`
		IdempotencyKey string     `json:"idempotency_key,omitempty"`
		// DeviceID is the OPTIONAL opaque client device id (Wave 26;
		// X-Device-ID header wins — see device.go). Fail-open: never
		// required, recorded when present.
		DeviceID string `json:"device_id,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.MemberID == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("member_id is required"))
		return
	}
	p, ok := d.members.Person(in.MemberID)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	// Staff, or the member topping up their OWN account.
	if cl := authn.ClaimsOf(r); cl != nil && !cl.HasStaffRole() {
		if !cl.OwnsRSA(in.MemberID) {
			httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
				errors.New("members may only top up their own account"))
			return
		}
	}
	if in.AmountKobo <= 0 {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_AMOUNT",
			errors.New("amount_kobo must be a positive integer (kobo)"))
		return
	}
	if in.AmountKobo > InstantLodgmentCapKobo {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "AMOUNT_CAP",
			errors.New("single instant lodgments are capped at ₦5,000,000; larger lodgments use the employer/bank-transfer flow (voluntary contributions ≥ ₦5m are reported to the EFCC per the Jun-2024 VC circular)"))
		return
	}
	efccReportable := in.AmountKobo >= InstantLodgmentCapKobo

	// Idempotent replay: same member + amount + key → same top-up, no
	// duplicate rail call.
	if in.IdempotencyKey != "" {
		if prev, ok := instantTopups.Get(in.MemberID, in.AmountKobo, in.IdempotencyKey); ok {
			writeInstant(w, http.StatusOK, prev, vendors.RailResponse{Reference: prev.Reference}, true)
			return
		}
	}

	rail, ok := instantRails()[in.Rail]
	if !ok {
		if _, known := map[string]bool{vendors.RailPaystack: true, vendors.RailOPay: true, vendors.RailNIP: true}[in.Rail]; known {
			httpsrv.WriteError(w, http.StatusServiceUnavailable, "RAIL_UNCONFIGURED",
				errRail(in.Rail+" (set "+railEnvHint(in.Rail)+")"))
			return
		}
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_RAIL",
			errors.New("rail must be one of paystack|opay|nip"))
		return
	}

	tenant := httpsrv.TenantOf(r)
	ref := instantReference(tenant, in.MemberID, in.AmountKobo, in.IdempotencyKey)
	email := p.Email
	if email == "" {
		// Paystack requires an email; use a deterministic placeholder
		// (documented — the member's registry email is preferred).
		email = in.MemberID + "@instant.local"
	}
	resp, err := instantHTTP(rail, vendors.RailRequest{
		Reference: ref, Amount: in.AmountKobo, MemberID: in.MemberID, Email: email,
	})
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadGateway, "RAIL_ERROR", err)
		return
	}
	// Wave 26: OPTIONAL device capture (fail-open). The member-facing
	// rails are where honest device context exists; recorded on the
	// top-up record and in the member_device registry (0042).
	deviceID := deviceIDFrom(r, in.DeviceID)
	topup := contribution.InstantTopup{
		Reference: ref, TenantID: tenant, MemberID: in.MemberID,
		Rail: in.Rail, Amount: in.AmountKobo, Status: contribution.InstantPending,
		EFCCReportable: efccReportable, InitiatedAt: time.Now().UTC(),
		DeviceID: deviceID,
	}
	instantTopups.Put(topup, in.IdempotencyKey)
	d.registerDevice(r.Context(), tenant, in.MemberID, deviceID)
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc",
		Action: "contribution.instant.initiated", EntityType: "instant_topup", EntityID: ref,
		After: map[string]any{
			"member_id": in.MemberID, "rail": in.Rail, "amount_kobo": int64(in.AmountKobo),
			"efcc_reportable": efccReportable, "idempotency_key": in.IdempotencyKey != "",
			// Only the capture fact is audited, never the raw id (opaque
			// client token; keep the audit surface PII-free).
			"device_captured": deviceID != "",
		}})
	writeInstant(w, http.StatusCreated, topup, resp, false)
}

// writeInstant renders the contract response: {reference, rail,
// authorization_url | ussd_code | nip_instruction, status,
// efcc_reportable}. The rail instruction is replayed from the first call
// for idempotent replays (reference echo only — the member re-derives the
// same instruction from the same reference).
func writeInstant(w http.ResponseWriter, status int, t contribution.InstantTopup, resp vendors.RailResponse, duplicate bool) {
	out := map[string]any{
		"reference":       t.Reference,
		"rail":            t.Rail,
		"status":          t.Status,
		"efcc_reportable": t.EFCCReportable,
		"amount_kobo":     t.Amount,
		"settlement_note": "PENDING: settlement confirms via the signed instant-rail webhook (POST /api/v1/webhooks/instant-rails, HMAC-verified) or the existing recon/settlement fallback when the custodian confirms the rail reference.",
	}
	if resp.AuthorizationURL != "" {
		out["authorization_url"] = resp.AuthorizationURL
	}
	if resp.USSDCode != "" {
		out["ussd_code"] = resp.USSDCode
	}
	if resp.NIP != nil {
		out["nip_instruction"] = resp.NIP
	}
	if duplicate {
		out["duplicate"] = true
	}
	httpsrv.WriteJSON(w, status, out)
}

// railEnvHint names the env vars that configure a rail (for the 503 hint).
func railEnvHint(rail string) string {
	switch rail {
	case vendors.RailPaystack:
		return "PAYSTACK_SECRET_KEY"
	case vendors.RailOPay:
		return "OPAY_MERCHANT_ID/OPAY_SECRET_KEY"
	case vendors.RailNIP:
		return "NIP_ACCOUNT_NUMBER/NIP_BANK_CODE"
	}
	return ""
}
