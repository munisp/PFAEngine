package main

// Wave 10 (Track B) routes:
//
//   - CSSA (Centralised Shared Services Arrangement) policy surface on top
//     of the regfile engine (internal/regfile/cssa.go): staff register
//     board-approved intra-group shared-services policies, list them, and
//     record the annual board review. The registry has no maker-checker
//     state, so review follows the same single-staff convention as the
//     sibling regfile filing routes (no dual control in the domain type).
//   - Wave-8 leftover: the I-Am-Alive 2026 >=30-day pre-exercise awareness
//     campaign (internal/retiree/liveness26.go) never had an HTTP route;
//     this wires it, staff-gated, preserving the engine's fail-closed
//     <30-day lead-time rejection.
//
// Auth: every route here is staff-gated on the verified claims
// (requireStaff); the legacy X-Actor-Role header is honoured only via the
// AUTH_DEV_MODE bridge.

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/regfile"
	"github.com/munisp/pfaengine/internal/retiree"
	"github.com/munisp/pfaengine/internal/vendors"
)

var errNotifyUnconfigured = errors.New("notify service not configured (awareness campaign cannot dispatch)")

// notifyServiceFromEnv builds the templated-notification service the
// awareness campaign dispatches through (FR-503 / INT-07), mirroring
// cmd/notification: Termii when TERMII_API_KEY is configured, the logging
// mock sender otherwise; the Meta WhatsApp Cloud API adapter is wired as
// the WHATSAPP-channel sender when its credentials are present.
func notifyServiceFromEnv() *notify.Service {
	var sender notify.Sender = &notify.MockSender{}
	if k := httpsrv.Getenv("TERMII_API_KEY", ""); k != "" { // INT-07
		sender = &vendors.Termii{
			APIKey: k, SenderID: httpsrv.Getenv("TERMII_SENDER_ID", "PFAEngine"),
			BaseURL: httpsrv.Getenv("TERMII_BASE_URL", "https://v3.api.termii.com"),
		}
	}
	svc := notify.NewService(sender)
	if id, tok := httpsrv.Getenv("WHATSAPP_PHONE_NUMBER_ID", ""), httpsrv.Getenv("WHATSAPP_ACCESS_TOKEN", ""); id != "" && tok != "" {
		wa := &vendors.Client{
			PhoneNumberID: id, AccessToken: tok,
			BaseURL: httpsrv.Getenv("WHATSAPP_BASE_URL", "https://graph.facebook.com/v21.0"),
		}
		svc.SendWhatsApp = func(ctx context.Context, to, template string, params []string) error {
			_, err := wa.SendTemplate(ctx, to, template, "en", params)
			return err
		}
	}
	return svc
}

// cssaRegister handles POST /api/v1/regfile/cssa — register one
// board-approved CSSA policy (Sep-2025 shared-services circular). The
// annual board-review obligation is scheduled as an ordinary regfile
// filing (CSSA_POLICY_REVIEW). Staff-gated.
func (d *deps) cssaRegister(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		Category        string    `json:"category"`
		Counterparty    string    `json:"counterparty"`
		BoardApprovedAt time.Time `json:"board_approved_at"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.BoardApprovedAt.IsZero() {
		in.BoardApprovedAt = time.Now().UTC()
	}
	tenant := httpsrv.TenantOf(r)
	p, f, err := d.regfile.RegisterCSSA(tenant, regfile.CSSACategory(in.Category), in.Counterparty, in.BoardApprovedAt)
	if err != nil {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "CSSA_REJECTED", err)
		return
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{
			TenantID: tenant, Actor: actorOf(r), Action: "cssa.policy_registered",
			EntityType: "cssa_policy", EntityID: p.ID,
			After: map[string]any{"policy": p, "review_filing": f},
		})
	}
	httpsrv.WriteJSON(w, 201, map[string]any{"policy": p, "review_filing": f})
}

// cssaList handles GET /api/v1/regfile/cssa — list the tenant's CSSA
// policies in stable ID order. Filters: category (exact, uppercase) and
// overdue=true (annual review past due as of now — the same set the
// cssa-breaches job alarms on).
func (d *deps) cssaList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	category := regfile.CSSACategory(r.URL.Query().Get("category"))
	overdueOnly := r.URL.Query().Get("overdue") == "true"
	now := time.Now().UTC()
	out := []regfile.CSSAPolicy{}
	for _, p := range d.regfile.CSSAPolicies(tenant) {
		if category != "" && p.Category != category {
			continue
		}
		if overdueOnly && !now.After(p.ReviewDue()) {
			continue
		}
		out = append(out, p)
	}
	httpsrv.WriteJSON(w, 200, map[string]any{"policies": out})
}

// cssaReview handles POST /api/v1/regfile/cssa/{id}/review — record the
// annual board review of a CSSA policy: closes any open review filing,
// advances LastReviewAt, and schedules the next annual deadline. The
// domain type carries no maker-checker state, so this follows the
// single-staff convention of the sibling regfile filing routes.
func (d *deps) cssaReview(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		ReviewedAt time.Time `json:"reviewed_at"`
	}
	if r.ContentLength > 0 {
		if err := decode(r, &in); err != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
			return
		}
	}
	if in.ReviewedAt.IsZero() {
		in.ReviewedAt = time.Now().UTC()
	}
	tenant := httpsrv.TenantOf(r)
	p, f, err := d.regfile.RecordCSSAReview(tenant, r.PathValue("id"), in.ReviewedAt)
	if err != nil {
		if errors.Is(err, regfile.ErrNoCSSAPolicy) {
			httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
			return
		}
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "CSSA_REJECTED", err)
		return
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{
			TenantID: tenant, Actor: actorOf(r), Action: "cssa.policy_reviewed",
			EntityType: "cssa_policy", EntityID: p.ID,
			After: map[string]any{"policy": p, "next_review_filing": f},
		})
	}
	httpsrv.WriteJSON(w, 200, map[string]any{"policy": p, "next_review_filing": f})
}

// retireeAwarenessCampaign handles
// POST /api/v1/tenants/{tenant}/retirees/awareness-campaign — the I-Am-Alive
// 2026 circular's mandatory >=30-day pre-exercise awareness campaign
// (Wave-8 engine, wired here). Staff-gated; the path tenant must match the
// X-Tenant-ID tenant (fail-closed on mismatch). The engine's fail-closed
// <30-day lead-time rejection (retiree.ErrCampaignLeadTime) maps to 422;
// an unconfigured notify service fails closed with 503.
func (d *deps) retireeAwarenessCampaign(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	if pt := r.PathValue("tenant"); pt != tenant {
		httpsrv.WriteError(w, http.StatusForbidden, "TENANT_MISMATCH",
			errors.New("path tenant does not match the X-Tenant-ID tenant"))
		return
	}
	var in struct {
		ExerciseStart time.Time `json:"exercise_start"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.ExerciseStart.IsZero() {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("exercise_start is required"))
		return
	}
	if d.notify == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "NOTIFY_UNCONFIGURED", errNotifyUnconfigured)
		return
	}
	plan, err := d.retirees.GenerateAwarenessCampaign(tenant, in.ExerciseStart, time.Now().UTC(), d.notify)
	if err != nil {
		switch {
		case errors.Is(err, retiree.ErrCampaignLeadTime):
			httpsrv.WriteError(w, http.StatusUnprocessableEntity, "CAMPAIGN_LEAD_TIME", err)
		case errors.Is(err, retiree.ErrNotifyRequired):
			httpsrv.WriteError(w, http.StatusServiceUnavailable, "NOTIFY_UNCONFIGURED", err)
		default:
			httpsrv.WriteError(w, http.StatusBadGateway, "CAMPAIGN_DISPATCH_FAILED", err)
		}
		return
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{
			TenantID: tenant, Actor: actorOf(r), Action: "retiree.awareness_campaign",
			EntityType: "campaign_plan", EntityID: plan.ID, After: plan,
		})
	}
	httpsrv.WriteJSON(w, 201, map[string]any{"campaign": plan})
}
