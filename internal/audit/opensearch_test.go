package audit

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeIndexer records indexed events and can be made to fail.
type fakeIndexer struct {
	events []Event
	err    error
}

func (f *fakeIndexer) Index(_ context.Context, e Event) error {
	if f.err != nil {
		return f.err
	}
	f.events = append(f.events, e)
	return nil
}

func (f *fakeIndexer) Search(_ context.Context, tenantID, _ string, _ int) ([]Event, error) {
	return nil, nil
}

func TestAttachIndexerWriteThrough(t *testing.T) {
	st := NewStore()
	fi := &fakeIndexer{}
	st.AttachIndexer(fi)
	e := st.Append(Record{TenantID: "t1", Actor: "ops", Action: "case.reassign", EntityType: "case", EntityID: "C-1"})
	if len(fi.events) != 1 || fi.events[0].Hash != e.Hash {
		t.Fatalf("indexer got %+v, want the appended event", fi.events)
	}
}

func TestIndexWriteThroughFailSoft(t *testing.T) {
	var errs int32
	prev := OnError
	OnError = func(error) { atomic.AddInt32(&errs, 1) }
	defer func() { OnError = prev }()

	st := NewStore()
	st.AttachIndexer(&fakeIndexer{err: errors.New("opensearch down")})
	e := st.Append(Record{TenantID: "t1", Actor: "a", Action: "x", EntityType: "case", EntityID: "C-2"})
	if e.Seq != 1 || e.Hash == "" {
		t.Fatalf("hot path must succeed despite index failure: %+v", e)
	}
	if atomic.LoadInt32(&errs) != 1 {
		t.Fatalf("OnError not called for index failure")
	}
	if got := len(st.Search("t1", "", 10)); got != 1 {
		t.Fatalf("projection search must still see the event, got %d", got)
	}
}

func TestStoreSearchFallback(t *testing.T) {
	st := NewStore()
	st.Append(Record{TenantID: "t1", Actor: "ops-agent", Action: "case.reassign", EntityType: "case", EntityID: "C-9"})
	st.Append(Record{TenantID: "t1", Actor: "kyc-bot", Action: "kyc.approve", EntityType: "member", EntityID: "M-1"})
	st.Append(Record{TenantID: "t2", Actor: "ops-agent", Action: "case.close", EntityType: "case", EntityID: "C-1"})

	got := st.Search("t1", "REASSIGN", 10)
	if len(got) != 1 || got[0].Action != "case.reassign" {
		t.Fatalf("substring search: %+v", got)
	}
	if got := st.Search("t1", "", 10); len(got) != 2 {
		t.Fatalf("empty query must match all tenant events, got %d", len(got))
	}
	if got := st.Search("t1", "ops", 1); len(got) != 1 {
		t.Fatalf("limit not honoured: %d", len(got))
	}
	if got := st.Search("t2", "ops", 10); len(got) != 1 {
		t.Fatalf("tenant isolation: %d", len(got))
	}
}

// fakeOpenSearch serves HEAD/PUT/GET the way the real node does for the
// code paths OSIndexer exercises.
func fakeOpenSearch(t *testing.T, seen *map[string][]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		(*seen)[r.Method+" "+r.URL.Path] = body
		switch {
		case r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, "/audit-events"):
			w.WriteHeader(http.StatusNotFound) // force EnsureIndex to PUT the mapping
		case r.Method == http.MethodPut && r.URL.Path == "/audit-events":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"acknowledged":true}`))
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/_doc/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"result":"created"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/_search"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"hits":{"hits":[{"_source":{"seq":7,"tenant_id":"t1","actor":"ops","action":"case.reassign","entity_type":"case","entity_id":"C-9","at":"2026-01-01T00:00:00Z","prev_hash":"","hash":"abc"}}]}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
}

func TestOSIndexerEnsureIndexAndRoundTrip(t *testing.T) {
	seen := map[string][]byte{}
	srv := fakeOpenSearch(t, &seen)
	defer srv.Close()

	idx := NewOSIndexer(srv.URL)
	if err := idx.EnsureIndex(context.Background()); err != nil {
		t.Fatalf("EnsureIndex: %v", err)
	}
	mapping := string(seen["PUT /audit-events"])
	if !strings.Contains(mapping, `index.refresh_interval`) || !strings.Contains(mapping, `"search_text"`) {
		t.Fatalf("mapping body missing expected keys: %s", mapping)
	}

	e := Event{Seq: 7, TenantID: "t1", Actor: "ops", Action: "case.reassign", EntityType: "case", EntityID: "C-9"}
	if err := idx.Index(context.Background(), e); err != nil {
		t.Fatalf("Index: %v", err)
	}
	doc, ok := seen["PUT /audit-events/_doc/t1-7"]
	if !ok {
		t.Fatalf("document PUT not seen; requests: %v", keys(seen))
	}
	var roundTrip Event
	if err := json.Unmarshal(doc, &roundTrip); err != nil || roundTrip.EntityID != "C-9" {
		t.Fatalf("document body: %s err=%v", doc, err)
	}

	events, err := idx.Search(context.Background(), "t1", "reassign", 50)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(events) != 1 || events[0].Seq != 7 {
		t.Fatalf("Search decode: %+v", events)
	}
	// The request must be tenant-scoped with a seq-desc sort.
	q := string(seen["GET /audit-events/_search"])
	if !strings.Contains(q, `"tenant_id"`) || !strings.Contains(q, `"multi_match"`) || !strings.Contains(q, `"desc"`) {
		t.Fatalf("query body: %s", q)
	}
}

func TestOSIndexerErrorSurfaces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	defer srv.Close()
	idx := NewOSIndexer(srv.URL)
	if err := idx.Index(context.Background(), Event{TenantID: "t", Seq: 1}); err == nil {
		t.Fatal("non-2xx must surface as error (hot path stays fail-soft via OnError)")
	}
	if _, err := idx.Search(context.Background(), "t", "", 10); err == nil {
		t.Fatal("search error must surface so the handler can fall back")
	}
}

func TestSearchTextFlattensPayloads(t *testing.T) {
	e := Event{
		Actor: "ops", Action: "case.reassign",
		After: json.RawMessage(`{"assignee":"agent-1","nested":{"amount_kobo":123456789012345,"posted":true},"tags":["sla","breach"]}`),
	}
	txt := searchText(e)
	for _, want := range []string{"ops", "case.reassign", "agent-1", "123456789012345", "true", "sla", "breach"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("search_text %q missing %q", txt, want)
		}
	}
	// Non-JSON payloads contribute nothing and never error the write path.
	if got := searchText(Event{Actor: "a", After: json.RawMessage(`{broken`)}); got != "a    " && !strings.HasPrefix(got, "a ") {
		t.Fatalf("non-JSON payload must be tolerated, got %q", got)
	}
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
