package transfer

import (
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func TestTrackingFullLifecycle(t *testing.T) {
	s := NewService()
	init := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC) // month 1 of Q1
	r, err := s.Initiate("t1", "rsa-1", "PIN1", Outgoing, "PFA-B", money.NGN(1000000), init)
	if err != nil {
		t.Fatal(err)
	}

	// Freshly initiated: estimated ETD is this quarter's (31 Mar).
	tr, ok := s.Tracking(r.ID, init)
	if !ok {
		t.Fatal("tracking not found")
	}
	if tr.TransferID != r.ID || tr.Status != Initiated {
		t.Fatalf("tracking = %+v", tr)
	}
	if tr.Quarter != "2026-Q1" || tr.ETD.Format("2006-01-02") != "2026-03-31" {
		t.Fatalf("etd/quarter = %s %s", tr.ETD, tr.Quarter)
	}
	if len(tr.Milestones) < 2 {
		t.Fatalf("milestones = %+v", tr.Milestones)
	}
	if tr.Milestones[0].Status != Initiated || !tr.Milestones[0].At.Equal(init) {
		t.Fatalf("first milestone = %+v", tr.Milestones[0])
	}

	// Validate + submit: month 1 → submitted to the current cycle.
	if err := s.Validate(r.ID); err != nil {
		t.Fatal(err)
	}
	q, err := s.SubmitToCycle(r.ID, init)
	if err != nil {
		t.Fatal(err)
	}
	tr, _ = s.Tracking(r.ID, init)
	if tr.Status != SubmittedToRTS || tr.Quarter != q {
		t.Fatalf("tracking = %+v", tr)
	}

	// Settle + notify: settled milestone carries the settlement timestamp.
	settled := time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC)
	if err := s.Settle(r.ID, settled); err != nil {
		t.Fatal(err)
	}
	if err := s.Notify(r.ID); err != nil {
		t.Fatal(err)
	}
	tr, _ = s.Tracking(r.ID, settled)
	if tr.Status != Notified {
		t.Fatalf("status = %s, want NOTIFIED", tr.Status)
	}
	var sawSettled bool
	for _, m := range tr.Milestones {
		if m.Status == Settled {
			sawSettled = true
			if !m.At.Equal(settled) {
				t.Fatalf("settled milestone at = %s", m.At)
			}
		}
	}
	if !sawSettled {
		t.Fatalf("no settled milestone: %+v", tr.Milestones)
	}
	if tr.ETD.Format("2006-01-02") != "2026-03-31" || tr.Quarter != "2026-Q1" {
		t.Fatalf("persisted etd/quarter = %s %s", tr.ETD, tr.Quarter)
	}
}

func TestTrackingQueuedThirdMonth(t *testing.T) {
	s := NewService()
	march := time.Date(2026, 3, 10, 9, 0, 0, 0, time.UTC) // month 3 of Q1
	r, _ := s.Initiate("t1", "rsa-1", "PIN1", Incoming, "PFA-A", money.NGN(50000), march)
	_ = s.Validate(r.ID)
	if _, err := s.SubmitToCycle(r.ID, march); err != nil {
		t.Fatal(err)
	}
	tr, _ := s.Tracking(r.ID, march)
	if tr.Status != QueuedForCycle {
		t.Fatalf("status = %s, want QUEUED_FOR_CYCLE", tr.Status)
	}
	if tr.Quarter != "2026-Q2" || tr.ETD.Format("2006-01-02") != "2026-06-30" {
		t.Fatalf("rolls to next quarter: %s %s", tr.Quarter, tr.ETD)
	}
}

func TestTrackingRejected(t *testing.T) {
	s := NewService()
	now := time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC)
	r, _ := s.Initiate("t1", "rsa-1", "PIN1", Outgoing, "PFA-B", money.NGN(1), now)
	if err := s.Reject(r.ID, "duplicate"); err != nil {
		t.Fatal(err)
	}
	tr, _ := s.Tracking(r.ID, now)
	if tr.Status != Rejected {
		t.Fatalf("status = %s, want REJECTED", tr.Status)
	}
	last := tr.Milestones[len(tr.Milestones)-1]
	if last.Status != Rejected {
		t.Fatalf("last milestone = %+v", last)
	}
}

func TestTrackingNotFound(t *testing.T) {
	if _, ok := NewService().Tracking("nope", time.Now()); ok {
		t.Fatal("expected not found")
	}
}
