package main

// reindex.go — Wave 26: POST /v1/audit/reindex (staff) — the
// OpenSearch repair path (docs/OPENSEARCH-LIVE.md "Gaps — no
// reindex/replay", now closed).
//
// Events appended while OpenSearch is down are never indexed (the
// write-through is fail-soft by contract), so the search projection
// diverges from the WORM chain. This route walks the authoritative
// chain — the durable audit_event table via the attached Repo — and
// re-bulk-indexes the missing documents (idempotent by event id,
// batched; see audit.Store.Reindex). It reports {tenants, scanned,
// indexed, already_present}; a re-run on a complete index indexes
// nothing.
//
// Staff-gated via verified claims (RequireAuth at the mount — the
// audit service otherwise trusts the api-gateway edge, which strips and
// rewrites identity headers from verified tokens). Fail-soft: when
// OPENSEARCH_URL is unset the route answers 503 and the chain stays
// authoritative.

import (
	"errors"
	"net/http"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
)

// reindexHandler serves POST /v1/audit/reindex. osIdx is nil when
// OpenSearch is not configured (OPENSEARCH_URL unset or EnsureIndex
// failed at boot) — fail-soft 503.
func reindexHandler(aud *audit.Store, osIdx *audit.OSIndexer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !authn.ClaimsOf(r).HasStaffRole() {
			appx.Err(w, http.StatusForbidden, "FORBIDDEN",
				errors.New("staff role required"))
			return
		}
		if osIdx == nil {
			appx.Err(w, http.StatusServiceUnavailable, "OPENSEARCH_UNCONFIGURED",
				errors.New("OPENSEARCH_URL unset or unreachable — the durable WORM chain stays authoritative; reindex is unavailable"))
			return
		}
		// batchSize 0 = the shared AUDIT_BULK_MAX_DOCS sizing
		// (DefaultBulkMaxDocs, fallback audit.ReindexBatchSize) — the
		// repair path and the Wave-31 hot-path bulk accumulator agree.
		rep, err := aud.Reindex(r.Context(), osIdx, 0)
		if err != nil {
			appx.Err(w, http.StatusBadGateway, "REINDEX_FAILED", err)
			return
		}
		appx.JSON(w, http.StatusOK, rep)
	}
}
