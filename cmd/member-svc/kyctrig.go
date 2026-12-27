package main

// kyctrig.go — Wave 30 (Track B): platform-wide KYC/KYB event-trigger
// framework (internal/kyctrig, docs/KYC-EVENTS.md). Business events
// automatically open the right verification workflow:
//
//	member.registered      (createMember direct hook) → basic eKYC session
//	member.device.changed  (registerDevice first-seen) → device_review flag/case
//	member.reactivated     (retiree liveness completed from GRACE/SUSPENDED) → refresh eKYC
//	employment.changed     (member registry AddEmployment) → verification refresh case
//	employer.registered    (employer-portal direct hook, its own engine) → KYB review
//	document.expiring      (daily sweep) → refresh eKYC
//	kyb.rescreen.required  (daily sweep) → AML re-screen deltas → case + flag
//
// Triggers are durable (snapshot kind kyctrig.trigger) and idempotent by
// event dedup key. The ops queue is staff-gated; the member status view
// is member self-service (staff or OwnsRSA, same as autopay plans).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/kyctrig"
)

// --- direct hooks (fanout doesn't reach these emit points) -----------------

// triggerMemberRegistered fires member.registered: open a basic eKYC
// session for the new member when none is active. Best-effort — the
// trigger engine records failures visibly on the trigger; a trigger
// failure never fails onboarding.
func (d *deps) triggerMemberRegistered(tenant, memberID string) {
	if d.kyctrig == nil || memberID == "" {
		return
	}
	if _, err := d.kyctrig.Process(kyctrig.Event{
		Type: kyctrig.EventMemberRegistered, TenantID: tenant,
		SubjectKind: "MEMBER", SubjectID: memberID,
	}); err != nil {
		log.Printf("member-svc: kyctrig member.registered %s: %v", memberID, err)
	}
}

// triggerDeviceChanged fires member.device.changed on a NEW device
// first-seen for the member. Privacy stance (Wave 27): only the sha256
// hash of the opaque device id and the capture facts leave this process —
// never the raw id.
func (d *deps) triggerDeviceChanged(tenant, memberID, deviceID string, deviceCount int) {
	if d.kyctrig == nil || memberID == "" || deviceID == "" {
		return
	}
	h := sha256.Sum256([]byte(deviceID))
	if _, err := d.kyctrig.Process(kyctrig.Event{
		Type: kyctrig.EventMemberDeviceChanged, TenantID: tenant,
		SubjectKind: "MEMBER", SubjectID: memberID,
		Dedup:  hex.EncodeToString(h[:8]),
		Detail: "new device first-seen for member",
		Meta: map[string]string{
			"device_hash":     hex.EncodeToString(h[:8]),
			"device_count":    strconv.Itoa(deviceCount),
			"device_captured": "true",
		},
	}); err != nil {
		log.Printf("member-svc: kyctrig member.device.changed %s: %v", memberID, err)
	}
}

// --- bus bridge (events that already flow on the fanout) -------------------

// kyctrigBridgeTopics is the single source of truth for the topics the
// Wave-30 trigger bridge consumes; the in-process and Kafka subscription
// paths iterate the same combined list (see onboarding.go) so they can
// never drift apart.
var kyctrigBridgeTopics = []string{
	events.TopicLivenessCompleted,
	events.TopicEmploymentChanged,
	events.TopicKYCVerified,
}

// kyctrigBridgeHandler maps a bridge topic to its trigger handler.
func (d *deps) kyctrigBridgeHandler(topic string) (func(events.Envelope), bool) {
	switch topic {
	case events.TopicLivenessCompleted:
		return d.onLivenessCompleted, true
	case events.TopicEmploymentChanged:
		return d.onEmploymentChanged, true
	case events.TopicKYCVerified:
		return d.onKYCVerifiedTrig, true
	}
	return nil, false
}

// onLivenessCompleted turns a dormant→active reactivation (retiree
// liveness completed from GRACE or SUSPENDED) into a re-verification
// trigger. The retiree register keyed the event by RSA; resolve the
// member (person) through the registry — unknown RSA = skip (never
// fabricate a trigger for an unresolvable subject).
func (d *deps) onLivenessCompleted(env events.Envelope) {
	if d.kyctrig == nil {
		return
	}
	var p struct {
		RSAID       string `json:"rsa_id"`
		PriorStatus string `json:"prior_status"`
	}
	if err := json.Unmarshal(env.Payload, &p); err != nil || p.RSAID == "" {
		return
	}
	if p.PriorStatus != "GRACE" && p.PriorStatus != "SUSPENDED" {
		return // routine renewal, not a reactivation
	}
	rsa, ok := d.members.GetRSA(p.RSAID)
	if !ok {
		return
	}
	if _, err := d.kyctrig.Process(kyctrig.Event{
		Type: kyctrig.EventMemberReactivated, TenantID: env.TenantID,
		SubjectKind: "MEMBER", SubjectID: rsa.PersonID,
		Dedup:  p.RSAID,
		Detail: "retiree reactivated from " + p.PriorStatus + " (liveness completed)",
		Meta:   map[string]string{"rsa_id": p.RSAID, "prior_status": p.PriorStatus},
	}); err != nil {
		log.Printf("member-svc: kyctrig member.reactivated %s: %v", rsa.PersonID, err)
	}
}

// onEmploymentChanged refreshes the employment-verification flag when an
// RSA's employment history gains a record.
func (d *deps) onEmploymentChanged(env events.Envelope) {
	if d.kyctrig == nil {
		return
	}
	var p struct {
		PersonID     string `json:"person_id"`
		EmployerID   string `json:"employer_id"`
		EmploymentID string `json:"employment_id"`
	}
	if err := json.Unmarshal(env.Payload, &p); err != nil || p.PersonID == "" {
		return
	}
	if _, err := d.kyctrig.Process(kyctrig.Event{
		Type: kyctrig.EventEmploymentChanged, TenantID: env.TenantID,
		SubjectKind: "MEMBER", SubjectID: p.PersonID,
		Dedup:  p.EmploymentID,
		Detail: "employment changed to " + p.EmployerID,
		Meta:   map[string]string{"employer_id": p.EmployerID, "employment_id": p.EmploymentID},
	}); err != nil {
		log.Printf("member-svc: kyctrig employment.changed %s: %v", p.PersonID, err)
	}
}

// onKYCVerifiedTrig drains the trigger queue: a completed verification
// resolves the member's open eKYC-session triggers.
func (d *deps) onKYCVerifiedTrig(env events.Envelope) {
	if d.kyctrig == nil {
		return
	}
	var p struct {
		MemberID string `json:"member_id"`
	}
	if err := json.Unmarshal(env.Payload, &p); err != nil || p.MemberID == "" {
		return
	}
	d.kyctrig.ResolveMemberVerification(env.TenantID, p.MemberID, "kyctrig")
}

// --- member + staff API surface ----------------------------------------------

// verificationStatus handles GET /api/v1/members/{id}/verification/status —
// the consolidated verification view: eKYC session state, KYB business
// states for businesses the member's employment ties them to, pending
// triggers, and the liveness-pairing requirements summary. Member
// self-service (staff or OwnsRSA, same gate as autopay plans).
func (d *deps) verificationStatus(w http.ResponseWriter, r *http.Request) {
	memberID := r.PathValue("id")
	if cl := authn.ClaimsOf(r); cl != nil && !cl.HasStaffRole() {
		if !cl.OwnsRSA(memberID) {
			httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
				errors.New("members may only view their own verification status"))
			return
		}
	}
	if _, ok := d.members.Person(memberID); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	out := map[string]any{"member_id": memberID}

	// eKYC sessions for the member.
	if d.kyctrig != nil {
		sessions := []map[string]any{}
		var active string
		if d.ekyc != nil {
			for _, s := range d.ekyc.List(tenant, "") {
				if s.MemberID != memberID {
					continue
				}
				sessions = append(sessions, map[string]any{
					"id": s.ID, "state": s.State, "decision": s.Decision,
					"risk_score": s.RiskScore, "risk_flags": s.RiskFlags,
					"created_at": s.CreatedAt, "case_id": s.CaseID,
				})
			}
			if a, ok := d.ekyc.ActiveForMember(tenant, memberID); ok {
				active = a.ID
			}
		}
		out["ekyc"] = map[string]any{"sessions": sessions, "active_session_id": active}

		// Pending triggers for the member (open + acked).
		open := d.kyctrig.List(tenant, kyctrig.StateOpen, memberID)
		acked := d.kyctrig.List(tenant, kyctrig.StateAcked, memberID)
		if open == nil {
			open = []kyctrig.Trigger{}
		}
		if acked == nil {
			acked = []kyctrig.Trigger{}
		}
		out["triggers"] = map[string]any{
			"open": open, "acked": acked,
			"re_verification_due": len(open)+len(acked) > 0,
		}
	}

	// KYB business states for businesses the member's current employment
	// ties them to (employers of the member's RSA).
	businesses := []map[string]any{}
	if d.kyb != nil {
		employers := map[string]bool{}
		if rsa, ok := d.members.RSAByPerson(memberID); ok {
			for _, emp := range rsa.Employment {
				if emp.To == "" { // current employment
					employers[emp.EmployerID] = true
				}
			}
		}
		for _, b := range d.kyb.List(tenant, "") {
			if !employers[b.EmployerID] {
				continue
			}
			businesses = append(businesses, map[string]any{
				"id": b.ID, "employer_id": b.EmployerID, "name": b.Name,
				"status": b.Status, "case_id": b.CaseID,
			})
		}
	}
	out["kyb"] = map[string]any{"businesses": businesses}

	// Liveness pairing requirements summary (fail-closed surfaces the
	// unconfigured state honestly — see liveness.go).
	out["liveness"] = map[string]any{
		"pairing_required_above_kobo": d.livenessPairingThresholdKobo(),
		"pairing_configured":          d.livenessPairingConfigured(),
	}
	httpsrv.WriteJSON(w, http.StatusOK, out)
}

// opsTriggersList handles GET /api/v1/ops/verification/triggers — the
// staff trigger queue, paginated, filterable by state and subject.
func (d *deps) opsTriggersList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	if d.kyctrig == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "KYCTRIG_UNCONFIGURED",
			errors.New("kyctrig engine not configured"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	q := r.URL.Query()
	all := d.kyctrig.List(tenant, q.Get("state"), q.Get("subject"))
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	size, _ := strconv.Atoi(q.Get("page_size"))
	if size < 1 || size > 200 {
		size = 50
	}
	start := (page - 1) * size
	if start > len(all) {
		start = len(all)
	}
	end := start + size
	if end > len(all) {
		end = len(all)
	}
	pageItems := all[start:end]
	if pageItems == nil {
		pageItems = []kyctrig.Trigger{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"triggers": pageItems, "page": page, "page_size": size, "total": len(all),
	})
}

// opsTriggerAck handles POST /api/v1/ops/verification/triggers/{id}/ack —
// staff acknowledgement of an open trigger (dual-control not required;
// the action is a queue-triage marker, not a verification decision). The
// ack is audited in the WORM chain.
func (d *deps) opsTriggerAck(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	if d.kyctrig == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "KYCTRIG_UNCONFIGURED",
			errors.New("kyctrig engine not configured"))
		return
	}
	var in struct {
		Note string `json:"note"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	tr, err := d.kyctrig.Ack(tenant, r.PathValue("id"), actorOf(r), in.Note)
	if err != nil {
		status := http.StatusNotFound
		code := "NOT_FOUND"
		if errors.Is(err, kyctrig.ErrBadTransition) {
			status, code = http.StatusConflict, "BAD_TRANSITION"
		}
		httpsrv.WriteError(w, status, code, err)
		return
	}
	d.audit.Append(audit.Record{
		TenantID: tenant, Actor: actorOf(r), Action: "verification.trigger.acked",
		EntityType: "kyctrig_trigger", EntityID: tr.ID,
		After: map[string]any{"event": tr.Event, "action": tr.Action, "subject_id": tr.SubjectID},
	})
	httpsrv.WriteJSON(w, http.StatusOK, tr)
}

// --- scheduled sweeps (cmd/scheduler calls these staff job routes) --------

// jobVerificationDocExpiry handles POST /api/v1/jobs/verification-doc-expiry —
// the daily document-expiry sweep: eKYC sessions whose identity document
// has lapsed open re-verification triggers (level=refresh). Idempotent
// per (member, session, expiry date) — see internal/kyctrig.
func (d *deps) jobVerificationDocExpiry(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	if d.kyctrig == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "KYCTRIG_UNCONFIGURED",
			errors.New("kyctrig engine not configured"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	res := d.kyctrig.RunDocumentExpirySweep(tenant)
	d.writeJob(w, tenant, "verification-doc-expiry", started, res)
}

// jobKYBRescreen handles POST /api/v1/jobs/kyb-rescreen — the daily KYB
// re-screen sweep: re-runs AML screening over every registered director
// and UBO; changed verdicts flag the business (fail-closed REJECTED),
// open an AML_ALERT case + trigger and emit aml.screening.flagged.
// Unchanged verdicts are a strict no-op.
func (d *deps) jobKYBRescreen(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	if d.kyctrig == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "KYCTRIG_UNCONFIGURED",
			errors.New("kyctrig engine not configured"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()
	res := d.kyctrig.RunKYBRescreenSweep(tenant)
	d.writeJob(w, tenant, "kyb-rescreen", started, res)
}
