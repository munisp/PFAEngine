package onboarding

import (
	"context"
	"errors"
	"testing"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/events"
)

// TestPersistentAdvanceKYCVerified proves the write-through wrapper: the
// backfill persists to the repo and a repo failure rolls memory back.
func TestPersistentAdvanceKYCVerified(t *testing.T) {
	repo := newFakeRepo()
	p := NewPersistentStore(NewStore(audit.NewStore()), repo)
	ctx := context.Background()
	c, err := p.Create(ctx, "t1", StakeholderMember, "agent-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.AdvanceKYCVerified(ctx, "t1", c.ID, "ekyc"); err != nil {
		t.Fatal(err)
	}
	// Durable copy carries the backfilled steps.
	durable, err := repo.Load(ctx, "t1", c.ID)
	if err != nil {
		t.Fatal(err)
	}
	var ninDone bool
	for _, st := range durable.Steps {
		if st.Name == "nin_verify" {
			ninDone = st.Done
		}
	}
	if !ninDone {
		t.Fatalf("durable case not backfilled: %+v", durable.Steps)
	}
	// Repo failure rolls the in-memory mutation back.
	c2, err := p.Create(ctx, "t1", StakeholderMember, "agent-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	repo.saveErr = errors.New("boom")
	if err := p.AdvanceKYCVerified(ctx, "t1", c2.ID, "ekyc"); err == nil {
		t.Fatal("repo failure must surface")
	}
	repo.saveErr = nil
	got, _ := p.Get(ctx, "t1", c2.ID)
	for _, st := range got.Steps {
		if st.Done {
			t.Fatalf("rollback failed: step %s still done", st.Name)
		}
	}
}

// TestAdvanceKYCVerifiedBackfillsIdentityEvidence proves the FR-520/eKYC
// bridge: a kyc.verified decision backfills every outstanding identity
// step but leaves NDPA consent and the RSA opening manual.
func TestAdvanceKYCVerifiedBackfillsIdentityEvidence(t *testing.T) {
	s := NewStore(audit.NewStore())
	c, err := s.Create("t1", StakeholderMember, "agent-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceKYCVerified(c.ID, "ekyc"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(c.ID)
	done := map[string]bool{}
	for _, st := range got.Steps {
		done[st.Name] = st.Done
	}
	for _, step := range []string{"nin_verify", "bvn_validate", "liveness_enroll"} {
		if !done[step] {
			t.Fatalf("step %s not backfilled: %+v", step, got.Steps)
		}
	}
	if done["consent_record"] {
		t.Fatal("consent_record must never be backfilled (NDPA explicit consent)")
	}
	if done["rsa_open"] {
		t.Fatal("rsa_open is not KYC evidence and must stay manual")
	}
	if got.Status != StatusKYCPending {
		t.Fatalf("status = %s, want KYC_PENDING (consent outstanding)", got.Status)
	}
	// Idempotent replay.
	if err := s.AdvanceKYCVerified(c.ID, "ekyc"); err != nil {
		t.Fatalf("replay: %v", err)
	}
	// The remaining manual path still completes to ACTIVE.
	for _, step := range []string{"consent_record", "rsa_open"} {
		if err := s.Advance(c.ID, step); err != nil {
			t.Fatalf("manual %s: %v", step, err)
		}
	}
	got, _ = s.Get(c.ID)
	if got.Status != StatusActive {
		t.Fatalf("status = %s, want ACTIVE", got.Status)
	}
	// Terminal cases reject the backfill.
	if err := s.AdvanceKYCVerified(c.ID, "ekyc"); !errors.Is(err, ErrCaseClosed) {
		t.Fatalf("terminal case: %v", err)
	}
	if err := s.AdvanceKYCVerified("onb-999999", "ekyc"); !errors.Is(err, ErrCaseNotFound) {
		t.Fatalf("unknown case: %v", err)
	}
}

// TestAdvanceKYCVerifiedActivatesWhenIdentityWasLastGap covers the case
// where identity evidence was the only outstanding requirement (consent
// and RSA opening already completed): the case auto-advances to ACTIVE and
// member.created fires.
func TestAdvanceKYCVerifiedActivatesWhenIdentityWasLastGap(t *testing.T) {
	s := NewStore(audit.NewStore())
	bus := &fakeBus{}
	s.SetBus(bus)
	c, err := s.Create("t1", StakeholderMember, "agent-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Identity steps complete in order first, then consent; rsa_open is
	// done last in the normal flow — simulate consent captured while the
	// biometric was still pending by completing nin/bvn/consent manually.
	for _, step := range []string{"nin_verify", "bvn_validate", "consent_record"} {
		if err := s.Advance(c.ID, step); err != nil {
			t.Fatalf("advance %s: %v", step, err)
		}
	}
	// eKYC verified: liveness backfilled; only rsa_open remains.
	if err := s.AdvanceKYCVerified(c.ID, "ekyc"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(c.ID)
	if got.Status != StatusDocsPending {
		t.Fatalf("status = %s, want DOCS_PENDING (only rsa_open outstanding)", got.Status)
	}
	if err := s.Advance(c.ID, "rsa_open"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.Get(c.ID)
	if got.Status != StatusActive {
		t.Fatalf("status = %s, want ACTIVE", got.Status)
	}
	if !hasTopic(bus.topics(), events.TopicMemberCreated) {
		t.Fatalf("topics = %v, want member.created", bus.topics())
	}
}

// TestAdvanceKYCVerifiedMakerCheckerUnaffected proves approval-gated
// pipelines never auto-activate via the KYC bridge.
func TestAdvanceKYCVerifiedMakerCheckerUnaffected(t *testing.T) {
	s := NewStore(audit.NewStore())
	c, err := s.Create("t1", StakeholderEmployer, "agent-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	// EMPLOYER has no identity-evidence steps: no-op, stays DRAFT.
	if err := s.AdvanceKYCVerified(c.ID, "ekyc"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(c.ID)
	if got.Status != StatusDraft {
		t.Fatalf("status = %s, want DRAFT (no backfillable steps)", got.Status)
	}
	for _, st := range got.Steps {
		if st.Done {
			t.Fatalf("employer step %s must not be touched", st.Name)
		}
	}
}

// TestAdvanceKYCVerifiedRetiree covers identity_verify backfill on the
// RETIREE pipeline (its first step).
func TestAdvanceKYCVerifiedRetiree(t *testing.T) {
	s := NewStore(audit.NewStore())
	c, err := s.Create("t1", StakeholderRetiree, "agent-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceKYCVerified(c.ID, "ekyc"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Get(c.ID)
	if !got.Steps[0].Done || got.Steps[0].Name != "identity_verify" {
		t.Fatalf("identity_verify not backfilled: %+v", got.Steps[0])
	}
	if got.Status != StatusDocsPending {
		t.Fatalf("status = %s, want DOCS_PENDING", got.Status)
	}
}
