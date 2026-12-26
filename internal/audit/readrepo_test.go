package audit

// Wave 28: read-replica seam unit tests (AttachReadRepo). The live
// two-instance routing proof is internal/store/read_replica_routing_test.go.

import (
	"context"
	"errors"
	"testing"
)

// seed appends n events for tenant to repo and returns the chain.
func seed(t *testing.T, r *fakeRepo, tenant string, n int) []Event {
	t.Helper()
	var out []Event
	for i := 0; i < n; i++ {
		e, err := r.Append(context.Background(), Event{TenantID: tenant, Actor: "a", Action: "act"})
		if err != nil {
			t.Fatalf("seed append: %v", err)
		}
		out = append(out, e)
	}
	return out
}

// Read paths (Export, VerifyDB, chainSnapshot) must use the read repo
// when attached; the write repo must never serve them.
func TestReadRepoRouting(t *testing.T) {
	primary := newFakeRepo()
	replica := newFakeRepo()
	seed(t, primary, "tenant-primary-only", 2)
	replicaChain := seed(t, replica, "tenant-replica-only", 1)

	s := NewStore()
	s.AttachRepo(primary)
	s.AttachReadRepo(replica)

	// Export of the replica-only tenant proves reads route to the replica.
	out, err := s.Export("tenant-replica-only", "off1", "off2")
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if len(out) != 1 || out[0].Hash != replicaChain[0].Hash {
		t.Fatalf("Export returned %d events, want the 1 replica-only event", len(out))
	}

	// The primary-only tenant is INVISIBLE to reads routed to the replica —
	// the read repo, not the primary repo, answered.
	out, err = s.Export("tenant-primary-only", "off1", "off2")
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("Export(primary-only tenant) = %d events, want 0 (reads must not hit the primary repo)", len(out))
	}

	// VerifyDB verifies the replica's chains (tenant set from the read repo).
	tenant, seq, err := s.VerifyDB(context.Background())
	if err != nil {
		t.Fatalf("VerifyDB on replica chains failed: tenant=%s seq=%d err=%v", tenant, seq, err)
	}

	// chainSnapshot (reindex read path) sees only the replica tenant.
	events, tenants, err := s.chainSnapshot(context.Background())
	if err != nil {
		t.Fatalf("chainSnapshot: %v", err)
	}
	if tenants != 1 || len(events) != 1 || events[0].TenantID != "tenant-replica-only" {
		t.Fatalf("chainSnapshot = (%d events, %d tenants), want replica-only chain", len(events), tenants)
	}
}

// A corrupt chain ON THE REPLICA must be caught by VerifyDB (reads route
// there); the pristine primary chain does not mask it.
func TestReadRepoVerifyDetectsReplicaCorruption(t *testing.T) {
	primary := newFakeRepo()
	replica := newFakeRepo()
	seed(t, primary, "t1", 2)
	seed(t, replica, "t1", 2)
	// Tamper with a replica row: rewrite the payload but keep the hash.
	replica.chains["t1"][1].Actor = "tampered"

	s := NewStore()
	s.AttachRepo(primary)
	s.AttachReadRepo(replica)

	_, _, err := s.VerifyDB(context.Background())
	if !errors.Is(err, ErrChainBroken) {
		t.Fatalf("VerifyDB = %v, want ErrChainBroken from the replica chain", err)
	}
}

// Nil read repo (READ_DATABASE_URL unset / detached) falls back to the
// primary repo: single-DSN deployments are unaffected.
func TestReadRepoFallbackToPrimary(t *testing.T) {
	primary := newFakeRepo()
	chain := seed(t, primary, "t1", 2)

	s := NewStore()
	s.AttachRepo(primary)

	out, err := s.Export("t1", "off1", "off2")
	if err != nil || len(out) != len(chain) {
		t.Fatalf("Export fallback = (%d, %v), want primary chain", len(out), err)
	}
	if _, _, err := s.VerifyDB(context.Background()); err != nil {
		t.Fatalf("VerifyDB fallback: %v", err)
	}

	// Attach then detach: fallback restored.
	s.AttachReadRepo(newFakeRepo()) // empty replica: reads now see nothing
	out, _ = s.Export("t1", "off1", "off2")
	if len(out) != 0 {
		t.Fatalf("Export with empty read repo = %d events, want 0", len(out))
	}
	s.AttachReadRepo(nil)
	out, _ = s.Export("t1", "off1", "off2")
	if len(out) != len(chain) {
		t.Fatalf("Export after detach = %d events, want %d (fallback to primary)", len(out), len(chain))
	}
}

// The write path and the projection fast-forward must NEVER use the read
// repo: Append writes through to the primary repo and the projection
// refresh reads the primary chain (read-your-own-write).
func TestReadRepoNeverServesWritesOrProjection(t *testing.T) {
	primary := newFakeRepo()
	replica := newFakeRepo()

	s := NewStore()
	s.AttachRepo(primary)
	s.AttachReadRepo(replica)

	e := s.Append(Record{TenantID: "t1", Actor: "a", Action: "act"})

	if len(primary.chains["t1"]) != 1 {
		t.Fatalf("primary repo got %d events, want 1 (write-through must stay on the primary)", len(primary.chains["t1"]))
	}
	if len(replica.chains["t1"]) != 0 {
		t.Fatalf("replica repo got a write — read repo must never receive Appends")
	}
	// Projection holds the event even though the replica does not.
	found := false
	for _, ev := range s.Events() {
		if ev.Hash == e.Hash {
			found = true
		}
	}
	if !found {
		t.Fatal("projection lost the appended event — fast-forward must read the primary repo, not the replica")
	}
}
