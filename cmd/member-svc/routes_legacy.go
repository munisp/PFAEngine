package main

// routes_legacy.go — Wave 10 (Track C): staff ops route for legacy
// entitlement ingestion (POST /api/v1/ops/legacy-ingest).
//
// The G10 consolidated retirement view (GET
// /api/v1/members/{id}/retirement-view) reads the legacy ViewStore; Wave
// 9 shipped the store and view but no ingestion path, so the view was
// always empty. This route is the batch ingestion tooling: the
// AES/CPFA/ABS migration extracts and the pre-2004 NSITF credit register
// are posted here as CSV (Content-Type: text/csv), JSONL
// (application/x-ndjson), or a JSON envelope (application/json, default):
//
//	{"rows":[{"source_ref":"AES-2024-0001","member_id":"p-123",
//	          "kind":"entitlement","scheme":"AES","amount_kobo":25000000,
//	          "note":"AES balance confirmed by custodian 2024-12"},
//	         {"source_ref":"NSITF-2004-0001","member_id":"p-123",
//	          "kind":"nsitf_credit","amount_kobo":1200000,
//	          "period_end":"2004-05-31"}]}
//
// Semantics (internal/legacy/ingest.go): all-or-nothing validation (any
// invalid row → 422 with per-row errors and NOTHING applied), idempotent
// by (tenant, source_ref) — a replayed batch is a duplicate no-op, never
// a double-credit. View semantics are untouched: the route only appends
// entitlement lines / NSITF credits to the read model.
//
// Auth: staff only (requireStaff on the verified claims).

import (
	"errors"
	"net/http"
	"strings"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/legacy"
)

// legacyIngester applies ingestion batches to the one-view read model
// with per-tenant source_ref idempotency. Package-level like legacyViews
// (tests reset both together).
var legacyIngester = legacy.NewIngester(legacyViews)

// legacyIngest handles POST /api/v1/ops/legacy-ingest (staff).
func (d *deps) legacyIngest(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)

	var rows []legacy.IngestRow
	var err error
	switch ct := strings.ToLower(strings.Split(r.Header.Get("Content-Type"), ";")[0]); strings.TrimSpace(ct) {
	case "text/csv":
		rows, err = legacy.ParseIngestCSV(r.Body)
	case "application/x-ndjson", "application/jsonl":
		rows, err = legacy.ParseIngestJSONL(r.Body)
	default: // application/json envelope
		var in struct {
			Rows []legacy.IngestRow `json:"rows"`
		}
		if derr := decode(r, &in); derr != nil {
			err = derr
		} else if len(in.Rows) == 0 {
			err = errors.New("rows is required (non-empty batch)")
		} else {
			rows = in.Rows
		}
	}
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_BATCH", err)
		return
	}

	res := legacyIngester.Ingest(tenant, rows)
	if len(res.Rejected) > 0 {
		// All-or-nothing: nothing was applied; fix the batch and replay.
		httpsrv.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":    "INGEST_REJECTED",
			"message":  "batch rejected: no rows were applied",
			"rejected": res.Rejected,
		})
		return
	}
	if d.audit != nil && res.Applied > 0 {
		d.audit.Append(audit.Record{TenantID: tenant, Actor: actorOf(r),
			Action: "legacy.ingest.applied", EntityType: "legacy_view", EntityID: tenant,
			After: map[string]any{"applied": res.Applied, "duplicates": res.Duplicates}})
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"tenant":     tenant,
		"applied":    res.Applied,
		"duplicates": res.Duplicates,
	})
}
