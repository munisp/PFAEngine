package esign

// OTP delivery seams (Wave 13 Track A).
//
// MockOTPSender is the DEV-ONLY default: it "delivers" codes by retaining
// them in memory (mirroring notify.MockSender's logging behaviour) so
// local flows and tests can complete a signing round trip without a
// gateway. It must never back a strict deployment — the member-svc wiring
// only selects it under AUTH_DEV_MODE and fails closed otherwise.
//
// NotifyOTPSender is the production adapter over the templated notify
// service (Wave-10 d.notify, INT-07): the code travels as a rendered SMS
// template through whatever channel sender the service was built with
// (Termii when TERMII_API_KEY is set, the logging mock otherwise) and the
// delivery id becomes the session's otp_ref — the OTP log the circular's
// audit-trail clause requires.

import (
	"context"
	"fmt"
	"sync"

	"github.com/munisp/pfaengine/internal/notify"
)

// OTPDelivery is one mock delivery record. Code is retained deliberately:
// the mock is the dev-mode outbox — there is no other way to complete a
// signing round trip without a gateway. Never wire it in production.
type OTPDelivery struct {
	TenantID  string `json:"tenant_id"`
	SessionID string `json:"session_id"`
	SubjectID string `json:"subject_id"`
	Code      string `json:"code"`
	Ref       string `json:"ref"`
}

// MockOTPSender is the dev-only in-memory OTPSender.
type MockOTPSender struct {
	mu        sync.Mutex
	Delivered []OTPDelivery
	Fail      bool // simulate a gateway outage (fail-closed path tests)
}

// Compile-time contract check.
var _ OTPSender = (*MockOTPSender)(nil)

// SendOTP records the delivery and returns the synthetic reference.
func (m *MockOTPSender) SendOTP(_ context.Context, tenantID string, s Session, code string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail {
		return "", fmt.Errorf("esign: mock otp gateway error")
	}
	ref := fmt.Sprintf("mock-otp-%d", len(m.Delivered)+1)
	m.Delivered = append(m.Delivered, OTPDelivery{
		TenantID: tenantID, SessionID: s.ID, SubjectID: s.SubjectID, Code: code, Ref: ref,
	})
	return ref, nil
}

// OTPFor returns the code the mock "delivered" for a session (dev/test
// round-trip helper; a real deployment delivers out of band).
func (m *MockOTPSender) OTPFor(sessionID string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.Delivered {
		if d.SessionID == sessionID {
			return d.Code, true
		}
	}
	return "", false
}

// OTPTemplateID is the notify template the signing code renders through.
const OTPTemplateID = "esign_otp"

// otpTemplate is the SMS template registered on first use. Registration is
// an idempotent upsert keyed by template id (notify.Service.RegisterTemplate).
var otpTemplate = notify.Template{
	ID:      OTPTemplateID,
	Channel: notify.SMS,
	Name:    "esign_otp",
	Body:    "Your PFAEngine signing code is {{code}} (session {{session}}). It expires in 10 minutes. Never share it.",
	Version: 1,
}

// NotifyOTPSender delivers signing codes through the templated notify
// service. The Wave 19 engine-resolved Session.Destination (explicit
// phone, or the member's current number from prefs — fail-closed when
// unresolvable) is the preferred target; ResolveTo remains as the
// optional legacy mapping of the session subject (member id) to a
// channel address, and the subject id is the last-resort destination for
// unwired dev flows.
type NotifyOTPSender struct {
	Svc       *notify.Service
	ResolveTo func(tenantID, subjectID string) string
}

// Compile-time contract check.
var _ OTPSender = NotifyOTPSender{}

// SendOTP renders the OTP template and dispatches it; the notify delivery
// id becomes the otp_ref.
func (n NotifyOTPSender) SendOTP(_ context.Context, tenantID string, s Session, code string) (string, error) {
	if n.Svc == nil {
		return "", fmt.Errorf("esign: notify service not configured")
	}
	to := s.Destination // Wave 19: engine-resolved phone (explicit | prefs)
	if to == "" {
		to = s.SubjectID
		if n.ResolveTo != nil {
			if resolved := n.ResolveTo(tenantID, s.SubjectID); resolved != "" {
				to = resolved
			}
		}
	}
	n.Svc.RegisterTemplate(otpTemplate)
	rec, err := n.Svc.Send(tenantID, OTPTemplateID, to, map[string]string{
		"code": code, "session": s.ID,
	})
	if err != nil {
		return "", err
	}
	return rec.DeliveryID, nil
}
