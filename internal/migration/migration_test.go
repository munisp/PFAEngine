package migration

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeRepo is an in-memory migration.Repo capturing every write-through
// for assertions and backing Restore.
type fakeRepo struct {
	batches []Batch
	rows    []MapRow
	merges  []Merge
	err     error // injected failure: write-through must stay non-fatal
}

func (f *fakeRepo) SaveBatch(_ context.Context, b Batch) error {
	if f.err != nil {
		return f.err
	}
	f.batches = append(f.batches, b)
	return nil
}

func (f *fakeRepo) SaveRow(_ context.Context, r MapRow) error {
	if f.err != nil {
		return f.err
	}
	f.rows = append(f.rows, r)
	return nil
}

func (f *fakeRepo) SaveMerge(_ context.Context, m Merge) error {
	if f.err != nil {
		return f.err
	}
	f.merges = append(f.merges, m)
	return nil
}

func (f *fakeRepo) LoadAll(_ context.Context, tenant string) ([]Batch, []MapRow, []Merge, error) {
	var bs []Batch
	for _, b := range f.batches {
		if b.TenantID == tenant {
			bs = append(bs, b)
		}
	}
	var rs []MapRow
	for _, r := range f.rows {
		if r.TenantID == tenant {
			rs = append(rs, r)
		}
	}
	var ms []Merge
	for _, m := range f.merges {
		if m.TenantID == tenant {
			ms = append(ms, m)
		}
	}
	return bs, rs, ms, nil
}

func row(ref, member string) MapRow { return MapRow{SourceRef: ref, MemberID: member} }

func TestBatchLifecycle(t *testing.T) {
	e := NewEngine()
	b, err := e.CreateBatch("t1", "TRUSTFUND-LEGACY", "Q3 book", "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != "mig-1" || b.Status != BatchOpen || b.CreatedBy != "alice" {
		t.Fatalf("batch = %+v", b)
	}
	// Bulk add: valid rows staged.
	res, err := e.AddRows("t1", b.ID, []MapRow{row("TF-0001", "m-1"), row("TF-0002", "m-2")})
	if err != nil || res.Added != 2 {
		t.Fatalf("add = %+v, %v", res, err)
	}
	// Replay is idempotent: same refs counted as duplicates, not re-staged.
	res, err = e.AddRows("t1", b.ID, []MapRow{row("TF-0001", "m-1"), row("TF-0003", "m-3")})
	if err != nil || res.Added != 1 || res.Duplicates != 1 {
		t.Fatalf("replay = %+v, %v", res, err)
	}
	// Dual control: the creator cannot apply their own batch.
	if _, err = e.ApplyBatch("t1", b.ID, "alice"); !errors.Is(err, ErrDualControl) {
		t.Fatalf("creator apply err = %v", err)
	}
	// Dual control passes for a different applier.
	app, err := e.ApplyBatch("t1", b.ID, "bob")
	if err != nil || app.Applied != 3 {
		t.Fatalf("apply = %+v, %v", app, err)
	}
	got, _ := e.GetBatch("t1", b.ID)
	if got.Status != BatchApplied || got.AppliedBy != "bob" || got.AppliedAt == nil || got.RowsApplied != 3 {
		t.Fatalf("applied batch = %+v", got)
	}
	// Rows carry the applied stamp.
	rows, _ := e.ListRows("t1", b.ID)
	for _, r := range rows {
		if r.Status != RowApplied || r.AppliedAt == nil {
			t.Fatalf("row = %+v", r)
		}
	}
	// A second apply is a state error.
	if _, err = e.ApplyBatch("t1", b.ID, "carol"); !errors.Is(err, ErrBadState) {
		t.Fatalf("re-apply err = %v", err)
	}
	// Adds are closed on an applied batch.
	if _, err = e.AddRows("t1", b.ID, []MapRow{row("TF-0009", "m-9")}); !errors.Is(err, ErrBadState) {
		t.Fatalf("add post-apply err = %v", err)
	}
}

func TestAddRowsAllOrNothing(t *testing.T) {
	e := NewEngine()
	b, _ := e.CreateBatch("t1", "PREMIUM-ABS", "", "alice", "")
	res, err := e.AddRows("t1", b.ID, []MapRow{row("PA-1", "m-1"), {SourceRef: "PA-2"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rejected) != 1 || res.Rejected[0].Row != 2 {
		t.Fatalf("rejected = %+v", res.Rejected)
	}
	rows, _ := e.ListRows("t1", b.ID)
	if len(rows) != 0 {
		t.Fatalf("all-or-nothing violated: %+v", rows)
	}
	// In-submission duplicate refs reject the whole submission too.
	res, err = e.AddRows("t1", b.ID, []MapRow{row("PA-1", "m-1"), row("PA-1", "m-2")})
	if err != nil || len(res.Rejected) != 1 || res.Added != 0 {
		t.Fatalf("dup submission = %+v, %v", res, err)
	}
	if rows, _ := e.ListRows("t1", b.ID); len(rows) != 0 {
		t.Fatalf("rollback violated: %+v", rows)
	}
}

func TestMappingLookup(t *testing.T) {
	e := NewEngine()
	b, _ := e.CreateBatch("t1", "TRUSTFUND-LEGACY", "", "alice", "")
	e.AddRows("t1", b.ID, []MapRow{{SourceRef: "TF-1", MemberID: "m-1", RSAPIN: "PEN100"}})
	// Not yet applied: invisible to the dual-running lookup.
	if _, ok := e.MappingLookup("t1", "TF-1"); ok {
		t.Fatal("lookup before apply must not resolve")
	}
	if _, err := e.ApplyBatch("t1", b.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	m, ok := e.MappingLookup("t1", "TF-1")
	if !ok || m.MemberID != "m-1" || m.RSAPIN != "PEN100" {
		t.Fatalf("lookup = %+v, %v", m, ok)
	}
	// Tenant isolation.
	if _, ok := e.MappingLookup("t2", "TF-1"); ok {
		t.Fatal("cross-tenant lookup must not resolve")
	}
}

func TestMergeLifecycle(t *testing.T) {
	e := NewEngine()
	m, err := e.ProposeMerge("t1", "PEN100", "PEN100-DUP", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != MergeProposed || m.ProposedBy != "alice" {
		t.Fatalf("merge = %+v", m)
	}
	// Same-RSA and missing-field guards.
	if _, err = e.ProposeMerge("t1", "X", "X", "alice"); err == nil {
		t.Fatal("same-RSA merge must fail")
	}
	// One active merge per duplicate RSA.
	if _, err = e.ProposeMerge("t1", "PEN200", "PEN100-DUP", "carol"); !errors.Is(err, ErrActiveMergeExists) {
		t.Fatalf("second active merge err = %v", err)
	}
	// Dual control: proposer cannot approve.
	if _, err = e.ApproveMerge("t1", m.ID, "alice"); !errors.Is(err, ErrDualControl) {
		t.Fatalf("self-approve err = %v", err)
	}
	// Execute before approve is a state error.
	if _, _, err = e.ExecuteMerge("t1", m.ID); !errors.Is(err, ErrBadState) {
		t.Fatalf("execute pre-approve err = %v", err)
	}
	if _, err = e.ApproveMerge("t1", m.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	got, ins, err := e.ExecuteMerge("t1", m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != MergeExecuted || got.ExecutedAt == nil {
		t.Fatalf("executed merge = %+v", got)
	}
	wantRef := "RSAMERGE:t1:" + m.ID
	if ins.Ref != wantRef || got.LedgerRef != wantRef ||
		ins.PrimaryRSA != "PEN100" || ins.DuplicateRSA != "PEN100-DUP" {
		t.Fatalf("instruction = %+v", ins)
	}
	// Replay is idempotent: same instruction back.
	_, ins2, err := e.ExecuteMerge("t1", m.ID)
	if err != nil || ins2.Ref != wantRef {
		t.Fatalf("replay = %+v, %v", ins2, err)
	}
	if n := len(e.ListInstructions("t1")); n != 1 {
		t.Fatalf("instructions = %d", n)
	}
	// A completed merge frees the duplicate RSA for a new decision record.
	m2, err := e.ProposeMerge("t1", "PEN300", "PEN100-DUP", "carol")
	if err != nil {
		t.Fatal(err)
	}
	// Reject is dual-controlled and terminal.
	if _, err = e.RejectMerge("t1", m2.ID, "carol"); !errors.Is(err, ErrDualControl) {
		t.Fatalf("self-reject err = %v", err)
	}
	rj, err := e.RejectMerge("t1", m2.ID, "dave")
	if err != nil || rj.Status != MergeRejected {
		t.Fatalf("reject = %+v, %v", rj, err)
	}
	if _, err = e.ApproveMerge("t1", m2.ID, "dave"); !errors.Is(err, ErrBadState) {
		t.Fatalf("approve rejected err = %v", err)
	}
}

func TestWriteThroughNeverFatalAndRestore(t *testing.T) {
	repo := &fakeRepo{}
	e1 := NewEngine()
	e1.AttachRepo(repo)

	b, _ := e1.CreateBatch("t1", "TRUSTFUND-LEGACY", "Q3", "alice", "")
	e1.AddRows("t1", b.ID, []MapRow{{SourceRef: "TF-1", MemberID: "m-1", RSAPIN: "PEN100"}})
	if _, err := e1.ApplyBatch("t1", b.ID, "bob"); err != nil {
		t.Fatal(err)
	}
	m, _ := e1.ProposeMerge("t1", "PEN100", "PEN100-DUP", "alice")
	e1.ApproveMerge("t1", m.ID, "bob")
	if _, _, err := e1.ExecuteMerge("t1", m.ID); err != nil {
		t.Fatal(err)
	}
	// Injected repo failure must not break the hot path.
	repo.err = errors.New("db down")
	if _, err := e1.CreateBatch("t1", "PREMIUM-ABS", "", "alice", ""); err != nil {
		t.Fatalf("write-through failure leaked: %v", err)
	}
	repo.err = nil

	// DB-wins restore into a fresh engine.
	e2 := NewEngine()
	e2.AttachRepo(repo)
	if err := e2.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if !e2.Restored("t1") {
		t.Fatal("tenant not marked restored")
	}
	got, ok := e2.GetBatch("t1", b.ID)
	if !ok || got.Status != BatchApplied || got.AppliedBy != "bob" {
		t.Fatalf("restored batch = %+v", got)
	}
	lm, ok := e2.MappingLookup("t1", "TF-1")
	if !ok || lm.MemberID != "m-1" {
		t.Fatalf("restored mapping = %+v", lm)
	}
	gm, ok := e2.GetMerge("t1", m.ID)
	if !ok || gm.Status != MergeExecuted || gm.LedgerRef == "" {
		t.Fatalf("restored merge = %+v", gm)
	}
	if n := len(e2.ListInstructions("t1")); n != 1 {
		t.Fatalf("restored instructions = %d", n)
	}
	// Sequences advance past restored ids — no collision.
	b2, _ := e2.CreateBatch("t1", "PREMIUM-ABS", "", "alice", "")
	if !strings.HasPrefix(b2.ID, "mig-") || b2.ID == b.ID {
		t.Fatalf("restored id sequence = %s", b2.ID)
	}
	m2, _ := e2.ProposeMerge("t1", "PEN200", "PEN200-DUP", "alice")
	if m2.ID == m.ID {
		t.Fatalf("restored merge id sequence = %s", m2.ID)
	}
}

func TestRestoreNilRepoNoop(t *testing.T) {
	e := NewEngine()
	if err := e.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	if e.Restored("t1") {
		t.Fatal("nil repo restore must not mark restored")
	}
}
