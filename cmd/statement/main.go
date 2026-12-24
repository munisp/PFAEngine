// statement-service: QR/HMAC-verifiable statements, on-demand and scheduled
// (§4, FR-501). PDF at /v1/members/{id}/statement.pdf, JSON payload at /statement.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/statement"
	"github.com/munisp/pfaengine/internal/store"
)

// devStatementSigningSecret is a well-known, public value. It may only be
// used for local development/tests behind an explicit AUTH_DEV_MODE=true;
// production boots fail closed without STATEMENT_SIGNING_SECRET.
const devStatementSigningSecret = "dev-statement-signing-secret"

// signingSecretFromEnv resolves the HMAC secret used to sign/verify
// statement codes. Fail-closed: when STATEMENT_SIGNING_SECRET is unset the
// service refuses to boot unless AUTH_DEV_MODE=true, in which case it
// falls back to the built-in dev secret with a loud warning (platform
// secrets-hygiene policy, docs/SECURITY.md).
func signingSecretFromEnv(getenv func(string) string) ([]byte, error) {
	if s := getenv("STATEMENT_SIGNING_SECRET"); s != "" {
		return []byte(s), nil
	}
	if getenv("AUTH_DEV_MODE") == "true" {
		log.Printf("[statement] WARNING: STATEMENT_SIGNING_SECRET unset — using built-in DEVELOPMENT signing secret (AUTH_DEV_MODE=true). Anybody can forge statement verify codes. NEVER enable in production.")
		return []byte(devStatementSigningSecret), nil
	}
	return nil, errors.New("STATEMENT_SIGNING_SECRET is required (set a strong secret; AUTH_DEV_MODE=true permits the dev default for local development only)")
}

func main() {
	signingSecret, err := signingSecretFromEnv(os.Getenv)
	if err != nil {
		log.Fatalf("[statement] %v", err)
	}

	// DATABASE_URL wiring (remediation wave): open+ping the pool at boot so
	// deploy healthchecks are honest. The statement service has no store
	// repo adapter yet, so the pool feeds the /readyz probe only.
	var db *store.DB
	if dsn := appx.Env("DATABASE_URL", ""); dsn != "" {
		pool, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("[statement] DATABASE_URL set but store.Open failed: %v", err)
		}
		defer pool.Close()
		db = pool
		log.Printf("[statement] db: connected (DATABASE_URL set)")
	} else {
		log.Printf("[statement] DATABASE_URL unset — statements are in-memory only")
	}

	mux := http.NewServeMux()
	httpsrv.HealthProbes(mux, "statement", httpsrv.DBReady(db))

	build := func(r *http.Request) statement.Payload {
		rsaID := appx.Path(r, "id")
		period := r.URL.Query().Get("period")
		if period == "" {
			period = time.Now().UTC().Format("2006-01")
		}
		p := statement.Payload{
			ID: "stmt-" + rsaID + "-" + period, TenantID: appx.TenantOf(r), RSAID: rsaID,
			MemberName: r.URL.Query().Get("name"), RSAPIN: rsaID, Period: period,
			ClosingBalance: money.NGN(0), GeneratedAt: time.Now().UTC(),
		}
		p.VerifyCode = statement.Sign(signingSecret, p.TenantID, p.RSAID, p.Period, p.ClosingBalance)
		return p
	}

	mux.HandleFunc("GET /v1/members/{id}/statement", func(w http.ResponseWriter, r *http.Request) {
		appx.JSON(w, 200, build(r))
	})

	mux.HandleFunc("GET /v1/members/{id}/statement.pdf", func(w http.ResponseWriter, r *http.Request) {
		pdf := statement.RenderPDF(build(r))
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", "inline; filename=statement.pdf")
		w.Write(pdf)
	})

	mux.HandleFunc("GET /v1/statements/verify", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var closing money.Kobo
		closing, _ = money.ParseKobo(q.Get("closing"))
		ok := statement.Verify(signingSecret, q.Get("tenant"), q.Get("rsa"), q.Get("period"), closing, q.Get("code"))
		appx.JSON(w, 200, map[string]bool{"valid": ok})
	})

	mux.HandleFunc("POST /v1/statements/schedules", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			RSAID     string `json:"rsa_id"`
			Frequency string `json:"frequency"` // QUARTERLY default
			Channel   string `json:"channel"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		if in.Frequency == "" {
			in.Frequency = "QUARTERLY"
		}
		appx.JSON(w, 201, map[string]any{"status": "scheduled", "frequency": in.Frequency, "rsa_id": in.RSAID})
	})

	appx.Serve("statement", appx.Env("PORT", "8087"), appx.TenantMiddleware(mux))
}
