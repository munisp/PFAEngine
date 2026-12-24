package agents

// Wave 10: AUM attribution + AUM-derived assessment tests (pure engine;
// the repo-backed path is covered in persist_test.go and
// internal/store/agent_repo_test.go).

import (
	"errors"
	"testing"

	"github.com/munisp/pfaengine/internal/money"
)

func TestAttributeAUM(t *testing.T) {
	e := NewEngine()
	a1 := e.Accredit("t1", "Agent One", "0801", "LA", 250, now)
	a2 := e.Accredit("t1", "Agent Two", "0802", "LA", 250, now)
	for _, link := range []struct {
		agentID, memberID string
	}{{a1.ID, "m-1"}, {a1.ID, "m-2"}, {a2.ID, "m-3"}} {
		if _, err := e.RecordActivity("t1", link.agentID, link.memberID, ActivityEnrolment, 0, "", now); err != nil {
			t.Fatal(err)
		}
	}
	balances := map[string]money.Kobo{
		"m-1": 100, "m-2": 200, "m-3": 300,
		"m-4": 400, // unattributed: falls back to none
		"m-5": -50, // non-positive balances never attribute
	}
	got := e.AttributeAUM("t1", balances)
	if got[a1.ID] != 300 || got[a2.ID] != 300 || len(got) != 2 {
		t.Fatalf("AttributeAUM = %v", got)
	}
	// Cross-tenant isolation: t2 has no enrolment links.
	if got := e.AttributeAUM("t2", balances); len(got) != 0 {
		t.Fatalf("cross-tenant AttributeAUM = %v", got)
	}
	if got := e.AttributedAUM("t1", a1.ID, balances); got != 300 {
		t.Fatalf("AttributedAUM = %d, want 300", got)
	}
}

func TestManagementFeesForPeriod(t *testing.T) {
	// 2026-Q1 spans 90 days (31+28+31, 2026 is not a leap year). At
	// 10000 bps (100% p.a.) one day of accrual on 3,650,000 kobo is
	// 3650000 x 10000/(10000x365) = 10,000 kobo, so the quarter's
	// management-fee base is 900,000 kobo.
	got, err := ManagementFeesForPeriod("2026-Q1", money.Kobo(3650000), 10000)
	if err != nil {
		t.Fatal(err)
	}
	if got != money.Kobo(900000) {
		t.Fatalf("ManagementFeesForPeriod = %d, want 900000", got)
	}
	// Q4 spans 92 days (31+30+31).
	got, err = ManagementFeesForPeriod("2026-Q4", money.Kobo(3650000), 10000)
	if err != nil {
		t.Fatal(err)
	}
	if got != money.Kobo(920000) {
		t.Fatalf("Q4 ManagementFeesForPeriod = %d, want 920000", got)
	}
	if _, err := ManagementFeesForPeriod("2026-11", 0, 100); !errors.Is(err, ErrBadPeriod) {
		t.Fatalf("bad period err = %v", err)
	}
}

func TestAssessAUM(t *testing.T) {
	e := NewEngine()
	fr := &fakeRepo{}
	e.AttachRepo(fr)
	a := e.Accredit("t1", "Agent", "0801", "LA", 250, now)
	if _, err := e.RecordActivity("t1", a.ID, "m-1", ActivityEnrolment, 0, "", now); err != nil {
		t.Fatal(err)
	}
	balances := map[string]money.Kobo{"m-1": money.Kobo(3650000)}

	asms, err := e.AssessAUM("t1", "2026-Q4", balances, 10000, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(asms) != 1 {
		t.Fatalf("AssessAUM returned %d assessments", len(asms))
	}
	asm := asms[0]
	// No enrolments in the period -> Band C floor: 0.50x, no bonus. The
	// AUM-derived management-fee base (920,000 kobo for Q4) is recorded
	// but accrues no bonus under Band C.
	if asm.Band != BandC || asm.MultiplierBps != MultiplierBandC || asm.BonusPct != 0 || asm.BonusKobo != 0 {
		t.Fatalf("assessment = %+v", asm)
	}
	if asm.ManagementFeesKobo != money.Kobo(920000) {
		t.Fatalf("management fees = %d, want 920000", asm.ManagementFeesKobo)
	}
	// Repeat run: the stored assessment is returned, never persisted or
	// paid twice.
	asms2, err := e.AssessAUM("t1", "2026-Q4", balances, 10000, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(asms2) != 1 || asms2[0].ID != asm.ID {
		t.Fatalf("repeat AssessAUM = %+v", asms2)
	}
	if _, na, nc := fr.counts(); na != 1 || nc != 0 {
		t.Fatalf("repo assessments/commissions = %d/%d, want 1/0", na, nc)
	}
	if _, err := e.AssessAUM("t1", "2026-Q5", balances, 10000, now); !errors.Is(err, ErrBadPeriod) {
		t.Fatalf("bad period err = %v", err)
	}
}
