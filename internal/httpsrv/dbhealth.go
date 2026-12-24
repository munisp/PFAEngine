// DB-aware health probes (remediation wave): services that wire
// DATABASE_URL expose an honest /readyz (503 when the pool cannot serve a
// trivial query) instead of the static appx.Health response. /healthz
// stays unconditional — a slow DB must not trigger liveness restarts.
package httpsrv

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	"github.com/munisp/pfaengine/internal/store"
)

// HealthProbes registers /healthz (liveness, always 200) and /readyz
// (readiness: 200, or 503 when the ready probe errors). ready may be nil,
// in which case the service is always ready (in-memory mode). It mirrors
// appx.Health's response shape so existing probes and dashboards are
// unaffected.
func HealthProbes(mux *http.ServeMux, service string, ready func(context.Context) error) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeProbe(w, http.StatusOK, map[string]string{"status": "ok", "service": service})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if ready != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := ready(ctx); err != nil {
				writeProbe(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready", "service": service})
				return
			}
		}
		writeProbe(w, http.StatusOK, map[string]string{"status": "ready", "service": service})
	})
}

// DBReady returns a readiness probe for a store pool: SELECT 1 inside a
// tenant-scoped transaction (the only query surface store.DB exports —
// store.Open already pings at boot, so a nil db means in-memory mode and
// no probe). Deploy healthchecks can then trust /readyz end to end.
func DBReady(db *store.DB) func(context.Context) error {
	if db == nil {
		return nil
	}
	return func(ctx context.Context) error {
		return db.WithTenant(ctx, "readiness-probe", func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "SELECT 1")
			return err
		})
	}
}

func writeProbe(w http.ResponseWriter, status int, v map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
