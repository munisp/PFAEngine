package transfer

// tracking.go — G14: member-facing "where is my transfer?" READ MODEL.
//
// Additive read-side projection over the existing RTS state machine: the
// workflow (Initiate → Validate → SubmitToCycle → Settle → Notify, or
// Reject) is unchanged. The machine records timestamps only for
// initiation, the quarterly Effective Transfer Date (FR-509), and
// settlement, so the milestone list is a faithful projection of those
// persisted facts plus the current state; intermediate transitions share
// the last known timestamp (documented — the machine does not yet journal
// per-transition times).
//
// The ETD/quarter of a transfer not yet submitted to a cycle is the
// ESTIMATE for "now" (EffectiveTransferDate) and the milestone note says
// so; once submitted, the persisted ETD/quarter are reported verbatim.

import (
	"fmt"
	"time"
)

// Milestone is one step of the member-visible transfer journey.
type Milestone struct {
	At     time.Time `json:"at"`
	Status State     `json:"status"`
	Note   string    `json:"note"`
}

// Tracking is the member-facing tracking projection of one transfer.
type Tracking struct {
	TransferID string      `json:"transfer_id"`
	Status     State       `json:"status"`
	Quarter    string      `json:"quarter"`
	ETD        time.Time   `json:"etd"`
	Milestones []Milestone `json:"milestones"`
}

// TrackingOf projects a transfer Request into the member-facing tracking
// view. now is used only to estimate the ETD/quarter when the transfer
// has not yet been submitted to an RTS cycle.
func TrackingOf(r *Request, now time.Time) Tracking {
	etd := r.ETD
	quarter := r.Quarter
	estimated := etd.IsZero()
	if estimated {
		etd = EffectiveTransferDate(now)
		quarter = fmt.Sprintf("%d-Q%d", etd.Year(), (int(etd.Month())-1)/3+1)
	}
	t := Tracking{
		TransferID: r.ID,
		Status:     r.State,
		Quarter:    quarter,
		ETD:        etd,
	}
	add := func(at time.Time, s State, note string) {
		t.Milestones = append(t.Milestones, Milestone{At: at, Status: s, Note: note})
	}
	dirNote := "to " + r.CounterpartyPFA
	if r.Direction == Incoming {
		dirNote = "from " + r.CounterpartyPFA
	}
	add(r.InitiatedAt, Initiated, "RSA transfer initiated "+dirNote)

	switch r.State {
	case Rejected:
		// No rejection timestamp is journaled; anchor on the last known time.
		add(r.InitiatedAt, Rejected, "Transfer rejected during processing; contact member services")
		return t
	case Initiated:
		if estimated {
			add(now, Initiated, "Awaiting validation; estimated Effective Transfer Date "+etd.Format("2006-01-02")+" ("+quarter+")")
		}
		return t
	}

	// Validated and beyond.
	add(r.InitiatedAt, Validated, "Validated against the 365-day rule and PenCom records")
	switch r.State {
	case QueuedForCycle:
		add(now, QueuedForCycle, "Received in the third month of the quarter; queued for the next RTS cycle, Effective Transfer Date "+etd.Format("2006-01-02")+" ("+quarter+")")
		return t
	case SubmittedToRTS:
		add(now, SubmittedToRTS, "Submitted to PenCom's RSA Transfer System; settles on the Effective Transfer Date "+etd.Format("2006-01-02")+" ("+quarter+")")
		return t
	case Settled, Notified:
		add(etd, SubmittedToRTS, "Submitted to PenCom's RSA Transfer System (cycle "+quarter+")")
		add(r.SettledAt, Settled, "Value settled between the PFAs on the Effective Transfer Date")
		if r.State == Notified {
			add(r.SettledAt, Notified, "Member notified of the completed transfer")
		}
		return t
	default: // Validated
		if estimated {
			add(now, Validated, "Validated; awaiting submission to the RTS quarterly cycle, estimated ETD "+etd.Format("2006-01-02")+" ("+quarter+")")
		}
		return t
	}
}

// Tracking returns the tracking projection for one transfer (read-only).
func (s *Service) Tracking(id string, now time.Time) (Tracking, bool) {
	r, ok := s.Get(id)
	if !ok {
		return Tracking{}, false
	}
	return TrackingOf(r, now), true
}
