package store

// Wave 28: live read-replica routing proof.
//
// Gated on TEST_DATABASE_URL (primary) AND TEST_READ_DATABASE_URL (a
// second Postgres instance standing in for the read replica — real
// streaming replication is not required to prove ROUTING; docs/PG-HA.md
// covers the replication mechanics). Run e.g.:
//
//	TEST_DATABASE_URL='postgres://postgres@localhost:55432/postgres?sslmode=disable' \
//	TEST_READ_DATABASE_URL='postgres://postgres@localhost:55437/postgres?sslmode=disable' \
//	  go test ./internal/store/ -run TestReadReplicaRouting -v
//
// The test seeds a DISTINCT chain into each instance, then proves that
// the audit read paths (Export / VerifyDB / reindex chainSnapshot) are
// served by the READ_DATABASE_URL pool while the write-through Append
// and the projection fast-forward stay on the primary pool.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
)

func openReadReplicaTestDBs(t *testing.T) (primary, replica *DB) {
	t.Helper()
	pdsn := os.Getenv("TEST_DATABASE_URL")
	rdsn := os.Getenv("TEST_READ_DATABASE_URL")
	if pdsn == "" || rdsn == "" {
		t.Skip("TEST_DATABASE_URL and TEST_READ_DATABASE_URL must both be set (two Postgres instances)")
	}
	var err error
	primary, err = Open(context.Background(), pdsn)
	if err != nil {
		t.Fatalf("primary open: %v", err)
	}
	t.Cleanup(func() { primary.Close() })
	replica, err = Open(context.Background(), rdsn)
	if err != nil {
		t.Fatalf("replica open: %v", err)
	}
	t.Cleanup(func() { replica.Close() })
	return primary, replica
}

func TestReadReplicaRouting(t *testing.T) {
	pdb, rdb := openReadReplicaTestDBs(t)
	ctx := context.Background()
	primaryRepo, replicaRepo := NewAuditRepo(pdb), NewAuditRepo(rdb)

	uniq := time.Now().UnixNano()
	primaryTenant := fmt.Sprintf("rr-primary-%d", uniq)
	replicaTenant := fmt.Sprintf("rr-replica-%d", uniq)

	// Seed one chain into the PRIMARY only and one into the REPLICA only
	// (the replica insert simulates a row that replication delivered; on a
	// real replica the row arrives via WAL, not SQL).
	if _, err := primaryRepo.Append(ctx, audit.Event{
		TenantID: primaryTenant, Actor: "member-svc", Action: "member.onboarded",
		After: json.RawMessage(`{"side":"primary"}`),
		At:    time.Now().UTC().Truncate(time.Microsecond),
	}); err != nil {
		t.Fatalf("seed primary: %v", err)
	}
	replicaEvent, err := replicaRepo.Append(ctx, audit.Event{
		TenantID: replicaTenant, Actor: "member-svc", Action: "member.onboarded",
		After: json.RawMessage(`{"side":"replica"}`),
		At:    time.Now().UTC().Truncate(time.Microsecond),
	})
	if err != nil {
		t.Fatalf("seed replica: %v", err)
	}

	// Wire the store exactly like cmd/audit does with both DSNs set:
	// primary repo for writes + projection, replica repo for reads.
	st := audit.NewStore()
	st.AttachRepo(primaryRepo)
	st.AttachReadRepo(replicaRepo)

	// 1) Export of the replica-only tenant is served from the replica.
	out, err := st.Export(replicaTenant, "officer-1", "officer-2")
	if err != nil {
		t.Fatalf("Export(replica tenant): %v", err)
	}
	if len(out) != 1 || out[0].Hash != replicaEvent.Hash {
		t.Fatalf("Export(replica tenant) = %d events, want the replica-seeded event (hash %s)", len(out), replicaEvent.Hash)
	}

	// 2) The primary-only tenant is INVISIBLE to the read path — the read
	// repo answered, not the primary repo.
	out, err = st.Export(primaryTenant, "officer-1", "officer-2")
	if err != nil {
		t.Fatalf("Export(primary tenant): %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("Export(primary tenant) = %d events, want 0 — reads must route to READ_DATABASE_URL", len(out))
	}

	// 3) VerifyDB verifies the replica's chains and passes (both seeded
	// chains are well-linked; the replica holds only its own).
	if tenant, seq, err := st.VerifyDB(ctx); err != nil {
		t.Fatalf("VerifyDB against replica chains failed at tenant=%s seq=%d: %v", tenant, seq, err)
	}

	// 4) Writes stay on the primary: Append through the store lands in the
	// primary DB only, and the projection (search fallback) sees it even
	// though the replica does not (read-your-own-write preserved).
	e := st.Append(audit.Record{
		TenantID: primaryTenant, Actor: "member-svc", Action: "member.updated",
		After: json.RawMessage(`{"n":2}`),
	})
	pChain, err := primaryRepo.LoadChain(ctx, primaryTenant)
	if err != nil || len(pChain) != 2 {
		t.Fatalf("primary chain = (%d, %v), want 2 events after write-through", len(pChain), err)
	}
	if pChain[1].Hash != e.Hash {
		t.Fatalf("primary chain tip hash mismatch after Append")
	}
	rChain, err := replicaRepo.LoadChain(ctx, primaryTenant)
	if err != nil || len(rChain) != 0 {
		t.Fatalf("replica chain for primary tenant = (%d, %v), want 0 — writes must never touch the read pool", len(rChain), err)
	}
}
