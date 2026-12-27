package audit

// Wave 31: hermetic tests for the BulkAccumulator (fake _bulk server)
// and the reindex/shared-sizing contract. No live OpenSearch needed.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeBulk serves POST /_bulk, counting round-trips and docs per
// NDJSON body. fail makes every _bulk answer 500.
type fakeBulk struct {
	srv    *httptest.Server
	calls  *int32
	docs   *int32
	fail   atomic.Bool
	lastID atomic.Value // last doc id seen (string)
}

func newFakeBulk(t *testing.T) *fakeBulk {
	t.Helper()
	f := &fakeBulk{calls: new(int32), docs: new(int32)}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/_bulk" {
			atomic.AddInt32(f.calls, 1)
			if f.fail.Load() {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			body, _ := io.ReadAll(r.Body)
			lines := strings.Split(strings.TrimSpace(string(body)), "\n")
			n := len(lines) / 2 // action line + doc line per op
			atomic.AddInt32(f.docs, int32(n))
			// Capture the first action line's _id for assertions.
			var action map[string]map[string]any
			if err := json.Unmarshal([]byte(lines[0]), &action); err == nil {
				if idx, ok := action["index"]; ok {
					if id, ok := idx["_id"].(string); ok {
						f.lastID.Store(id)
					}
				}
			}
			items := make([]map[string]any, 0, n)
			for i := 0; i < n; i++ {
				items = append(items, map[string]any{"index": map[string]any{"_id": fmt.Sprintf("d-%d", i), "status": 201}})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": false, "items": items})
			return
		}
		http.Error(w, "no route", http.StatusNotFound)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func newAccumulator(f *fakeBulk, maxDocs int, flushEvery time.Duration) *BulkAccumulator {
	idx := NewOSIndexer(f.srv.URL)
	return &BulkAccumulator{inner: idx, maxDocs: maxDocs, flushEvery: flushEvery}
}

func TestBulkSizeTriggerFlushesOnce(t *testing.T) {
	f := newFakeBulk(t)
	b := newAccumulator(f, 3, time.Minute) // timer must not fire
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := b.Index(ctx, Event{TenantID: "t1", Seq: uint64(i + 1), Actor: "ops"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := atomic.LoadInt32(f.calls); got != 1 {
		t.Fatalf("_bulk calls = %d, want 1 (size trigger)", got)
	}
	if got := atomic.LoadInt32(f.docs); got != 3 {
		t.Fatalf("bulk docs = %d, want 3", got)
	}
	if id, _ := f.lastID.Load().(string); id != "t1-1" {
		t.Fatalf("first bulk doc id = %q, want t1-1 (deterministic docID)", id)
	}
	if docs, calls := b.Stats(); docs != 3 || calls != 1 {
		t.Fatalf("Stats = %d docs/%d calls, want 3/1", docs, calls)
	}
}

func TestBulkTimerTriggerFlushes(t *testing.T) {
	f := newFakeBulk(t)
	b := newAccumulator(f, 100, 30*time.Millisecond)
	if err := b.Index(context.Background(), Event{TenantID: "t1", Seq: 9, Actor: "ops"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for atomic.LoadInt32(f.calls) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := atomic.LoadInt32(f.calls); got != 1 {
		t.Fatalf("_bulk calls = %d, want 1 (timer trigger)", got)
	}
	if got := atomic.LoadInt32(f.docs); got != 1 {
		t.Fatalf("bulk docs = %d, want 1", got)
	}
}

// A failed flush re-queues its docs: the next successful flush carries
// them (nothing lost between the failure and recovery).
func TestBulkFailureRequeuesDocs(t *testing.T) {
	f := newFakeBulk(t)
	b := newAccumulator(f, 2, time.Minute)
	ctx := context.Background()
	f.fail.Store(true)
	if err := b.Index(ctx, Event{TenantID: "t1", Seq: 1}); err != nil {
		t.Fatalf("buffering below maxDocs must not flush: %v", err)
	}
	if err := b.Index(ctx, Event{TenantID: "t1", Seq: 2}); err == nil {
		t.Fatal("size-trigger flush must surface the _bulk failure")
	}
	// Docs re-queued; buffer holds both. Recover and flush.
	f.fail.Store(false)
	if err := b.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(f.docs); got != 2 {
		t.Fatalf("docs after recovery flush = %d, want 2 (re-queued)", got)
	}
	if docs, calls := b.Stats(); docs != 2 || calls != 2 {
		t.Fatalf("Stats = %d docs/%d calls, want 2/2", docs, calls)
	}
}

// Close drains the buffer; after Close, Index degrades to the direct
// per-event path (nothing dropped during the drain window).
func TestBulkCloseDrainsThenDirect(t *testing.T) {
	f := newFakeBulk(t)
	b := newAccumulator(f, 100, time.Minute)
	ctx := context.Background()
	if err := b.Index(ctx, Event{TenantID: "t1", Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(f.docs); got != 1 {
		t.Fatalf("docs after Close = %d, want 1 (drained)", got)
	}
	// Post-close Index uses the direct _doc path; the fake 404s it, so
	// the error must surface (fail-soft is the caller's contract).
	if err := b.Index(ctx, Event{TenantID: "t1", Seq: 2}); err == nil {
		t.Fatal("post-close Index must hit the direct path (fake 404s /_doc)")
	}
}

// Store-level integration: batched write-through keeps the fail-soft
// hot-path contract — Append succeeds while OpenSearch is down and the
// WORM chain stays authoritative.
func TestStoreBulkWriteThroughFailSoft(t *testing.T) {
	var errs int32
	prev := OnError
	OnError = func(error) { atomic.AddInt32(&errs, 1) }
	defer func() { OnError = prev }()

	f := newFakeBulk(t)
	f.fail.Store(true)
	b := newAccumulator(f, 2, time.Minute)
	st := NewStore()
	st.AttachIndexer(b)
	e1 := st.Append(Record{TenantID: "t1", Actor: "a", Action: "x", EntityType: "case", EntityID: "C-1"})
	e2 := st.Append(Record{TenantID: "t1", Actor: "a", Action: "x", EntityType: "case", EntityID: "C-2"})
	if e1.Seq != 1 || e2.Seq != 2 || e2.Hash == "" {
		t.Fatalf("hot path must succeed despite bulk failure: %+v %+v", e1, e2)
	}
	if atomic.LoadInt32(&errs) == 0 {
		t.Fatal("OnError must observe the failed size-trigger flush")
	}
	if got := st.Events(); len(got) != 2 {
		t.Fatalf("chain must hold both events, got %d", len(got))
	}
}

// Reindex with batchSize 0 resolves the shared AUDIT_BULK_MAX_DOCS
// sizing (Wave 31): 5 events at max_docs=2 = 3 _mget round-trips.
func TestReindexUsesSharedBulkSizing(t *testing.T) {
	t.Setenv("AUDIT_BULK_MAX_DOCS", "2")
	var mgetCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/_mget"):
			atomic.AddInt32(&mgetCalls, 1)
			body, _ := io.ReadAll(r.Body)
			var req struct {
				IDs []string `json:"ids"`
			}
			_ = json.Unmarshal(body, &req)
			docs := make([]map[string]any, 0, len(req.IDs))
			for _, id := range req.IDs {
				docs = append(docs, map[string]any{"_id": id, "found": false})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"docs": docs})
		case r.Method == http.MethodPost && r.URL.Path == "/_bulk":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"errors":false,"items":[]}`))
		default:
			http.Error(w, "no route", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st := NewStore()
	for i := 0; i < 5; i++ {
		st.Append(Record{TenantID: "t1", Actor: "a", Action: "x", EntityType: "case", EntityID: "C"})
	}
	rep, err := st.Reindex(context.Background(), NewOSIndexer(srv.URL), 0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Scanned != 5 || rep.Indexed != 5 {
		t.Fatalf("report = %+v, want scanned=5 indexed=5", rep)
	}
	if got := atomic.LoadInt32(&mgetCalls); got != 3 {
		t.Fatalf("_mget calls = %d, want 3 (batch size 2 from AUDIT_BULK_MAX_DOCS)", got)
	}
}

func TestBulkEnvParsingFailClosed(t *testing.T) {
	t.Setenv("AUDIT_BULK_MAX_DOCS", "garbage")
	if got := DefaultBulkMaxDocs(); got != ReindexBatchSize {
		t.Fatalf("DefaultBulkMaxDocs on malformed env = %d, want %d", got, ReindexBatchSize)
	}
	t.Setenv("AUDIT_BULK_MAX_DOCS", "50")
	if got := DefaultBulkMaxDocs(); got != 50 {
		t.Fatalf("DefaultBulkMaxDocs = %d, want 50", got)
	}
	t.Setenv("AUDIT_BULK_FLUSH_INTERVAL", "junk")
	if got := envDuration("AUDIT_BULK_FLUSH_INTERVAL", defaultBulkFlushInterval); got != 2*time.Second {
		t.Fatalf("flush interval on malformed env = %s, want 2s", got)
	}
}

// Flush of an empty accumulator is a no-op (no _bulk round-trip).
func TestBulkFlushEmptyNoop(t *testing.T) {
	f := newFakeBulk(t)
	b := newAccumulator(f, 2, time.Minute)
	if err := b.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(f.calls); got != 0 {
		t.Fatalf("empty flush issued %d _bulk calls, want 0", got)
	}
}
