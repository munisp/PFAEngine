package retiree

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/notify"
	"github.com/munisp/pfaengine/internal/persist/persisttest"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) // circular effective date

func setup2FA(r *Register, rsaID string, verifiedAt time.Time) {
	if !r.RegisterTwoFactor(rsaID, "2348012345678", "r@example.com", verifiedAt.Add(-time.Hour)) {
		panic("2fa registration failed")
	}
	if err := r.VerifyTwoFactor(rsaID, TwoFactorProof{PINVerified: true, PhoneVerified: true}, verifiedAt); err != nil {
		panic(err)
	}
}

// (a)+(b) Channel check-ins gated on exercise 2FA.
func TestCheckInRequiresTwoFactor(t *testing.T) {
	r := NewRegister()
	r.Enroll("t1", "rsa-1", money.NGN(250000), "bank-1", t0.AddDate(-1, 0, 0))

	// No 2FA registered: every channel refused.
	_, err := r.CheckIn("rsa-1", CheckInRequest{Channel: ChannelDigital}, t0)
	if !errors.Is(err, ErrTwoFactorRequired) {
		t.Fatalf("want ErrTwoFactorRequired, got %v", err)
	}
	// PIN only: second factor missing.
	r.RegisterTwoFactor("rsa-1", "2348012345678", "r@example.com", t0)
	if err := r.VerifyTwoFactor("rsa-1", TwoFactorProof{PINVerified: true}, t0); !errors.Is(err, ErrSecondFactor) {
		t.Fatalf("want ErrSecondFactor, got %v", err)
	}
	// Second factor without PIN.
	if err := r.VerifyTwoFactor("rsa-1", TwoFactorProof{PhoneVerified: true}, t0); !errors.Is(err, ErrPINNotVerified) {
		t.Fatalf("want ErrPINNotVerified, got %v", err)
	}
	// Both factors: accepted, evidence retained 5 years.
	if err := r.VerifyTwoFactor("rsa-1", TwoFactorProof{PINVerified: true, EmailVerified: true}, t0); err != nil {
		t.Fatalf("verify 2fa: %v", err)
	}
	ci, err := r.CheckIn("rsa-1", CheckInRequest{Channel: ChannelDigital}, t0)
	if err != nil {
		t.Fatalf("digital check-in: %v", err)
	}
	if !ci.RetainUntil.Equal(t0.AddDate(5, 0, 0)) {
		t.Fatalf("retention %s, want +5y", ci.RetainUntil)
	}
	rt, _ := r.Get("rsa-1")
	if rt.Status != "ACTIVE" || !rt.NextLivenessDue.Equal(t0.AddDate(1, 0, 0)) {
		t.Fatalf("check-in must reset the 12-month clock: %+v", rt)
	}
}

// (b) 2FA verified before the current exercise cycle is stale.
func TestCheckInStaleTwoFactorRejected(t *testing.T) {
	r := NewRegister()
	enrolled := t0.AddDate(-2, 0, 0)
	r.Enroll("t1", "rsa-1", money.NGN(250000), "bank-1", enrolled)
	setup2FA(r, "rsa-1", enrolled.AddDate(0, 1, 0)) // verified 23 months before t0
	_, err := r.CheckIn("rsa-1", CheckInRequest{Channel: ChannelDigital}, t0)
	if !errors.Is(err, ErrTwoFactorStale) {
		t.Fatalf("stale verification must be rejected, got %v", err)
	}
}

// (a) Channel-specific evidence metadata.
func TestCheckInChannelMetadata(t *testing.T) {
	r := NewRegister()
	r.Enroll("t1", "rsa-1", money.NGN(250000), "bank-1", t0.AddDate(-1, 0, 0))
	setup2FA(r, "rsa-1", t0)

	// Outreach without staff/verifier/location refused.
	if _, err := r.CheckIn("rsa-1", CheckInRequest{Channel: ChannelPhysicalOutreach, StaffID: "staff-1"}, t0); !errors.Is(err, ErrCheckInStaff) {
		t.Fatalf("outreach metadata required: %v", err)
	}
	ci, err := r.CheckIn("rsa-1", CheckInRequest{
		Channel: ChannelPhysicalOutreach, StaffID: "staff-1", VerifierID: "officer-7", Location: "lagos-surulere",
	}, t0)
	if err != nil || ci.Channel != ChannelPhysicalOutreach || ci.VerifierID != "officer-7" {
		t.Fatalf("outreach check-in: %+v err=%v", ci, err)
	}
	// Centre without centre/verifier refused.
	if _, err := r.CheckIn("rsa-1", CheckInRequest{Channel: ChannelCentre, CentreID: "ctr-3"}, t0); !errors.Is(err, ErrCheckInCentre) {
		t.Fatalf("centre metadata required: %v", err)
	}
	ci2, err := r.CheckIn("rsa-1", CheckInRequest{Channel: ChannelCentre, CentreID: "ctr-3", VerifierID: "officer-9"}, t0)
	if err != nil || ci2.CentreID != "ctr-3" {
		t.Fatalf("centre check-in: %+v err=%v", ci2, err)
	}
	// Unknown channel refused.
	if _, err := r.CheckIn("rsa-1", CheckInRequest{Channel: "SMOKE_SIGNAL"}, t0); !errors.Is(err, ErrInvalidChannel) {
		t.Fatalf("invalid channel: %v", err)
	}
	if got := r.CheckIns("rsa-1"); len(got) != 2 {
		t.Fatalf("check-in evidence trail: %d", len(got))
	}
}

// (c) Awareness campaign: 30-day lead-time boundary + channel plan.
func TestAwarenessCampaignLeadTimeBoundary(t *testing.T) {
	r := NewRegister()
	svc := notify.NewService(&notify.MockSender{})
	exercise := t0.AddDate(0, 0, 40)
	// 29 days before exercise: refused.
	if _, err := r.GenerateAwarenessCampaign("t1", exercise, exercise.AddDate(0, 0, -29), svc); !errors.Is(err, ErrCampaignLeadTime) {
		t.Fatalf("29-day lead must fail: %v", err)
	}
	// Exactly 30 days: allowed (empty register still yields the channel plan).
	plan, err := r.GenerateAwarenessCampaign("t1", exercise, exercise.AddDate(0, 0, -30), svc)
	if err != nil {
		t.Fatalf("30-day lead must pass: %v", err)
	}
	if plan.RetireesTargeted != 0 || len(plan.Channels) != 5 {
		t.Fatalf("plan %+v", plan)
	}
	var radio, web bool
	for _, ch := range plan.Channels {
		if ch.Channel == "RADIO" && ch.Placeholder {
			radio = true
		}
		if ch.Channel == "WEB" && ch.Placeholder {
			web = true
		}
	}
	if !radio || !web {
		t.Fatalf("radio/web placeholders required: %+v", plan.Channels)
	}
}

func TestAwarenessCampaignDispatch(t *testing.T) {
	r := NewRegister()
	sender := &notify.MockSender{}
	svc := notify.NewService(sender)
	r.Enroll("t1", "rsa-1", money.NGN(250000), "bank-1", t0.AddDate(-1, 0, 0))
	r.Enroll("t1", "rsa-2", money.NGN(100000), "bank-2", t0.AddDate(-1, 0, 0)) // no 2FA -> not targeted
	setup2FA(r, "rsa-1", t0)

	exercise := t0.AddDate(0, 0, 35)
	plan, err := r.GenerateAwarenessCampaign("t1", exercise, t0, svc)
	if err != nil {
		t.Fatalf("campaign: %v", err)
	}
	if plan.RetireesTargeted != 1 {
		t.Fatalf("targeted %d, want 1", plan.RetireesTargeted)
	}
	// rsa-1 has phone + email: SMS + WhatsApp + EMAIL = 3 deliveries.
	var total int
	for _, ch := range plan.Channels {
		total += len(ch.Deliveries)
	}
	if total != 3 {
		t.Fatalf("deliveries %d, want 3 (sms+whatsapp+email): %+v", total, plan.Channels)
	}
	if trail := svc.AuditTrail("t1"); len(trail) != 3 {
		t.Fatalf("notify audit trail: %d", len(trail))
	}
	if got := r.Campaigns("t1"); len(got) != 1 || got[0].ID != plan.ID {
		t.Fatalf("campaign listing: %+v", got)
	}
	// Fail-closed on gateway errors.
	sender.Fail = true
	if _, err := r.GenerateAwarenessCampaign("t1", exercise, t0, svc); err == nil {
		t.Fatal("gateway failure must abort the campaign")
	}
	// Nil service refused.
	if _, err := r.GenerateAwarenessCampaign("t1", exercise, t0, nil); !errors.Is(err, ErrNotifyRequired) {
		t.Fatalf("nil notify service: %v", err)
	}
}

// Durability: check-ins and campaign artifacts survive a snapshot round-trip.
func TestLiveness26SnapshotRoundTrip(t *testing.T) {
	sink := persisttest.New()
	r := NewRegister()
	r.AttachSink(sink)
	r.Enroll("t1", "rsa-1", money.NGN(250000), "bank-1", t0.AddDate(-1, 0, 0))
	setup2FA(r, "rsa-1", t0)
	if _, err := r.CheckIn("rsa-1", CheckInRequest{Channel: ChannelCentre, CentreID: "ctr-3", VerifierID: "off-9"}, t0); err != nil {
		t.Fatal(err)
	}
	svc := notify.NewService(&notify.MockSender{})
	if _, err := r.GenerateAwarenessCampaign("t1", t0.AddDate(0, 0, 35), t0, svc); err != nil {
		t.Fatal(err)
	}

	r2 := NewRegister()
	snaps, err := sink.LoadSnapshots(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if err := r2.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	if got := r2.CheckIns("rsa-1"); len(got) != 1 || got[0].Channel != ChannelCentre {
		t.Fatalf("restored check-ins: %+v", got)
	}
	if got := r2.Campaigns("t1"); len(got) != 1 {
		t.Fatalf("restored campaigns: %+v", got)
	}
	rt, ok := r2.Get("rsa-1")
	if !ok || rt.TwoFactor == nil || rt.TwoFactor.VerifiedAt == nil {
		t.Fatalf("restored 2fa state: %+v", rt)
	}
	// IDs must not collide after restore.
	ci, err := r2.CheckIn("rsa-1", CheckInRequest{Channel: ChannelDigital}, t0)
	if err != nil || ci.ID == "chk-000001" {
		t.Fatalf("post-restore check-in ID collision: %+v err=%v", ci, err)
	}
}
