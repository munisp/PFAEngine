// reporting-service: statutory returns with sign-off, inspection packs
// (§4, FR-502, REG-09).
package main

import (
	"net/http"

	"context"
	"github.com/munisp/pfaengine/internal/appx"
	"log"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/regx"
	"github.com/munisp/pfaengine/internal/reporting"
	"github.com/munisp/pfaengine/internal/store"
)

func main() {
	svc := reporting.NewService()
	regAdapters := regx.NewRegistry()

	// DATABASE_URL wiring (remediation wave): open+ping the pool at boot so
	// deploy healthchecks are honest. The reporting service has no store
	// repo adapter yet, so the pool feeds the /readyz probe only.
	var db *store.DB
	if dsn := appx.Env("DATABASE_URL", ""); dsn != "" {
		pool, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("reporting: DATABASE_URL set but store.Open failed: %v", err)
		}
		defer pool.Close()
		db = pool
		log.Printf("reporting: db: connected (DATABASE_URL set)")
	} else {
		log.Printf("reporting: DATABASE_URL unset — reports are in-memory only")
	}

	mux := http.NewServeMux()
	httpsrv.HealthProbes(mux, "reporting", httpsrv.DBReady(db))

	mux.HandleFunc("GET /v1/reports/formats", func(w http.ResponseWriter, r *http.Request) {
		j := r.URL.Query().Get("jurisdiction")
		a, err := regAdapters.For(j)
		if err != nil {
			appx.Err(w, 404, "NO_ADAPTER", err)
			return
		}
		appx.JSON(w, 200, a.ReportFormats())
	})

	mux.HandleFunc("GET /v1/reports/{code}", func(w http.ResponseWriter, r *http.Request) {
		ret := svc.Generate(appx.TenantOf(r), appx.Path(r, "code"),
			r.URL.Query().Get("period"),
			r.URL.Query().Get("rule_version"),
			map[string]any{"source": "platform", "jurisdiction": r.URL.Query().Get("jurisdiction")})
		appx.JSON(w, 200, ret)
	})

	mux.HandleFunc("POST /v1/reports/{id}/signoff", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Officer1, Officer2 string }
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		if err := svc.SignOff(appx.Path(r, "id"), in.Officer1, in.Officer2); err != nil {
			appx.Err(w, 422, "SIGNOFF_FAILED", err)
			return
		}
		appx.JSON(w, 200, map[string]string{"status": "SIGNED_OFF"})
	})

	mux.HandleFunc("POST /v1/reports/{id}/file", func(w http.ResponseWriter, r *http.Request) {
		if err := svc.File(appx.Path(r, "id")); err != nil {
			appx.Err(w, 422, "FILE_FAILED", err)
			return
		}
		appx.JSON(w, 200, map[string]string{"status": "FILED"})
	})

	appx.Serve("reporting", appx.Env("PORT", "8088"), appx.TenantMiddleware(mux))
}
