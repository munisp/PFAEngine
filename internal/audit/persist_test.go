package audit

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
)

// fakeRepo is an in-memory audit.Repo with the same serialization contract
// as the Postgres implementation (Append is atomic under one mutex, so
// chains can never fork).
type fakeRepo struct {
	mu     sync.Mutex
	chains map[string][]Event
	next   uint64

	appendErr error                           // injected failure (degraded-mode test)
	tamper    func(tenant string, seq uint64) // test hook: mutate a stored row
}

func newFakeRepo() *fakeRepo { return &fakeRepo{chains: map[string][]Event{}} }

func (f *fakeRepo) Append(_ context.Context, e Event) (Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.appendErr != nil {
		return e, f.appendErr
	}
	ch := f.chains[e.TenantID]
	tip := ""
	if len(ch) > 0 {
		tip = ch[len(ch)-1].Hash
	}
	f.next++
	e.Seq = f.next
	e.PrevHash = tip
	e.Hash = computeHash(tip, &e)
	f.chains[e.TenantID] = append(ch, e)
	if f.tamper != nil {
		f.tamper(e.TenantID, e.Seq)
	}
	return e, nil
}

func (f *fakeRepo) LoadChain(_ context.Context, tenantID string) ([]Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Event{}, f.chains[tenantID]...), nil
}

func (f *fakeRepo) LoadEventsAfter(_ context.Context, tenantID string, afterSeq uint64) ([]Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Event
	for _, e := range f.chains[tenantID] {
		if e.Seq > afterSeq {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeRepo) Tenants(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for t := range f.chains {
		out = append(out, t)
	}
	sort.Strings(out)
	return out, nil
}

func TestAttachWriteThrough(t *testing.T) {
	repo := newFakeRepo()
	s := NewStore()
	s.AttachRepo(repo)
	e1 := s.Append(Record{TenantID: "t1", Actor: "a", Action: "create", EntityType: "x", EntityID: "1", After: map[string]any{"k": 1}})
	e2 := s.Append(Record{TenantID: "t1", Actor: "a", Action: "update", EntityType: "x", EntityID: "1", After: map[string]any{"k": 2}})
	// Durable store is authoritative: repo assigned seq + links.
	if e1.Seq == 0 || e2.Seq <= e1.Seq || e2.PrevHash != e1.Hash {
		t.Fatalf("bad durable links: %+v / %+v", e1, e2)
	}
	if err := s.Verify(); err != nil {
		t.Fatal(err)
	}
	chain, _ := repo.LoadChain(context.Background(), "t1")
	events := s.Events()
	if len(chain) != 2 || len(events) != 2 ||
		chain[0].Hash != events[0].Hash || chain[0].Seq != events[0].Seq ||
		chain[1].Hash != events[1].Hash || chain[1].Seq != events[1].Seq {
		t.Fatalf("durable chain and projection diverged: %+v", chain)
	}
	if tenant, seq, err := s.VerifyDB(context.Background()); err != nil {
		t.Fatalf("VerifyDB: %v (tenant=%s seq=%d)", err, tenant, seq)
	}
}

func TestBootRestoreNoDuplication(t *testing.T) {
	repo := newFakeRepo()
	boot := NewStore()
	boot.AttachRepo(repo)
	for i := 0; i < 5; i++ {
		boot.Append(Record{TenantID: "t1", Actor: "svc", Action: "a", EntityType: "x", EntityID: fmt.Sprint(i), After: i})
	}
	boot.Append(Record{TenantID: "t2", Actor: "svc", Action: "a", EntityType: "x", EntityID: "0"})

	// Simulate a restart: fresh projection over the same durable store.
	s := NewStore()
	s.AttachRepo(repo)
	n, err := s.RestoreAll(context.Background())
	if err != nil || n != 6 {
		t.Fatalf("RestoreAll: n=%d err=%v", n, err)
	}
	// Idempotent: no duplication into memory.
	n2, _ := s.RestoreAll(context.Background())
	if n2 != 0 || len(s.Events()) != 6 {
		t.Fatalf("restore duplicated events: n2=%d events=%d", n2, len(s.Events()))
	}
	if err := s.Verify(); err != nil {
		t.Fatalf("restored projection must verify: %v", err)
	}
	// New appends continue the durable chain from the DB tip.
	chain, _ := repo.LoadChain(context.Background(), "t1")
	e := s.Append(Record{TenantID: "t1", Actor: "svc", Action: "a", EntityType: "x", EntityID: "5"})
	if e.PrevHash != chain[len(chain)-1].Hash {
		t.Fatalf("append after restore forked: prev=%s tip=%s", e.PrevHash, chain[len(chain)-1].Hash)
	}
	if err := s.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyDBDetectsTamper(t *testing.T) {
	repo := newFakeRepo()
	s := NewStore()
	s.AttachRepo(repo)
	s.Append(Record{TenantID: "t1", Actor: "a", Action: "c", EntityType: "x", EntityID: "1", After: 1})
	s.Append(Record{TenantID: "t1", Actor: "a", Action: "c", EntityType: "x", EntityID: "2", After: 2})
	// Tamper with the durable row (payload change must not recompute hash).
	repo.mu.Lock()
	repo.chains["t1"][0].After = []byte(`"tampered"`)
	repo.mu.Unlock()
	tenant, seq, err := s.VerifyDB(context.Background())
	if err == nil || !errors.Is(err, ErrChainBroken) {
		t.Fatalf("expected chain break detection, got %v", err)
	}
	if tenant != "t1" || seq == 0 {
		t.Fatalf("bad tamper coordinates: tenant=%s seq=%d", tenant, seq)
	}
}

func TestConcurrentAppendNoFork(t *testing.T) {
	repo := newFakeRepo()
	// Two "services" sharing one tenant chain.
	a, b := NewStore(), NewStore()
	a.AttachRepo(repo)
	b.AttachRepo(repo)
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st := a
			if i%2 == 1 {
				st = b
			}
			st.Append(Record{TenantID: "t1", Actor: "svc", Action: "a", EntityType: "x", EntityID: fmt.Sprint(i)})
		}(i)
	}
	wg.Wait()
	// Durable chain must be fork-free: 40 events, links intact.
	tenant, seq, err := a.VerifyDB(context.Background())
	if err != nil {
		t.Fatalf("VerifyDB: %v (tenant=%s seq=%d)", err, tenant, seq)
	}
	chain, _ := repo.LoadChain(context.Background(), "t1")
	if len(chain) != 40 {
		t.Fatalf("want 40 durable events, got %d", len(chain))
	}
	// Both projections converge after a final refresh and verify.
	for _, st := range []*Store{a, b} {
		if _, err := st.Restore(context.Background(), "t1"); err != nil {
			t.Fatal(err)
		}
		if len(st.Events()) != 40 {
			t.Fatalf("projection has %d events, want 40", len(st.Events()))
		}
		if err := st.Verify(); err != nil {
			t.Fatalf("converged projection broken: %v", err)
		}
	}
}

func TestDegradedModeOnRepoFailure(t *testing.T) {
	repo := newFakeRepo()
	repo.appendErr = errors.New("db down")
	var mu sync.Mutex
	var errs []error
	prev := OnError
	OnError = func(err error) { mu.Lock(); errs = append(errs, err); mu.Unlock() }
	defer func() { OnError = prev }()

	s := NewStore()
	s.AttachRepo(repo)
	e := s.Append(Record{TenantID: "t1", Actor: "a", Action: "c", EntityType: "x", EntityID: "1"})
	// Hot path never breaks: the event is appended to the local chain.
	if e.Hash == "" || len(s.Events()) != 1 {
		t.Fatalf("degraded append lost event: %+v", e)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(errs) == 0 {
		t.Fatal("write-through failure must be reported via OnError")
	}
}

func TestExportDualControlFromDurableChain(t *testing.T) {
	repo := newFakeRepo()
	s := NewStore()
	s.AttachRepo(repo)
	s.Append(Record{TenantID: "t1", Actor: "a", Action: "c", EntityType: "x", EntityID: "1"})
	s.Append(Record{TenantID: "t2", Actor: "a", Action: "c", EntityType: "x", EntityID: "1"})
	if _, err := s.Export("t1", "s1", "s1"); err != ErrDualControl {
		t.Fatal("expected dual control error")
	}
	out, err := s.Export("t1", "s1", "s2")
	if err != nil || len(out) != 1 || out[0].TenantID != "t1" {
		t.Fatalf("durable export failed: %v %+v", err, out)
	}
	// Export reads the durable store, not the projection.
	repo.mu.Lock()
	repo.chains["t1"] = append(repo.chains["t1"], repo.chains["t1"][0])
	repo.mu.Unlock()
	out, _ = s.Export("t1", "s1", "s2")
	if len(out) != 2 {
		t.Fatalf("export must source the durable chain, got %d events", len(out))
	}
}

func TestDetachRestoresInMemoryMode(t *testing.T) {
	s := NewStore()
	s.AttachRepo(nil)
	e := s.Append(Record{TenantID: "t1", Actor: "a", Action: "c", EntityType: "x", EntityID: "1"})
	if e.Seq != 1 || e.PrevHash != "" {
		t.Fatalf("in-memory chain must be per-tenant rooted: %+v", e)
	}
	if err := s.Verify(); err != nil {
		t.Fatal(err)
	}
}
