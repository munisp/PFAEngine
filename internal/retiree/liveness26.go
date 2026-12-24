// liveness26.go implements the PenCom "I Am Alive" circular (July 2026,
// effective 1 December 2026) gaps on top of the existing annual campaign /
// grace / suspension engine:
//
//	(a) Verification channels: DIGITAL remains, plus PHYSICAL_OUTREACH and
//	    CENTRE (designated-centre) check-ins recorded by staff with the
//	    verifier identity and location; evidence is retained for the
//	    existing 5-year rule (EvidenceRetentionYears).
//	(b) Two-factor registration for the exercise: the RSA PIN plus a
//	    linked phone/email second factor must be verified before a liveness
//	    submission is accepted (TwoFactor / CheckIn gate).
//	(c) Mandatory >= 30-day pre-exercise awareness campaign across
//	    SMS/email/WhatsApp plus radio/web placeholders, generated as a
//	    durable CampaignPlan artifact via internal/notify and snapshotted
//	    like every other engine record.
//
// Photo validation against PenCom's database rides on the
// liveness.PhotoValidator seam (internal/liveness/photovalidator.go); the
// PenCas adapter is supplied by the pencomrails track.
package retiree

import (
	"errors"
	"fmt"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/persist"
)

// Channel is the verification mode of a liveness submission (I-Am-Alive
// circular 2026).
type Channel string

const (
	ChannelDigital          Channel = "DIGITAL"           // app liveness challenge
	ChannelPhysicalOutreach Channel = "PHYSICAL_OUTREACH" // staff outreach visit
	ChannelCentre           Channel = "CENTRE"            // designated-centre check-in
)

// ValidChannel reports whether ch is a recognised verification channel.
func ValidChannel(ch Channel) bool {
	switch ch {
	case ChannelDigital, ChannelPhysicalOutreach, ChannelCentre:
		return true
	}
	return false
}

var (
	ErrInvalidChannel    = errors.New("retiree: unknown liveness verification channel")
	ErrTwoFactorRequired = errors.New("retiree: two-factor registration required before the liveness exercise")
	ErrPINNotVerified    = errors.New("retiree: RSA PIN not verified for the exercise")
	ErrSecondFactor      = errors.New("retiree: linked phone/email second factor not verified")
	ErrTwoFactorStale    = errors.New("retiree: two-factor verification predates the current exercise cycle")
	ErrCheckInStaff      = errors.New("retiree: outreach check-in requires recording staff and verifier identity")
	ErrCheckInCentre     = errors.New("retiree: centre check-in requires a designated centre and verifier identity")
	ErrCampaignLeadTime  = errors.New("retiree: awareness campaign requires at least 30 days before the exercise")
	ErrNotifyRequired    = errors.New("retiree: awareness campaign requires a notify service")
)

// TwoFactor is the exercise 2FA registration: the RSA PIN (verified
// upstream by the member service) plus a linked phone and email second
// factor. VerifiedAt marks when both factors were last proven; it must
// fall inside the current exercise cycle for a submission to be accepted.
type TwoFactor struct {
	Phone        string     `json:"phone"`
	Email        string     `json:"email"`
	RegisteredAt time.Time  `json:"registered_at"`
	VerifiedAt   *time.Time `json:"verified_at,omitempty"`
}

// TwoFactorProof is the evidence that both factors were checked during the
// exercise: the RSA PIN (PINVerified) and at least one linked second factor
// (phone or email OTP / confirmation).
type TwoFactorProof struct {
	PINVerified   bool `json:"pin_verified"`
	PhoneVerified bool `json:"phone_verified"`
	EmailVerified bool `json:"email_verified"`
}

// RegisterTwoFactor links the phone/email second factor to the retiree's
// RSA for the liveness exercise. Re-registration replaces the contact
// details and resets verification.
func (r *Register) RegisterTwoFactor(rsaID, phone, email string, at time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt, ok := r.retirees[rsaID]
	if !ok {
		return false
	}
	if phone == "" && email == "" {
		return false
	}
	rt.TwoFactor = &TwoFactor{Phone: phone, Email: email, RegisteredAt: at}
	persist.Save(r.sink, kindRetiree, rt.TenantID, rsaID, *rt)
	return true
}

// VerifyTwoFactor records that both factors were proven for the exercise:
// the RSA PIN and at least one linked second factor (phone or email). The
// retiree must have registered first.
func (r *Register) VerifyTwoFactor(rsaID string, proof TwoFactorProof, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt, ok := r.retirees[rsaID]
	if !ok {
		return fmt.Errorf("retiree: %s not found", rsaID)
	}
	if rt.TwoFactor == nil {
		return ErrTwoFactorRequired
	}
	if !proof.PINVerified {
		return ErrPINNotVerified
	}
	if !proof.PhoneVerified && !proof.EmailVerified {
		return ErrSecondFactor
	}
	// Only mark a factor verified when it was actually proven and is the
	// linked contact.
	if proof.PhoneVerified && rt.TwoFactor.Phone == "" {
		return ErrSecondFactor
	}
	if proof.EmailVerified && rt.TwoFactor.Email == "" {
		return ErrSecondFactor
	}
	rt.TwoFactor.VerifiedAt = &at
	persist.Save(r.sink, kindRetiree, rt.TenantID, rsaID, *rt)
	return nil
}

// twoFactorOK reports whether the retiree's 2FA verification is usable for
// a submission at `at`: verified, and verified inside the current exercise
// window — the 12 months preceding the submission, matching the annual
// exercise cycle (a verification older than 12 months is stale and must be
// redone for the new exercise).
func (rt *Retiree) twoFactorOK(at time.Time) error {
	if rt.TwoFactor == nil {
		return ErrTwoFactorRequired
	}
	if rt.TwoFactor.VerifiedAt == nil {
		return ErrSecondFactor
	}
	windowStart := at.AddDate(-1, 0, 0)
	if rt.TwoFactor.VerifiedAt.Before(windowStart) || rt.TwoFactor.VerifiedAt.After(at) {
		return ErrTwoFactorStale
	}
	return nil
}

// CheckInRequest carries the verification metadata for one liveness
// submission under the 2026 circular.
type CheckInRequest struct {
	Channel    Channel `json:"channel"`
	StaffID    string  `json:"staff_id,omitempty"`    // recording staff (outreach)
	CentreID   string  `json:"centre_id,omitempty"`   // designated centre (CENTRE)
	VerifierID string  `json:"verifier_id,omitempty"` // verifying officer / device
	Location   string  `json:"location,omitempty"`    // outreach location
}

// CheckIn is the durable evidence record for one liveness submission. It
// is retained for EvidenceRetentionYears (5) like every other liveness
// evidence artifact, and persisted via the retiree snapshot pattern.
type CheckIn struct {
	ID          string    `json:"id"`
	RSAID       string    `json:"rsa_id"`
	TenantID    string    `json:"tenant_id"`
	Channel     Channel   `json:"channel"`
	StaffID     string    `json:"staff_id,omitempty"`
	CentreID    string    `json:"centre_id,omitempty"`
	VerifierID  string    `json:"verifier_id,omitempty"`
	Location    string    `json:"location,omitempty"`
	At          time.Time `json:"at"`
	RetainUntil time.Time `json:"retain_until"`
}

// CheckIn records a liveness submission under the 2026 circular. It gates
// on the exercise 2FA (registered + verified inside the current cycle),
// validates channel-specific evidence metadata, resets the 12-month
// liveness clock, retains the evidence for 5 years, and emits
// retiree.liveness.completed with the channel.
//
// DIGITAL submissions must additionally have passed the active-liveness
// challenge (internal/liveness) and, once the PenCas adapter lands, photo
// validation via liveness.PhotoValidator BEFORE calling CheckIn; CheckIn
// is the system-of-record step.
func (r *Register) CheckIn(rsaID string, req CheckInRequest, at time.Time) (CheckIn, error) {
	if !ValidChannel(req.Channel) {
		return CheckIn{}, ErrInvalidChannel
	}
	switch req.Channel {
	case ChannelPhysicalOutreach:
		if req.StaffID == "" || req.VerifierID == "" || req.Location == "" {
			return CheckIn{}, ErrCheckInStaff
		}
	case ChannelCentre:
		if req.CentreID == "" || req.VerifierID == "" {
			return CheckIn{}, ErrCheckInCentre
		}
	}
	r.mu.Lock()
	rt, ok := r.retirees[rsaID]
	if !ok {
		r.mu.Unlock()
		return CheckIn{}, fmt.Errorf("retiree: %s not found", rsaID)
	}
	if err := rt.twoFactorOK(at); err != nil {
		r.mu.Unlock()
		return CheckIn{}, err
	}
	rt.LastLivenessAt = at
	rt.NextLivenessDue = at.AddDate(1, 0, 0)
	rt.Status = "ACTIVE"
	rt.EvidenceRetainedUntil = at.AddDate(EvidenceRetentionYears, 0, 0)
	r.checkInSeq++
	ci := CheckIn{
		ID: fmt.Sprintf("chk-%06d", r.checkInSeq), RSAID: rsaID, TenantID: rt.TenantID,
		Channel: req.Channel, StaffID: req.StaffID, CentreID: req.CentreID,
		VerifierID: req.VerifierID, Location: req.Location,
		At: at, RetainUntil: rt.EvidenceRetainedUntil,
	}
	r.checkIns = append(r.checkIns, ci)
	tenantID := rt.TenantID
	persist.Save(r.sink, kindRetiree, tenantID, rsaID, *rt)
	persist.Save(r.sink, kindCheckIn, tenantID, ci.ID, ci)
	bus := r.bus
	r.mu.Unlock()
	if bus != nil {
		bus.Publish(events.New(events.TopicLivenessCompleted, tenantID, rsaID, "retiree", map[string]any{
			"rsa_id": rsaID, "status": "ACTIVE", "channel": string(req.Channel),
		}))
	}
	return ci, nil
}

// CheckIns lists the recorded check-ins for a retiree (evidence trail).
func (r *Register) CheckIns(rsaID string) []CheckIn {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []CheckIn
	for _, c := range r.checkIns {
		if c.RSAID == rsaID {
			out = append(out, c)
		}
	}
	return out
}

// ---------- (c) 30-day pre-exercise awareness campaign ----------

// AwarenessLeadDays is the circular's minimum pre-exercise awareness
// campaign lead time.
const AwarenessLeadDays = 30

// Awareness template IDs registered by the campaign generator. The
// WhatsApp template reuses the Meta-approved "liveness_reminder" name
// (Wave 7, cmd/notification); SMS/email are the PFA's awareness copy.
var awarenessTemplates = []notify.Template{
	{ID: "liveness-awareness-sms", Channel: notify.SMS, Name: "liveness_awareness_sms", Version: 1,
		Body: "PFA: the annual I-Am-Alive verification for RSA {{rsa_id}} starts {{exercise_start}}. Verify via the app, an outreach visit, or a designated centre."},
	{ID: "liveness-awareness-email", Channel: notify.Email, Name: "liveness_awareness_email", Version: 1,
		Body: "Dear retiree, the annual I-Am-Alive verification for RSA {{rsa_id}} starts {{exercise_start}}. You can verify digitally, at an outreach point, or at a designated centre."},
	{ID: "liveness-awareness-whatsapp", Channel: notify.WhatsApp, Name: "liveness_reminder", Version: 2,
		Body: "I-Am-Alive verification for RSA {{rsa_id}} starts {{exercise_start}}."},
}

// CampaignChannelPlan is one channel's plan inside a CampaignPlan.
type CampaignChannelPlan struct {
	Channel     string   `json:"channel"` // SMS | EMAIL | WHATSAPP | RADIO | WEB
	TemplateID  string   `json:"template_id,omitempty"`
	Placeholder bool     `json:"placeholder"` // RADIO/WEB: no notify channel yet
	Note        string   `json:"note,omitempty"`
	Deliveries  []string `json:"deliveries,omitempty"` // notify delivery record IDs
}

// CampaignPlan is the durable artifact of the mandatory >=30-day
// pre-exercise awareness campaign. It records what was sent (delivery
// record IDs from notify) and what was planned for the placeholder
// channels (radio jingles, web banners).
type CampaignPlan struct {
	ID               string                `json:"id"`
	TenantID         string                `json:"tenant_id"`
	ExerciseStart    time.Time             `json:"exercise_start"`
	CreatedAt        time.Time             `json:"created_at"`
	Channels         []CampaignChannelPlan `json:"channels"`
	RetireesTargeted int                   `json:"retirees_targeted"`
}

// GenerateAwarenessCampaign builds and dispatches the mandatory >=30-day
// pre-exercise awareness campaign (I-Am-Alive circular 2026): SMS, email
// and WhatsApp messages are sent via internal/notify to every retiree of
// the tenant with a registered second factor; radio and web are recorded
// as placeholder channels (jingle/banner copy is ops-managed outside
// notify). The plan is durable via the retiree snapshot pattern.
//
// It fails closed: exerciseStart must be at least AwarenessLeadDays (30)
// after `now`, and any notify delivery error aborts the campaign so an
// under-delivered awareness run can never be recorded as complete.
//
// ROUTE WIRING (lead): invoke from the scheduler's retiree-campaign job or
// a new authenticated route, e.g.
//
//	POST /api/v1/tenants/{tenant}/retirees/awareness-campaign
//	  body {"exercise_start":"2026-12-01"} →
//	  register.GenerateAwarenessCampaign(tenant, exerciseStart, now, notifySvc)
//
// cmd/member-svc is off-limits to this track; the engine method above is
// the only integration surface.
func (r *Register) GenerateAwarenessCampaign(tenantID string, exerciseStart, now time.Time, svc *notify.Service) (CampaignPlan, error) {
	if svc == nil {
		return CampaignPlan{}, ErrNotifyRequired
	}
	if exerciseStart.Before(now.AddDate(0, 0, AwarenessLeadDays)) {
		return CampaignPlan{}, fmt.Errorf("%w (start %s, generated %s)",
			ErrCampaignLeadTime, exerciseStart.Format("2006-01-02"), now.Format("2006-01-02"))
	}
	for _, t := range awarenessTemplates {
		svc.RegisterTemplate(t)
	}
	vars := func(rt Retiree) map[string]string {
		return map[string]string{
			"rsa_id":         rt.RSAID,
			"exercise_start": exerciseStart.Format("2006-01-02"),
		}
	}
	plan := CampaignPlan{TenantID: tenantID, ExerciseStart: exerciseStart, CreatedAt: now}
	sms := CampaignChannelPlan{Channel: string(notify.SMS), TemplateID: "liveness-awareness-sms"}
	email := CampaignChannelPlan{Channel: string(notify.Email), TemplateID: "liveness-awareness-email"}
	wa := CampaignChannelPlan{Channel: string(notify.WhatsApp), TemplateID: "liveness-awareness-whatsapp"}
	for _, rt := range r.List(tenantID) {
		if rt.TwoFactor == nil {
			continue // awareness targets retirees with a registered contact
		}
		plan.RetireesTargeted++
		if rt.TwoFactor.Phone != "" {
			rec, err := svc.Send(tenantID, sms.TemplateID, rt.TwoFactor.Phone, vars(rt))
			if err != nil {
				return CampaignPlan{}, fmt.Errorf("retiree: awareness sms to %s: %w", rt.RSAID, err)
			}
			sms.Deliveries = append(sms.Deliveries, rec.ID)
			rec, err = svc.Send(tenantID, wa.TemplateID, rt.TwoFactor.Phone, vars(rt))
			if err != nil {
				return CampaignPlan{}, fmt.Errorf("retiree: awareness whatsapp to %s: %w", rt.RSAID, err)
			}
			wa.Deliveries = append(wa.Deliveries, rec.ID)
		}
		if rt.TwoFactor.Email != "" {
			rec, err := svc.Send(tenantID, email.TemplateID, rt.TwoFactor.Email, vars(rt))
			if err != nil {
				return CampaignPlan{}, fmt.Errorf("retiree: awareness email to %s: %w", rt.RSAID, err)
			}
			email.Deliveries = append(email.Deliveries, rec.ID)
		}
	}
	plan.Channels = []CampaignChannelPlan{sms, email, wa,
		{Channel: "RADIO", Placeholder: true, Note: "radio jingle booked by ops; no notify channel"},
		{Channel: "WEB", Placeholder: true, Note: "web banner published on the member portal; no notify channel"},
	}
	r.mu.Lock()
	r.campaignSeq++
	plan.ID = fmt.Sprintf("camp-%06d", r.campaignSeq)
	r.campaigns = append(r.campaigns, plan)
	persist.Save(r.sink, kindCampaign, tenantID, plan.ID, plan)
	r.mu.Unlock()
	return plan, nil
}

// Campaigns lists the awareness-campaign artifacts for a tenant.
func (r *Register) Campaigns(tenantID string) []CampaignPlan {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []CampaignPlan
	for _, c := range r.campaigns {
		if c.TenantID == tenantID {
			out = append(out, c)
		}
	}
	return out
}
