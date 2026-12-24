package regfile

import (
	"testing"
	"time"
)

// PenCom Sep-2025 circular: the policy submission and annual review are
// tracked as ordinary filing obligations with late flags.
func TestScheduleSecLendPolicy(t *testing.T) {
	e := NewEngine()
	approved := time.Date(2025, 9, 15, 0, 0, 0, 0, time.UTC)
	subDue := approved.AddDate(0, 0, 90)
	revDue := approved.AddDate(1, 0, 0)
	sub, rev := e.ScheduleSecLendPolicy("t1", "2025-policy", subDue, revDue)
	if sub.Kind != FilingSecLendPolicySubmission || rev.Kind != FilingSecLendPolicyReview {
		t.Fatalf("kinds: %s / %s", sub.Kind, rev.Kind)
	}
	if !sub.DueDate.Equal(subDue) || !rev.DueDate.Equal(revDue) {
		t.Fatalf("due dates: %s / %s", sub.DueDate, rev.DueDate)
	}
	// Both surface in DueSoon when inside the horizon.
	soon := e.DueSoon("t1", approved, 91*24*time.Hour)
	if len(soon) != 1 || soon[0].ID != sub.ID {
		t.Fatalf("due-soon horizon: %+v", soon)
	}
	// Generating past the deadline marks the filing LATE (compliance flag).
	f, err := e.Generate("t1", sub.ID, "policy-v1.pdf", subDue.Add(24*time.Hour))
	if err != nil || f.Status != StatusLate {
		t.Fatalf("late submission must be flagged: %+v err=%v", f, err)
	}
}
