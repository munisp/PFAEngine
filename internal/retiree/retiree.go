// Package retiree implements FR-403 / FR-108 / BR-02: retiree register,
// periodic pension payroll, and the "I Am Alive" annual liveness campaign
// with 12-month + 3-month grace scheduling and suspension workflow.
package retiree

import (
	"fmt"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

type Retiree struct {
	RSAID           string     `json:"rsa_id"`
	TenantID        string     `json:"tenant_id"`
	MonthlyPension  money.Kobo `json:"monthly_pension_kobo"`
	BankRef         string     `json:"bank_ref"`
	Status          string     `json:"status"` // ACTIVE | GRACE | SUSPENDED
	LastLivenessAt  time.Time  `json:"last_liveness_at"`
	NextLivenessDue time.Time  `json:"next_liveness_due"`
	// FR-513 (I-Am-Alive 2026): NOK notification target and liveness
	// evidence retention (recordings retained >= 5 years).
	NextOfKinID           string    `json:"next_of_kin_id,omitempty"`
	EvidenceRetainedUntil time.Time `json:"evidence_retained_until,omitempty"`
	// I-Am-Alive 2026: exercise two-factor registration (RSA PIN + linked
	// phone/email second factor); see liveness26.go.
	TwoFactor *TwoFactor `json:"two_factor,omitempty"`
}

// EvidenceRetentionYears is the minimum liveness-evidence retention (FR-513).
const EvidenceRetentionYears = 5

// NOKNotifyDue reports whether the next-of-kin notification is due: the
// retiree has passed the 12-month liveness due date plus the 3-month grace
// (the suspension trigger).
func (r Retiree) NOKNotifyDue(now time.Time) bool {
	return now.After(r.NextLivenessDue.AddDate(0, 3, 0))
}

type PayrollRun struct {
	ID        string     `json:"id"`
	TenantID  string     `json:"tenant_id"`
	Period    string     `json:"period"` // YYYY-MM
	Total     money.Kobo `json:"total_kobo"`
	Count     int        `json:"count"`
	CreatedAt time.Time  `json:"created_at"`
}

type Register struct {
	mu       sync.Mutex
	retirees map[string]*Retiree
	runs     []PayrollRun
	seq      int
	bus      events.Publisher // nil = no-op (SetBus)
	sink     persist.Sink     // nil = in-memory only (AttachSink)
	// I-Am-Alive 2026 (liveness26.go): channel check-in evidence and
	// awareness-campaign artifacts, durable via the snapshot pattern.
	checkIns    []CheckIn
	campaigns   []CampaignPlan
	checkInSeq  int
	campaignSeq int
}

func NewRegister() *Register { return &Register{retirees: map[string]*Retiree{}} }

// SetBus attaches the event backbone (nil-safe no-op). The liveness
// campaign emits retiree.suspended for every newly suspended retiree and
// retiree.liveness.due for every retiree entering the grace window;
// RecordLiveness emits retiree.liveness.completed. Envelopes carry RSA IDs
// and statuses only.
func (r *Register) SetBus(b events.Publisher) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bus = b
}

func (r *Register) Enroll(tenantID, rsaID string, monthly money.Kobo, bankRef string, verifiedAt time.Time) *Retiree {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt := &Retiree{
		RSAID: rsaID, TenantID: tenantID, MonthlyPension: monthly, BankRef: bankRef,
		Status: "ACTIVE", LastLivenessAt: verifiedAt,
		NextLivenessDue: verifiedAt.AddDate(1, 0, 0), // 12-month cycle (FR-108)
	}
	r.retirees[rsaID] = rt
	persist.Save(r.sink, kindRetiree, tenantID, rsaID, *rt)
	return rt
}

// RecordLiveness resets the 12-month clock on a successful check.
func (r *Register) RecordLiveness(rsaID string, at time.Time) bool {
	r.mu.Lock()
	rt, ok := r.retirees[rsaID]
	if !ok {
		r.mu.Unlock()
		return false
	}
	prior := rt.Status
	rt.LastLivenessAt = at
	rt.NextLivenessDue = at.AddDate(1, 0, 0)
	rt.Status = "ACTIVE"
	tenantID := rt.TenantID
	persist.Save(r.sink, kindRetiree, tenantID, rsaID, *rt)
	bus := r.bus
	r.mu.Unlock()
	if bus != nil {
		// prior_status lets the Wave-30 KYC trigger framework recognise a
		// dormant→active reactivation (GRACE/SUSPENDED → ACTIVE) and open
		// a re-verification trigger; payloads stay ID/status-only.
		bus.Publish(events.New(events.TopicLivenessCompleted, tenantID, rsaID, "retiree", map[string]any{
			"rsa_id": rsaID, "status": "ACTIVE", "prior_status": prior,
		}))
	}
	return true
}

// SetNextOfKin records the next-of-kin notification target (FR-513).
func (r *Register) SetNextOfKin(rsaID, nokID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt, ok := r.retirees[rsaID]
	if !ok {
		return false
	}
	rt.NextOfKinID = nokID
	persist.Save(r.sink, kindRetiree, rt.TenantID, rsaID, *rt)
	return true
}

// RecordLivenessEvidence records a successful liveness check and retains
// the evidence (recording) for 5 years (FR-513).
func (r *Register) RecordLivenessEvidence(rsaID string, at time.Time) bool {
	if !r.RecordLiveness(rsaID, at) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rt := r.retirees[rsaID]
	rt.EvidenceRetainedUntil = at.AddDate(EvidenceRetentionYears, 0, 0)
	persist.Save(r.sink, kindRetiree, rt.TenantID, rsaID, *rt)
	return true
}

// NOKNotifications returns the RSA IDs of suspended retirees whose
// next-of-kin must be notified (FR-513: 12-month + 3-month grace trigger).
func (r *Register) NOKNotifications(tenantID string, now time.Time) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, rt := range r.retirees {
		if rt.TenantID == tenantID && rt.NextOfKinID != "" && rt.NOKNotifyDue(now) {
			out = append(out, rt.RSAID)
		}
	}
	return out
}

// Campaign advances statuses: past due+3mo grace → SUSPENDED (FR-108).
// Returns (dueSoon, suspended) RSA IDs for notification and payroll gating.
func (r *Register) Campaign(tenantID string, now time.Time) (dueSoon, suspended []string) {
	r.mu.Lock()
	var envs []events.Envelope
	var changed []Retiree
	for _, rt := range r.retirees {
		if rt.TenantID != tenantID {
			continue
		}
		graceEnd := rt.NextLivenessDue.AddDate(0, 3, 0)
		switch {
		case now.After(graceEnd):
			if rt.Status != "SUSPENDED" {
				rt.Status = "SUSPENDED"
				suspended = append(suspended, rt.RSAID)
				envs = append(envs, events.New(events.TopicRetireeSuspended, tenantID, rt.RSAID, "retiree", map[string]any{
					"rsa_id": rt.RSAID, "status": "SUSPENDED",
				}))
				changed = append(changed, *rt)
			}
		case now.After(rt.NextLivenessDue):
			if rt.Status != "GRACE" {
				rt.Status = "GRACE"
				envs = append(envs, events.New(events.TopicLivenessDue, tenantID, rt.RSAID, "retiree", map[string]any{
					"rsa_id": rt.RSAID, "status": "GRACE",
					"next_liveness_due": rt.NextLivenessDue,
				}))
				changed = append(changed, *rt)
			}
			dueSoon = append(dueSoon, rt.RSAID)
		}
	}
	for _, c := range changed {
		persist.Save(r.sink, kindRetiree, tenantID, c.RSAID, c)
	}
	bus := r.bus
	r.mu.Unlock()
	if bus != nil {
		for _, ev := range envs {
			bus.Publish(ev)
		}
	}
	return dueSoon, suspended
}

// RunPayroll generates the periodic payment schedule, skipping suspended
// retirees (liveness-linked suspension, FR-403).
func (r *Register) RunPayroll(tenantID, period string, now time.Time) PayrollRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	run := PayrollRun{
		TenantID: tenantID, Period: period, CreatedAt: now,
	}
	r.seq++
	run.ID = fmt.Sprintf("pay-%d", r.seq)
	for _, rt := range r.retirees {
		if rt.TenantID == tenantID && rt.Status == "ACTIVE" {
			run.Total += rt.MonthlyPension
			run.Count++
		}
	}
	r.runs = append(r.runs, run)
	persist.Save(r.sink, kindPayrollRun, tenantID, run.ID, run)
	return run
}

// List returns a snapshot of the tenant's retirees (any status) so
// schedulers and job routes can reconcile payroll paid/skipped counts.
func (r *Register) List(tenantID string) []Retiree {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Retiree
	for _, rt := range r.retirees {
		if rt.TenantID == tenantID {
			out = append(out, *rt)
		}
	}
	return out
}

func (r *Register) Get(rsaID string) (*Retiree, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt, ok := r.retirees[rsaID]
	return rt, ok
}
