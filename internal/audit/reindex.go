package audit

// Wave 26: reindex/repair path for the OpenSearch search projection
// (docs/OPENSEARCH-LIVE.md "Gaps — no reindex/replay").
//
// The durable WORM chain (Postgres audit_event via the attached Repo, or
// the in-memory projection when no Repo is attached) is the source of
// truth; OpenSearch is a fail-soft, eventually-consistent SEARCH index.
// Events written during an OpenSearch outage are never indexed by the
// hot-path write-through, so the index diverges from the chain. Reindex
// closes that gap: it walks the durable chains in batches, asks
// OpenSearch which document ids are already present, and re-bulk-indexes
// only the missing ones. Idempotent by construction — the document id is
// the deterministic docID (tenant-seq), so a re-run is a no-op on an
// already-complete index and reports it honestly via already_present.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ReindexBatchSize is the default number of durable events checked per
// _mget/_bulk round-trip. Wave 31: it is also the fallback behind
// AUDIT_BULK_MAX_DOCS (DefaultBulkMaxDocs) so the repair path and the
// hot-path bulk accumulator share one bulk sizing knob.
const ReindexBatchSize = 200

// ReindexReport summarises one reindex pass.
type ReindexReport struct {
	// Tenants is the number of tenant chains walked.
	Tenants int `json:"tenants"`
	// Scanned is the number of durable events checked against the index.
	Scanned int `json:"scanned"`
	// Indexed is the number of events (re-)indexed in this pass (they
	// were missing from OpenSearch).
	Indexed int `json:"indexed"`
	// AlreadyPresent is the number of events whose document already
	// existed in the index (idempotent no-op).
	AlreadyPresent int `json:"already_present"`
}

// Reindex walks the authoritative chain(s) — the durable audit_event
// table via the attached Repo, else the in-memory projection — and
// re-bulk-indexes every event whose document is missing from the
// OpenSearch index. Batched (batchSize events per round-trip; when
// batchSize <= 0 it defaults to the shared AUDIT_BULK_MAX_DOCS sizing —
// DefaultBulkMaxDocs, fallback ReindexBatchSize) and idempotent by event
// document id.
// The WORM chain is never mutated. An OpenSearch failure surfaces as an
// error so the caller can report it (the route answers 502; the chain
// itself is unaffected — fail-soft).
func (s *Store) Reindex(ctx context.Context, idx *OSIndexer, batchSize int) (ReindexReport, error) {
	if idx == nil {
		return ReindexReport{}, fmt.Errorf("opensearch indexer not configured")
	}
	if batchSize <= 0 {
		batchSize = DefaultBulkMaxDocs()
	}
	events, tenants, err := s.chainSnapshot(ctx)
	if err != nil {
		return ReindexReport{}, err
	}
	rep := ReindexReport{Tenants: tenants}
	for start := 0; start < len(events); start += batchSize {
		batch := events[start:min(start+batchSize, len(events))]
		ids := make([]string, 0, len(batch))
		byID := make(map[string]Event, len(batch))
		for _, e := range batch {
			id := docID(e)
			ids = append(ids, id)
			byID[id] = e
		}
		present, err := idx.ExistingDocIDs(ctx, ids)
		if err != nil {
			return rep, fmt.Errorf("reindex: existence check: %w", err)
		}
		var missing []Event
		for _, id := range ids {
			if present[id] {
				rep.AlreadyPresent++
			} else {
				missing = append(missing, byID[id])
			}
		}
		if len(missing) > 0 {
			if err := idx.BulkIndex(ctx, missing); err != nil {
				return rep, fmt.Errorf("reindex: bulk index: %w", err)
			}
			rep.Indexed += len(missing)
		}
		rep.Scanned += len(batch)
	}
	return rep, nil
}

// chainSnapshot returns the authoritative events to reindex: every
// durable tenant chain (LoadChain per tenant) when a Repo is attached,
// else the in-memory projection. It also reports the tenant count.
// With a read replica attached (AttachReadRepo) the durable read goes
// there: LAG CAVEAT — events appended within the replication-lag window
// are re-picked on the next reindex run (the bulk index is idempotent by
// event id, so a snapshot that trails the primary is safe).
func (s *Store) chainSnapshot(ctx context.Context) ([]Event, int, error) {
	s.mu.Lock()
	repo := s.readRepoOr()
	s.mu.Unlock()
	if repo == nil {
		events := s.Events()
		seen := map[string]bool{}
		for _, e := range events {
			seen[e.TenantID] = true
		}
		return events, len(seen), nil
	}
	tenants, err := repo.Tenants(ctx)
	if err != nil {
		return nil, 0, err
	}
	var out []Event
	for _, t := range tenants {
		chain, err := repo.LoadChain(ctx, t)
		if err != nil {
			return nil, 0, fmt.Errorf("reindex: load chain tenant %s: %w", t, err)
		}
		out = append(out, chain...)
	}
	return out, len(tenants), nil
}

// ExistingDocIDs reports which of the given document ids already exist
// in the index (GET /{index}/_mget). It backs the idempotent reindex:
// only missing documents are re-bulk-indexed.
func (o *OSIndexer) ExistingDocIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	body, err := json.Marshal(map[string]any{"ids": ids})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		o.BaseURL+"/"+o.IndexName+"/_mget", bytes.NewReader(body))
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
		return nil, fmt.Errorf("opensearch: _mget: status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 512)])))
	}
	var res struct {
		Docs []struct {
			ID    string `json:"_id"`
			Found bool   `json:"found"`
		} `json:"docs"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("opensearch: decode _mget response: %w", err)
	}
	for _, d := range res.Docs {
		out[d.ID] = d.Found
	}
	return out, nil
}

// BulkIndex indexes events in one _bulk round-trip, keyed by the
// deterministic document id (docID — idempotent by event id, so a
// concurrent hot-path write-through or a re-run can never duplicate a
// document). The document body is the same Event+search_text projection
// the hot-path Index writes.
func (o *OSIndexer) BulkIndex(ctx context.Context, events []Event) error {
	if len(events) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, e := range events {
		meta, err := json.Marshal(map[string]any{
			"index": map[string]any{"_index": o.IndexName, "_id": docID(e)},
		})
		if err != nil {
			return err
		}
		doc, err := json.Marshal(struct {
			Event
			SearchText string `json:"search_text"`
		}{Event: e, SearchText: searchText(e)})
		if err != nil {
			return err
		}
		buf.Write(meta)
		buf.WriteByte('\n')
		buf.Write(doc)
		buf.WriteByte('\n')
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		o.BaseURL+"/_bulk", &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	resp, err := o.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("opensearch: _bulk: status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw[:min(len(raw), 512)])))
	}
	var res struct {
		Errors bool `json:"errors"`
		Items  []map[string]struct {
			ID     string          `json:"_id"`
			Status int             `json:"status"`
			Error  json.RawMessage `json:"error"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("opensearch: decode _bulk response: %w", err)
	}
	if res.Errors {
		for _, item := range res.Items {
			for _, r := range item {
				if r.Status/100 != 2 {
					return fmt.Errorf("opensearch: _bulk: doc %s: status %d: %s", r.ID, r.Status, strings.TrimSpace(string(r.Error)))
				}
			}
		}
		return fmt.Errorf("opensearch: _bulk: errors reported")
	}
	return nil
}
