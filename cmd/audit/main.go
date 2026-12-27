// audit-service: WORM hash-chained store, nightly verification,
// dual-control PenCom export (§4, SC-02, NFR-05).
package main

import (
	"context"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/store"
)

func main() {
	aud := audit.NewStore()

	// Never silent: write-through failures (durable Repo AND the OpenSearch
	// search index below) are fail-soft by contract but must always hit the
	// log. Previously this was only wired inside the DATABASE_URL branch,
	// so in-memory dev mode dropped OpenSearch index errors without a trace
	// (found during live verification).
	audit.OnError = func(err error) { log.Printf("audit: write-through: %v", err) }

	// Wave 6 (durability): when DATABASE_URL is set the chain write-throughs
	// to the WORM audit_event table (tenant-scoped, fork-safe — see
	// internal/store/audit_repo.go) and the in-memory projection is
	// fast-forwarded from the durable chain on boot. Verification then runs
	// against the durable chains (VerifyDB — defence in depth behind the
	// WORM triggers); export reads the durable chain under dual control.
	var db *store.DB
	if dsn := appx.Env("DATABASE_URL", ""); dsn != "" {
		pool, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("audit: DATABASE_URL set but store.Open failed: %v", err)
		}
		defer pool.Close()
		db = pool
		aud.AttachRepo(store.NewAuditRepo(pool))
		if n, err := aud.RestoreAll(context.Background()); err != nil {
			// Never boot silent: the projection is degraded but the durable
			// chain is authoritative; VerifyDB/Export still read Postgres.
			log.Printf("audit: boot restore failed (projection degraded, VerifyDB still authoritative): %v", err)
		} else {
			log.Printf("audit: db: connected; restored %d durable events into the projection", n)
		}
	} else {
		log.Printf("audit: DATABASE_URL unset — in-memory WORM chain only (state evaporates on restart)")
	}

	// Wave 28 (docs/PG-HA.md): optional read-replica routing. When
	// READ_DATABASE_URL is set it points at a streaming read replica and a
	// SECOND pool is opened for the read-only, lag-tolerant paths only:
	// VerifyDB (POST /v1/audit/verify), Export (POST /v1/audit/export) and
	// the reindex chain snapshot (POST /v1/audit/reindex read side).
	// LAG CAVEAT: those reads may trail the primary by the replication
	// lag. The WORM chain write-through (Append) and the projection
	// fast-forward (Restore/refresh — the search fallback) stay on the
	// primary pool: never route writes or read-your-own-write paths here.
	// READ_DATABASE_URL unset => read paths share the primary repo
	// (fallback-safe; single-DSN deployments are unaffected).
	if rdsn := appx.Env("READ_DATABASE_URL", ""); rdsn != "" {
		if db == nil {
			// A replica without a primary write repo makes no sense:
			// writes would be in-memory while durable reads hit Postgres.
			log.Printf("audit: READ_DATABASE_URL ignored — DATABASE_URL unset (in-memory mode)")
		} else {
			rpool, err := store.Open(context.Background(), rdsn)
			if err != nil {
				log.Fatalf("audit: READ_DATABASE_URL set but store.Open failed: %v", err)
			}
			defer rpool.Close()
			aud.AttachReadRepo(store.NewAuditRepo(rpool))
			log.Printf("audit: READ_DATABASE_URL set — read-only verify/export/reindex reads routed to the read replica (replication-lag tolerant)")
		}
	}

	// Search write-through (internal/audit/opensearch.go): when
	// OPENSEARCH_URL is set, appended events are indexed into OpenSearch in
	// parallel (fail-soft — chain append never blocks on it) and
	// GET /v1/audit/search prefers it. Without it the endpoint searches the
	// in-memory projection. The WORM chain stays authoritative either way.
	//
	// Wave 31: the write-through is batched — the BulkAccumulator
	// (internal/audit/bulk.go) flushes _bulk requests on size/time
	// triggers (AUDIT_BULK_MAX_DOCS default 200, AUDIT_BULK_FLUSH_INTERVAL
	// default 2s) instead of one HTTP PUT per event, and is flushed once
	// more on shutdown. Durability is unchanged: the WORM chain is the
	// source of truth and the reindex repair path (POST /v1/audit/reindex)
	// closes any crash window (≤ flush interval of pending docs).
	var indexer audit.Indexer
	var osIndexer *audit.OSIndexer // concrete handle for the Wave 26 reindex route
	var bulk *audit.BulkAccumulator
	if url := appx.Env("OPENSEARCH_URL", ""); url != "" {
		osIdx := audit.NewOSIndexer(url)
		if err := osIdx.EnsureIndex(context.Background()); err != nil {
			// Degraded, not fatal: writes continue to the chain and search
			// falls back to the in-memory projection.
			log.Printf("audit: OPENSEARCH_URL set but EnsureIndex failed: %v (search falls back to projection)", err)
		} else {
			bulk = audit.NewBulkAccumulatorFromEnv(osIdx)
			aud.AttachIndexer(bulk)
			indexer = bulk
			osIndexer = osIdx
			log.Printf("audit: opensearch: batched write-through to %s index %s (bulk max_docs=%d)", url, osIdx.IndexName, audit.DefaultBulkMaxDocs())
		}
	}

	mux := http.NewServeMux()
	httpsrv.HealthProbes(mux, "audit", httpsrv.DBReady(db))

	mux.HandleFunc("POST /v1/audit/events", func(w http.ResponseWriter, r *http.Request) {
		var rec audit.Record
		if err := appx.Decode(r, &rec); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		rec.TenantID = appx.TenantOf(r)
		e := aud.Append(rec)
		appx.JSON(w, 201, e)
	})

	// Search over the tenant's audit events. Engine preference: OpenSearch
	// when attached (fail-soft — on error log and fall back), otherwise the
	// in-memory projection scan. Response reports which engine answered.
	mux.HandleFunc("GET /v1/audit/search", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		limit := 50
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				limit = min(n, 500)
			}
		}
		tenant := appx.TenantOf(r)
		engine := "projection"
		var events []audit.Event
		if indexer != nil {
			if out, err := indexer.Search(r.Context(), tenant, q, limit); err == nil {
				events, engine = out, "opensearch"
			} else {
				log.Printf("audit: opensearch search failed, falling back to projection: %v", err)
			}
		}
		if engine == "projection" {
			events = aud.Search(tenant, q, limit)
		}
		appx.JSON(w, 200, map[string]any{
			"tenant_id": tenant,
			"engine":    engine,
			"query":     q,
			"count":     len(events),
			"events":    events,
		})
	})

	mux.HandleFunc("POST /v1/audit/verify", func(w http.ResponseWriter, r *http.Request) {
		tenant, seq, err := aud.VerifyDB(r.Context())
		if err != nil {
			log.Printf("audit: chain verification FAILED (tenant=%s seq=%d): %v", tenant, seq, err)
			appx.Err(w, 500, "CHAIN_BROKEN", err)
			return
		}
		appx.JSON(w, 200, map[string]any{"verified": true, "events": len(aud.Events())})
	})

	// Wave 26: OpenSearch repair path (staff, verified claims). The
	// reindex route is the ONLY audit-svc route behind RequireAuth:
	// legacy routes keep the edge-trust posture (the api-gateway strips
	// and rewrites identity headers from verified tokens; direct
	// unauthenticated access is dev-profile only). Strict mode without a
	// bearer token answers 401; AUTH_DEV_MODE reifies the dev headers.
	devMode := httpsrv.DevModeEnabled()
	signingSecret, err := httpsrv.SecretFromEnv("SIGNING_SECRET", "dev-signing-secret-0123456789", devMode)
	if err != nil {
		log.Fatalf("audit: %v", err)
	}
	reindexAuth := httpsrv.RequireAuth(authn.NewVerifier(signingSecret), devMode, nil)
	mux.Handle("POST /v1/audit/reindex", reindexAuth(reindexHandler(aud, osIndexer)))

	mux.HandleFunc("POST /v1/audit/export", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Approver1, Approver2 string }
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		out, err := aud.Export(appx.TenantOf(r), in.Approver1, in.Approver2)
		if err != nil {
			if err == audit.ErrDualControl {
				appx.Err(w, 403, "DUAL_CONTROL_REQUIRED", err)
			} else {
				appx.Err(w, 500, "AUDIT_READ_FAILED", err)
			}
			return
		}
		appx.JSON(w, 200, map[string]any{"tenant_id": appx.TenantOf(r), "events": out, "count": len(out)})
	})

	appx.Serve("audit", appx.Env("PORT", "8090"), appx.TenantMiddleware(mux))

	// Flush-on-shutdown: drain any buffered audit events into OpenSearch
	// after the HTTP server stops (bounded window). Anything still
	// unindexed is durable in the WORM chain and re-picked by reindex.
	if bulk != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := bulk.Close(ctx); err != nil {
			log.Printf("audit: bulk flush on shutdown failed (chain durable, reindex will repair): %v", err)
		} else if docs, calls := bulk.Stats(); calls > 0 {
			log.Printf("audit: bulk accumulator drained on shutdown (lifetime: %d docs in %d _bulk calls)", docs, calls)
		}
	}
}
