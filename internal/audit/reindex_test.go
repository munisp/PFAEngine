package audit

// Wave 26 reindex tests (docs/OPENSEARCH-LIVE.md gap closure): a fake
// OpenSearch node backs the full/partial/idempotent matrix over
// Store.Reindex, plus the durable-chain (Repo) walk and error surfaces.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeReindexOS is a stateful fake OpenSearch node: it tracks which
// document ids exist in the index, answers _mget from that set, and
// applies _bulk index actions to it.
type fakeReindexOS struct {
	mu     sync.Mutex
	docs   map[string]bool
	bulkN  int // total docs accepted via _bulk
	mgetN  int // _mget round-trips
	failOn string
}

func newFakeReindexOS(t *testing.T, present ...string) (*httptest.Server, *fakeReindexOS) {
	t.Helper()
	st := &fakeReindexOS{docs: map[string]bool{}}
	for _, id := range present {
		st.docs[id] = true
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case st.failOn == "mget" && strings.HasSuffix(r.URL.Path, "/_mget"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/_mget"):
			var in struct {
				IDs []string `json:"ids"`
			}
			if err := json.Unmarshal(body, &in); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			st.mu.Lock()
			st.mgetN++
			var docs []map[string]any
			for _, id := range in.IDs {
				docs = append(docs, map[string]any{"_id": id, "found": st.docs[id]})
			}
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"docs": docs})
		case st.failOn == "bulk" && strings.HasSuffix(r.URL.Path, "/_bulk"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_bulk"):
			lines := strings.Split(strings.TrimSpace(string(body)), "\n")
			st.mu.Lock()
			var items []map[string]any
			for i := 0; i+1 < len(lines); i += 2 {
				var meta struct {
					Index struct {
						ID string `json:"_id"`
					} `json:"index"`
				}
				if err := json.Unmarshal([]byte(lines[i]), &meta); err != nil {
					st.mu.Unlock()
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				st.docs[meta.Index.ID] = true
				st.bulkN++
				items = append(items, map[string]any{
					"index": map[string]any{"_id": meta.Index.ID, "status": 200},
				})
			}
			st.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"took": 1, "errors": false, "items": items})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, st
}

// appendN appends n events for tenant and returns them (in-memory chain).
func appendN(st *Store, tenant string, n int) []Event {
	out := make([]Event, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, st.Append(Record{
			TenantID: tenant, Actor: "ops", Action: "case.reassign",
			EntityType: "case", EntityID: "C-" + tenant,
		}))
	}
	return out
}

func TestReindexFull(t *testing.T) {
	st := NewStore()
	appendN(st, "t1", 5)
	srv, os := newFakeReindexOS(t)
	rep, err := st.Reindex(context.Background(), NewOSIndexer(srv.URL), 2)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tenants != 1 || rep.Scanned != 5 || rep.Indexed != 5 || rep.AlreadyPresent != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if os.bulkN != 5 {
		t.Fatalf("bulk accepted %d docs, want 5", os.bulkN)
	}
	// Batched at 2: 5 events -> 3 _mget round-trips.
	if os.mgetN != 3 {
		t.Fatalf("_mget round-trips = %d, want 3", os.mgetN)
	}
	for id := range os.docs {
		if !strings.HasPrefix(id, "t1-") {
			t.Fatalf("unexpected doc id %q", id)
		}
	}
}

func TestReindexPartialOnlyMissing(t *testing.T) {
	st := NewStore()
	appendN(st, "t1", 4)
	// t1-1 and t1-3 are already indexed (survived the outage); 2 and 4
	// were appended during it.
	srv, os := newFakeReindexOS(t, "t1-1", "t1-3")
	rep, err := st.Reindex(context.Background(), NewOSIndexer(srv.URL), 200)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Scanned != 4 || rep.Indexed != 2 || rep.AlreadyPresent != 2 {
		t.Fatalf("report = %+v", rep)
	}
	if os.bulkN != 2 {
		t.Fatalf("bulk accepted %d docs, want exactly the 2 missing", os.bulkN)
	}
	for _, id := range []string{"t1-1", "t1-2", "t1-3", "t1-4"} {
		if !os.docs[id] {
			t.Fatalf("doc %s missing after reindex", id)
		}
	}
}

func TestReindexIdempotentRerun(t *testing.T) {
	st := NewStore()
	appendN(st, "t1", 3)
	srv, _ := newFakeReindexOS(t)
	idx := NewOSIndexer(srv.URL)
	first, err := st.Reindex(context.Background(), idx, 200)
	if err != nil {
		t.Fatal(err)
	}
	if first.Indexed != 3 || first.AlreadyPresent != 0 {
		t.Fatalf("first pass = %+v", first)
	}
	second, err := st.Reindex(context.Background(), idx, 200)
	if err != nil {
		t.Fatal(err)
	}
	if second.Scanned != 3 || second.Indexed != 0 || second.AlreadyPresent != 3 {
		t.Fatalf("re-run must be a no-op, got %+v", second)
	}
}

func TestReindexWalksDurableChains(t *testing.T) {
	repo := newFakeRepo()
	st := NewStore()
	st.AttachRepo(repo)
	appendN(st, "t1", 2)
	appendN(st, "t2", 3)
	srv, os := newFakeReindexOS(t)
	rep, err := st.Reindex(context.Background(), NewOSIndexer(srv.URL), 200)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tenants != 2 || rep.Scanned != 5 || rep.Indexed != 5 {
		t.Fatalf("durable-chain report = %+v", rep)
	}
	// Tenant-scoped document ids (docID = tenant-seq): both tenants' docs
	// landed, keyed by their own chain's seq.
	if len(os.docs) != 5 || !os.docs["t1-1"] {
		t.Fatalf("tenant doc ids = %v", os.docs)
	}
	sawT2 := false
	for id := range os.docs {
		if strings.HasPrefix(id, "t2-") {
			sawT2 = true
		}
	}
	if !sawT2 {
		t.Fatalf("t2 chain not indexed: %v", os.docs)
	}
}

func TestReindexErrorSurfaces(t *testing.T) {
	st := NewStore()
	appendN(st, "t1", 3)
	srv, os := newFakeReindexOS(t)
	os.failOn = "mget"
	if _, err := st.Reindex(context.Background(), NewOSIndexer(srv.URL), 200); err == nil {
		t.Fatal("mget failure must surface (route answers 502; chain unaffected)")
	}
	os.failOn = "bulk"
	if _, err := st.Reindex(context.Background(), NewOSIndexer(srv.URL), 200); err == nil {
		t.Fatal("bulk failure must surface")
	}
	// Nil indexer is a usage error, never a panic.
	if _, err := st.Reindex(context.Background(), nil, 200); err == nil {
		t.Fatal("nil indexer must error")
	}
}

func TestBulkIndexDocShape(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"took":1,"errors":false,"items":[{"index":{"_id":"t1-1","status":201}}]}`))
	}))
	defer srv.Close()
	idx := NewOSIndexer(srv.URL)
	e := Event{Seq: 1, TenantID: "t1", Actor: "ops", Action: "case.reassign",
		EntityType: "case", EntityID: "C-9",
		After: json.RawMessage(`{"amount_kobo":12500}`)}
	if err := idx.BulkIndex(context.Background(), []Event{e}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 2 {
		t.Fatalf("ndjson lines = %d, want meta+doc", len(lines))
	}
	if !strings.Contains(lines[0], `"_id":"t1-1"`) || !strings.Contains(lines[0], `"_index":"audit-events"`) {
		t.Fatalf("meta line = %s", lines[0])
	}
	if !strings.Contains(lines[1], `"search_text"`) || !strings.Contains(lines[1], "12500") {
		t.Fatalf("doc line missing search projection = %s", lines[1])
	}
}
