// audit-service: WORM hash-chained store, nightly verification,
// dual-control PenCom export (§4, SC-02, NFR-05).
package main

import (
	"context"
	"log"
	"net/http"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/store"
)

func main() {
	aud := audit.NewStore()

	// DATABASE_URL wiring (remediation wave): open+ping the pool at boot so
	// deploy healthchecks are honest. The audit domain has no store repo
	// adapter yet (the WORM chain is in-memory), so the pool feeds the
	// /readyz probe only — no new tables are invented here.
	var db *store.DB
	if dsn := appx.Env("DATABASE_URL", ""); dsn != "" {
		pool, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("audit: DATABASE_URL set but store.Open failed: %v", err)
		}
		defer pool.Close()
		db = pool
		log.Printf("audit: db: connected (DATABASE_URL set)")
	} else {
		log.Printf("audit: DATABASE_URL unset — in-memory WORM chain only")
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

	mux.HandleFunc("POST /v1/audit/verify", func(w http.ResponseWriter, r *http.Request) {
		if err := aud.Verify(); err != nil {
			appx.Err(w, 500, "CHAIN_BROKEN", err)
			return
		}
		appx.JSON(w, 200, map[string]any{"verified": true, "events": len(aud.Events())})
	})

	mux.HandleFunc("POST /v1/audit/export", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Approver1, Approver2 string }
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		out, err := aud.Export(appx.TenantOf(r), in.Approver1, in.Approver2)
		if err != nil {
			appx.Err(w, 403, "DUAL_CONTROL_REQUIRED", err)
			return
		}
		appx.JSON(w, 200, map[string]any{"tenant_id": appx.TenantOf(r), "events": out, "count": len(out)})
	})

	appx.Serve("audit", appx.Env("PORT", "8090"), appx.TenantMiddleware(mux))
}
