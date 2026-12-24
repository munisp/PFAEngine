package death

import (
	"errors"
	"sync"
	"testing"

	"github.com/munisp/pfaengine/internal/events"
)

type fakeBus struct {
	mu   sync.Mutex
	envs []events.Envelope
}

func (f *fakeBus) Publish(e events.Envelope) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.envs = append(f.envs, e)
}

func (f *fakeBus) topics() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.envs))
	for _, e := range f.envs {
		out = append(out, e.Topic)
	}
	return out
}

func TestEngineLifecycle(t *testing.T) {
	e := NewEngine()
	bus := &fakeBus{}
	e.SetBus(bus)

	c, err := e.Submit("t1", "rsa-1", "Late Member", WillProbate, "nok-1", 50000000, "maker1")
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == "" || c.TenantID != "t1" || c.Status != StatusSubmitted || c.AmountKobo != 50000000 {
		t.Fatalf("submitted: %+v", c)
	}
	// Tenant scoping: cross-tenant reads must not resolve.
	if _, ok := e.Get("t2", c.ID); ok {
		t.Fatal("cross-tenant get must not resolve")
	}
	if _, err := e.VerifyDocs("t2", c.ID, "ops1", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant verify: %v", err)
	}
	// Approval gated on docs + NOK KYC.
	if _, err := e.Approve("t1", c.ID, "checker1"); !errors.Is(err, ErrDocsNotVerified) {
		t.Fatalf("approve before docs: %v", err)
	}
	if _, err := e.VerifyDocs("t1", c.ID, "ops1", true); err != nil {
		t.Fatal(err)
	}
	// Maker-checker: submitter cannot approve.
	if _, err := e.Approve("t1", c.ID, "maker1"); !errors.Is(err, ErrMakerChecker) {
		t.Fatalf("self-approve: %v", err)
	}
	got, err := e.Approve("t1", c.ID, "checker1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusApproved || got.ApprovedBy != "checker1" {
		t.Fatalf("approved: %+v", got)
	}
	// Re-approval rejected (payout idempotency guard).
	if _, err := e.Approve("t1", c.ID, "checker2"); !errors.Is(err, ErrAlreadyApproved) {
		t.Fatalf("re-approve: %v", err)
	}
	ts := bus.topics()
	if len(ts) != 2 || ts[0] != events.TopicClaimSubmitted || ts[1] != events.TopicClaimDecided {
		t.Fatalf("topics = %v, want [claim.submitted claim.decided]", ts)
	}
}

// TestRecordPayout covers the payout binding: idempotent replay with the
// same IDs, conflict on a second payout, tenant scoping.
func TestRecordPayout(t *testing.T) {
	e := NewEngine()
	c, err := e.Submit("t1", "rsa-1", "Late Member", WillProbate, "nok-1", 100, "maker1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.VerifyDocs("t1", c.ID, "ops1", true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Approve("t1", c.ID, "checker1"); err != nil {
		t.Fatal(err)
	}
	got, err := e.RecordPayout("t1", c.ID, "clm-1", "le-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.BenefitClaimID != "clm-1" || got.LedgerEntryID != "le-1" {
		t.Fatalf("payout binding: %+v", got)
	}
	// Idempotent replay.
	if _, err := e.RecordPayout("t1", c.ID, "clm-1", "le-1"); err != nil {
		t.Fatalf("replay: %v", err)
	}
	// A conflicting second payout is rejected (double-debit guard).
	if _, err := e.RecordPayout("t1", c.ID, "clm-2", "le-2"); err == nil {
		t.Fatal("conflicting payout must be rejected")
	}
	if _, err := e.RecordPayout("t2", c.ID, "clm-3", "le-3"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant record: %v", err)
	}
}

func TestEngineListAndDocTypes(t *testing.T) {
	e := NewEngine()
	if _, err := e.Submit("t1", "rsa-1", "X", DocType(42), "", 0, "m1"); !errors.Is(err, ErrBadDocType) {
		t.Fatalf("bad doc type: %v", err)
	}
	c1, _ := e.Submit("t1", "rsa-1", "A", WillProbate, "nok-1", 0, "m1")
	_, _ = e.Submit("t1", "rsa-2", "B", LetterOfAdmin, "nok-2", 0, "m1")
	_, _ = e.Submit("t2", "rsa-3", "C", LetterOfAdmin, "nok-3", 0, "m1")
	if n := len(e.List("t1", "")); n != 2 {
		t.Fatalf("list t1 = %d, want 2", n)
	}
	if _, err := e.VerifyDocs("t1", c1.ID, "ops1", true); err != nil {
		t.Fatal(err)
	}
	if n := len(e.List("t1", StatusDocsVerified)); n != 1 {
		t.Fatalf("list DOCS_VERIFIED = %d, want 1", n)
	}
	// Nil-engine safety.
	var nilE *Engine
	if _, err := nilE.Submit("t1", "rsa", "X", WillProbate, "", 0, "m"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nil engine submit: %v", err)
	}
	if _, ok := nilE.Get("t1", "dcl-000001"); ok {
		t.Fatal("nil engine get must not resolve")
	}
	if nilE.List("t1", "") != nil {
		t.Fatal("nil engine list must be nil")
	}
	nilE.SetBus(nil) // must not panic
}
