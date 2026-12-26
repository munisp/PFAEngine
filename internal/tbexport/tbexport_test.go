package tbexport

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/persist/persisttest"
)

var testNow = time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

func testBundle() *Bundle {
	return &Bundle{
		Dir: "/tmp/bundle",
		Files: []FileEntry{
			{Name: "tb-gate-evidence.json", SHA256: "aa", Bytes: 10},
			{Name: "parity-report.json", SHA256: "bb", Bytes: 20},
			{Name: "journal-export.jsonl.gz", SHA256: "cc", Bytes: 30},
			{Name: "manifest.json", SHA256: "dd", Bytes: 40},
		},
		ManifestSHA256: "ee",
		ProducedAt:     testNow,
	}
}

func TestRequestApproveDualControl(t *testing.T) {
	e := NewEngine()

	if _, err := e.Request("t1", "alice", "", testNow); !errors.Is(err, ErrReasonRequired) {
		t.Fatalf("empty reason = %v, want ErrReasonRequired", err)
	}
	r, err := e.Request("t1", "alice", "AC-05 evidence refresh", testNow)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if r.Status != StatusPending || r.RequestedBy != "alice" || r.ID == "" {
		t.Fatalf("request = %+v", r)
	}

	// Same actor approves → dual-control violation.
	if _, err := e.Check("t1", r.ID, "alice"); !errors.Is(err, ErrDualControl) {
		t.Fatalf("check same actor = %v, want ErrDualControl", err)
	}
	if _, err := e.Approve("t1", r.ID, "alice", testBundle(), testNow); !errors.Is(err, ErrDualControl) {
		t.Fatalf("approve same actor = %v, want ErrDualControl", err)
	}
	// Unknown id / unknown tenant.
	if _, err := e.Check("t1", "tbx-999999", "bob"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown id = %v, want ErrNotFound", err)
	}
	if _, err := e.Check("t2", r.ID, "bob"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong tenant = %v, want ErrNotFound", err)
	}
	// Distinct approver commits the export.
	out, err := e.Approve("t1", r.ID, "bob", testBundle(), testNow)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if out.Status != StatusExported || out.ApprovedBy != "bob" || out.ApprovedAt == nil ||
		out.Bundle == nil || out.Bundle.ManifestSHA256 != "ee" {
		t.Fatalf("exported = %+v", out)
	}
	// Re-approval is a hard conflict — one export per request.
	if _, err := e.Check("t1", r.ID, "carol"); !errors.Is(err, ErrNotPending) {
		t.Fatalf("re-check = %v, want ErrNotPending", err)
	}
	if _, err := e.Approve("t1", r.ID, "carol", testBundle(), testNow); !errors.Is(err, ErrNotPending) {
		t.Fatalf("re-approve = %v, want ErrNotPending", err)
	}
	// Approval without a bundle is rejected.
	r2, _ := e.Request("t1", "alice", "second", testNow)
	if _, err := e.Approve("t1", r2.ID, "bob", nil, testNow); err == nil {
		t.Fatal("nil bundle approved — want error")
	}
}

func TestRestoreRoundTrip(t *testing.T) {
	sink := persisttest.New()
	e := NewEngine()
	e.AttachSink(sink)

	r, err := e.Request("t1", "alice", "AC-05 evidence refresh", testNow)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if _, err := e.Approve("t1", r.ID, "bob", testBundle(), testNow); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := e.Request("t1", "carol", "pending one", testNow); err != nil {
		t.Fatalf("request 2: %v", err)
	}

	// Rehydrate a fresh engine from the snapshots (boot path).
	snaps, err := sink.LoadSnapshots(context.Background(), "t1")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	e2 := NewEngine()
	if err := e2.Restore(snaps); err != nil {
		t.Fatalf("restore: %v", err)
	}
	got, ok := e2.Get("t1", r.ID)
	if !ok || got.Status != StatusExported || got.ApprovedBy != "bob" ||
		got.Bundle == nil || got.Bundle.ManifestSHA256 != "ee" {
		t.Fatalf("restored = %+v, ok=%v", got, ok)
	}
	// IDs continue past restored ones.
	r3, err := e2.Request("t1", "dave", "post-restore", testNow)
	if err != nil {
		t.Fatalf("post-restore request: %v", err)
	}
	if r3.ID == r.ID {
		t.Fatalf("id collision after restore: %s", r3.ID)
	}
	if list := e2.List("t1"); len(list) != 3 {
		t.Fatalf("list = %d, want 3", len(list))
	}
}
