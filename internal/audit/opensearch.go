package audit

// OpenSearch search adapter (live-verification wave): the audit chain is
// the workload deploy/tuning/opensearch.yml sizes for ("log/audit search
// over service logs and domain events"). The WORM chain + Postgres remain
// authoritative — OpenSearch is a fail-soft, eventually-consistent SEARCH
// index written through in parallel, exactly like the Repo write-through
// in persist.go:
//
//   - cmd/audit attaches an Indexer (AttachIndexer) when OPENSEARCH_URL is
//     set; EnsureIndex creates the `audit-events` index with the mapping
//     below (matches the tuning file's audit-* template guidance: 30s
//     refresh_interval, best_compression is left to the template).
//   - Append indexes the event after the chain append; an index failure is
//     reported via OnError and never breaks the hot path (same convention
//     as the Repo write-through).
//   - GET /v1/audit/search prefers OpenSearch when attached and falls back
//     to a substring scan over the in-memory projection (Search) when
//     OpenSearch is not configured or errors — mirroring the "prefer
//     OpenSearch, local engine otherwise" contract.
//
// Fail-soft means the durable chain and Export never depend on OpenSearch;
// divergence is bounded by the index refresh interval plus the next boot
// replay (operators can reindex from the durable chain — see
// docs/OPENSEARCH-LIVE.md).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultIndex is the OpenSearch index holding projected audit events.
// The name matches the audit-* template pattern in
// deploy/tuning/opensearch.yml.
const DefaultIndex = "audit-events"

// Indexer is the search write-through contract. The OpenSearch
// implementation is OSIndexer; tests use fakes/httptest.
type Indexer interface {
	Index(ctx context.Context, e Event) error
	Search(ctx context.Context, tenantID, query string, limit int) ([]Event, error)
}

// AttachIndexer wires a fail-soft search write-through: every subsequent
// Append also indexes the event. Indexing failures are reported via
// OnError and never fail the hot path (same convention as the Repo
// write-through in persist.go).
func (s *Store) AttachIndexer(idx Indexer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.indexer = idx
}

// indexLocked write-throughs e to the search index. Fail-soft: errors go
// to OnError, never to the caller. Callers hold s.mu (mirrors the Repo
// write-through, which also runs under the chain lock).
func (s *Store) indexLocked(e Event) {
	if s.indexer == nil {
		return
	}
	if err := s.indexer.Index(bgCtx(), e); err != nil {
		OnError(fmt.Errorf("search index write-through: %w", err))
	}
}

// Search scans the in-memory projection for events of tenantID matching
// query (case-insensitive substring over actor/action/entity_type/
// entity_id and the before/after payloads; empty query matches all),
// newest first, capped at limit. This is the fallback engine when no
// OpenSearch Indexer is attached — the same projection Export uses.
func (s *Store) Search(tenantID, query string, limit int) []Event {
	if limit <= 0 {
		limit = 50
	}
	q := strings.ToLower(query)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Event{}
	for i := len(s.events) - 1; i >= 0 && len(out) < limit; i-- {
		e := s.events[i]
		if e.TenantID != tenantID {
			continue
		}
		if q == "" || eventMatches(e, q) {
			out = append(out, e)
		}
	}
	return out
}

// eventMatches is the fallback-engine predicate: substring over the
// searchable fields (lowercase q precomputed by Search).
func eventMatches(e Event, q string) bool {
	return strings.Contains(strings.ToLower(e.Actor), q) ||
		strings.Contains(strings.ToLower(e.Action), q) ||
		strings.Contains(strings.ToLower(e.EntityType), q) ||
		strings.Contains(strings.ToLower(e.EntityID), q) ||
		strings.Contains(strings.ToLower(string(e.Before)), q) ||
		strings.Contains(strings.ToLower(string(e.After)), q)
}

// ---- OpenSearch implementation ----

// OSIndexer implements Indexer against a live OpenSearch node over plain
// HTTP (dev profile: security plugin disabled — see
// deploy/tuning/opensearch.yml; prod enables TLS + auth and only the
// BaseURL changes).
type OSIndexer struct {
	BaseURL   string // e.g. http://127.0.0.1:9200 (no trailing slash)
	IndexName string
	Client    *http.Client
}

// NewOSIndexer builds an indexer for baseURL with a bounded client: the
// write-through runs on the audit hot path, so a hung node must degrade
// (via OnError) instead of stalling Appends.
func NewOSIndexer(baseURL string) *OSIndexer {
	return &OSIndexer{
		BaseURL:   strings.TrimRight(baseURL, "/"),
		IndexName: DefaultIndex,
		Client:    &http.Client{Timeout: 5 * time.Second},
	}
}

// indexMapping is the index body EnsureIndex PUTs.
//
// Live-verification findings baked into this mapping (OpenSearch 2.19.1):
//
//   - action must be ANALYZED: as keyword, multi_match is exact-term-only
//     and "reassign" never matches "case.reassign". The standard analyzer
//     is not enough either — its tokenizer keeps dotted words as one
//     <ALPHANUM> token (hostname rule), so action/actor use the simple
//     analyzer (splits on non-letters). The .keyword subfield keeps exact
//     filters available.
//   - before/after are NOT flat_object: on 2.19.1 flat_object text queries
//     silently return zero hits for single tokens (its value analyzer is
//     null — _analyze on the subfield 500s; only full-string match and
//     wildcard/term queries work). Instead they are stored-but-not-indexed
//     objects and Index denormalizes their leaf values into search_text,
//     one simply-analyzed catch-all field that multi_match targets. This
//     also avoids mapping explosions from arbitrary domain payloads.
//   - entity_type/entity_id stay keyword: they are filter tokens, and
//     multi_match against a keyword field is an exact-term match, which is
//     what searching an entity id like "M-77" needs.
const indexMapping = `{
  "settings": {
    "index.refresh_interval": "30s",
    "index.number_of_shards": 1,
    "index.number_of_replicas": 0
  },
  "mappings": {
    "properties": {
      "seq":         {"type": "long"},
      "tenant_id":   {"type": "keyword"},
      "actor":       {"type": "text", "analyzer": "simple", "fields": {"keyword": {"type": "keyword", "ignore_above": 256}}},
      "action":      {"type": "text", "analyzer": "simple", "fields": {"keyword": {"type": "keyword", "ignore_above": 256}}},
      "entity_type": {"type": "keyword"},
      "entity_id":   {"type": "keyword"},
      "before":      {"type": "object", "enabled": false},
      "after":       {"type": "object", "enabled": false},
      "search_text": {"type": "text", "analyzer": "simple"},
      "consent_ref": {"type": "keyword"},
      "kyc_ref":     {"type": "keyword"},
      "at":          {"type": "date"},
      "prev_hash":   {"type": "keyword"},
      "hash":        {"type": "keyword"}
    }
  }
}`

// EnsureIndex creates the index with indexMapping when it does not exist
// (HEAD then PUT). Existing indices are left untouched — OpenSearch
// mappings are append-only and the chain metadata fields are stable.
func (o *OSIndexer) EnsureIndex(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, o.BaseURL+"/"+o.IndexName, nil)
	if err != nil {
		return err
	}
	resp, err := o.Client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("opensearch: HEAD /%s: status %d", o.IndexName, resp.StatusCode)
	}
	return o.put(ctx, o.BaseURL+"/"+o.IndexName, strings.NewReader(indexMapping))
}

// docID makes re-indexing idempotent: one durable event = one document.
func docID(e Event) string {
	return fmt.Sprintf("%s-%d", e.TenantID, e.Seq)
}

// searchText flattens the searchable surface of e into one string: the
// scalar fields plus every leaf value of the before/after payloads
// (recursively; numbers keep their exact literal). It backs the
// search_text catch-all field — see the indexMapping comment for why the
// payloads are not indexed as flat_object.
func searchText(e Event) string {
	var b strings.Builder
	b.WriteString(e.Actor)
	b.WriteByte(' ')
	b.WriteString(e.Action)
	b.WriteByte(' ')
	b.WriteString(e.EntityType)
	b.WriteByte(' ')
	b.WriteString(e.EntityID)
	flattenJSON(&b, e.Before)
	flattenJSON(&b, e.After)
	return b.String()
}

// flattenJSON appends the leaf scalar values of raw (a JSON payload) to b.
// Decode with UseNumber keeps kobo literals exact (same convention as
// canonicalJSON in audit.go). Non-JSON input contributes nothing — the
// index must never fail on a weird payload (fail-soft contract).
func flattenJSON(b *strings.Builder, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return
	}
	flattenValue(b, v)
}

func flattenValue(b *strings.Builder, v any) {
	switch t := v.(type) {
	case map[string]any:
		for _, x := range t {
			flattenValue(b, x)
		}
	case []any:
		for _, x := range t {
			flattenValue(b, x)
		}
	case string:
		b.WriteByte(' ')
		b.WriteString(t)
	case json.Number:
		b.WriteByte(' ')
		b.WriteString(t.String())
	case bool:
		b.WriteByte(' ')
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	}
}

// Index write-throughs one event. No refresh flag: visibility follows the
// index refresh_interval (30s, or an explicit _refresh in tests/dev).
func (o *OSIndexer) Index(ctx context.Context, e Event) error {
	// The document is the Event plus the denormalized search_text field;
	// encoding/json merges them because Event's fields are inlined.
	doc, err := json.Marshal(struct {
		Event
		SearchText string `json:"search_text"`
	}{Event: e, SearchText: searchText(e)})
	if err != nil {
		return err
	}
	return o.put(ctx, o.BaseURL+"/"+o.IndexName+"/_doc/"+docID(e), bytes.NewReader(doc))
}

// put issues a JSON PUT and rejects non-2xx with the response body.
func (o *OSIndexer) put(ctx context.Context, url string, body io.Reader) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("opensearch: PUT %s: status %d: %s", url, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// osSearchQuery is the tenant-scoped search body: a multi_match over the
// searchable fields when query is non-empty, match_all otherwise; always
// filtered to the tenant and ordered by durable seq descending.
func osSearchQuery(tenantID, query string, limit int) ([]byte, error) {
	must := any(map[string]any{"match_all": map[string]any{}})
	if query != "" {
		must = map[string]any{
			"multi_match": map[string]any{
				"query":  query,
				"fields": []string{"actor^2", "action^2", "entity_type", "entity_id", "search_text"},
			},
		}
	}
	return json.Marshal(map[string]any{
		"size": limit,
		"sort": []any{map[string]any{"seq": map[string]any{"order": "desc"}}},
		"query": map[string]any{
			"bool": map[string]any{
				"must":   must,
				"filter": []any{map[string]any{"term": map[string]any{"tenant_id": tenantID}}},
			},
		},
	})
}

// Search runs the tenant-scoped query and decodes hits back into Events.
func (o *OSIndexer) Search(ctx context.Context, tenantID, query string, limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 50
	}
	body, err := osSearchQuery(tenantID, query, limit)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.BaseURL+"/"+o.IndexName+"/_search", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("opensearch: search: status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 512)])))
	}
	var hits struct {
		Hits struct {
			Hits []struct {
				Source Event `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(raw, &hits); err != nil {
		return nil, fmt.Errorf("opensearch: decode search response: %w", err)
	}
	out := make([]Event, 0, len(hits.Hits.Hits))
	for _, h := range hits.Hits.Hits {
		out = append(out, h.Source)
	}
	return out, nil
}
