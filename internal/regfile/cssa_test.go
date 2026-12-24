package regfile

import (
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/persist/persisttest"
)

var cssaNow = time.Date(2025, 9, 30, 12, 0, 0, 0, time.UTC)

// PenCom Sep-2025 shared-services circular: a board-approved CSSA policy
// is registered with its category and intra-group counterparty, and its
// annual review is tracked as an ordinary filing deadline.
func TestRegisterCSSA(t *testing.T) {
	e := NewEngine()
	p, f, err := e.RegisterCSSA("t1", CSSACategoryICT, "LPFO Shared Services Ltd", cssaNow)
	if err != nil {
		t.Fatal(err)
	}
	if p.Category != CSSACategoryICT || p.Counterparty != "LPFO Shared Services Ltd" {
		t.Fatalf("policy: %+v", p)
	}
	if f.Kind != FilingCSSAReview || f.Period != p.ID {
		t.Fatalf("review filing: %+v", f)
	}
	if want := cssaNow.AddDate(1, 0, 0); !f.DueDate.Equal(want) || !p.ReviewDue().Equal(want) {
		t.Fatalf("review due: filing %s policy %s want %s", f.DueDate, p.ReviewDue(), want)
	}
	// Surfaces in DueSoon within the horizon.
	soon := e.DueSoon("t1", cssaNow, 370*24*time.Hour)
	found := false
	for _, s := range soon {
		if s.ID == f.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("review filing not in due-soon: %+v", soon)
	}
	// Not overdue before the deadline; overdue after.
	if b := e.CSSABreaches("t1", cssaNow.AddDate(1, 0, 0)); len(b) != 0 {
		t.Fatalf("premature breach: %+v", b)
	}
	b := e.CSSABreaches("t1", cssaNow.AddDate(1, 0, 1))
	if len(b) != 1 || b[0].Rule != RuleCSSAReviewOverdue || b[0].PolicyID != p.ID {
		t.Fatalf("overdue breach: %+v", b)
	}
}

// Validation: category must be recognised and the intra-group
// counterparty is mandatory (arm's-length policy needs a named entity).
func TestRegisterCSSAValidation(t *testing.T) {
	e := NewEngine()
	if _, _, err := e.RegisterCSSA("t1", "WRONG", "X Ltd", cssaNow); err != ErrBadCSSACategory {
		t.Fatalf("category: %v", err)
	}
	if _, _, err := e.RegisterCSSA("t1", CSSACategoryHR, "", cssaNow); err != ErrBadCSSACounterparty {
		t.Fatalf("counterparty: %v", err)
	}
	if _, _, err := e.RegisterCSSA("t1", CSSACategoryInfoSec, "InfosecCo", cssaNow); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordCSSAReview("t1", "ghost", cssaNow); err != ErrNoCSSAPolicy {
		t.Fatalf("unknown policy: %v", err)
	}
}

// Annual review: recording a review closes the open deadline filing,
// advances the due date by a year, schedules the next deadline, and
// clears the breach.
func TestCSSAAnnualReviewCycle(t *testing.T) {
	e := NewEngine()
	p, f1, err := e.RegisterCSSA("t1", CSSACategoryMarketing, "Group Marketing Ltd", cssaNow)
	if err != nil {
		t.Fatal(err)
	}
	reviewAt := cssaNow.AddDate(0, 11, 15) // reviewed before the deadline
	p2, f2, err := e.RecordCSSAReview("t1", p.ID, reviewAt)
	if err != nil {
		t.Fatal(err)
	}
	if p2.LastReviewAt == nil || !p2.LastReviewAt.Equal(reviewAt) {
		t.Fatalf("review stamp: %+v", p2)
	}
	if want := reviewAt.AddDate(1, 0, 0); !f2.DueDate.Equal(want) {
		t.Fatalf("next review due: %s want %s", f2.DueDate, want)
	}
	// The first filing was closed by the review.
	for _, f := range e.List("t1") {
		if f.ID == f1.ID && f.Status != StatusFiled {
			t.Fatalf("first filing must be closed: %+v", f)
		}
	}
	// No breach until the new deadline passes.
	if b := e.CSSABreaches("t1", reviewAt.AddDate(1, 0, 0)); len(b) != 0 {
		t.Fatalf("premature breach after review: %+v", b)
	}
	if b := e.CSSABreaches("t1", reviewAt.AddDate(1, 0, 2)); len(b) != 1 {
		t.Fatalf("breach after new deadline: %+v", b)
	}
}

// Late review: the overdue window is visible as a breach until the review
// is recorded; recording it late still closes the cycle cleanly.
func TestCSSALateReviewClearsBreach(t *testing.T) {
	e := NewEngine()
	p, _, err := e.RegisterCSSA("t1", CSSACategoryFinance, "Group Treasury Ltd", cssaNow)
	if err != nil {
		t.Fatal(err)
	}
	late := cssaNow.AddDate(1, 2, 0) // two months past the deadline
	if b := e.CSSABreaches("t1", late); len(b) != 1 {
		t.Fatalf("expected overdue breach: %+v", b)
	}
	if _, _, err := e.RecordCSSAReview("t1", p.ID, late); err != nil {
		t.Fatal(err)
	}
	if b := e.CSSABreaches("t1", late); len(b) != 0 {
		t.Fatalf("breach must clear after review: %+v", b)
	}
}

// Snapshot round-trip: policies and their deadline filings restore
// together, and restored policies keep their breach behaviour.
func TestCSSASnapshotRoundTrip(t *testing.T) {
	st := persisttest.New()
	e := NewEngine()
	e.AttachSink(st)
	p, _, err := e.RegisterCSSA("t1", CSSACategoryLegal, "Group Legal Ltd", cssaNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordCSSAReview("t1", p.ID, cssaNow.AddDate(0, 6, 0)); err != nil {
		t.Fatal(err)
	}
	snaps, err := st.LoadSnapshots(nil, "t1")
	if err != nil {
		t.Fatal(err)
	}
	r2 := NewEngine()
	if err := r2.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	pols := r2.CSSAPolicies("t1")
	if len(pols) != 1 || pols[0].Category != CSSACategoryLegal || pols[0].LastReviewAt == nil {
		t.Fatalf("restored policies: %+v", pols)
	}
	// Review due = last review + 1y; breach appears after it.
	if b := r2.CSSABreaches("t1", cssaNow.AddDate(1, 6, 1)); len(b) != 1 {
		t.Fatalf("restored breach: %+v", b)
	}
	// IDs never collide with restored state.
	p2, _, err := r2.RegisterCSSA("t1", CSSACategoryICT, "ICTCo", cssaNow)
	if err != nil || p2.ID == p.ID {
		t.Fatalf("post-restore registration: %+v err=%v", p2, err)
	}
	// A second restore of the same snapshots is a no-op overwrite.
	if err := r2.Restore(snaps); err != nil {
		t.Fatal(err)
	}
	if got := r2.CSSAPolicies("t1"); len(got) != 2 {
		t.Fatalf("re-restore: %+v", got)
	}
}
