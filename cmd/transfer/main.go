// transfer-service: RTS workflow with 365-day rule and quarterly cycles
// (§4 Phase 2, FR-402, INT-01).
package main

import (
	"net/http"
	"time"

	"context"
	"github.com/munisp/pfaengine/internal/appx"
	"log"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/store"
	"github.com/munisp/pfaengine/internal/transfer"
	wf "github.com/munisp/pfaengine/internal/workflow"
)

func main() {
	svc := transfer.NewService()
	aud := audit.NewStore()

	// Temporal enqueue (enhancement, never a hard dependency): when
	// TEMPORAL_HOST_PORT is set, transfer initiation additionally starts
	// TransferWorkflow for durable RTS tracking; the in-process state
	// machine below stays fully authoritative when Temporal is down/unset.
	wfStarter := wf.StarterFromEnv()
	if wfStarter == nil {
		log.Printf("transfer: TEMPORAL_HOST_PORT unset — workflow enqueue disabled (direct path only)")
	} else {
		log.Printf("transfer: workflow enqueue enabled via Temporal at %s", wfStarter.HostPort)
	}

	// DATABASE_URL wiring (remediation wave): open+ping the pool at boot so
	// deploy healthchecks are honest. The transfer service has no store
	// repo adapter yet, so the pool feeds the /readyz probe only.
	var db *store.DB
	if dsn := appx.Env("DATABASE_URL", ""); dsn != "" {
		pool, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("transfer: DATABASE_URL set but store.Open failed: %v", err)
		}
		defer pool.Close()
		db = pool
		log.Printf("transfer: db: connected (DATABASE_URL set)")
	} else {
		log.Printf("transfer: DATABASE_URL unset — transfers are in-memory only")
	}

	mux := http.NewServeMux()
	httpsrv.HealthProbes(mux, "transfer", httpsrv.DBReady(db))

	mux.HandleFunc("POST /v1/transfers", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			RSAID, RSAPIN, Direction, CounterpartyPFA string
			ValueKobo                                 int64
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		tr, err := svc.Initiate(appx.TenantOf(r), in.RSAID, in.RSAPIN, transfer.Direction(in.Direction), in.CounterpartyPFA, money.Kobo(in.ValueKobo), time.Now().UTC())
		if err != nil {
			appx.Err(w, 422, "TRANSFER_REJECTED", err)
			return
		}
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: "transfer-service", Action: "transfer.state.changed", EntityType: "transfer", EntityID: tr.ID, After: tr})
		enqueueTransferWorkflow(r.Context(), wfStarter, tr)
		appx.JSON(w, 201, tr)
	})

	mux.HandleFunc("POST /v1/transfers/{id}/submit-cycle", func(w http.ResponseWriter, r *http.Request) {
		svc.Validate(appx.Path(r, "id"))
		q, err := svc.SubmitToCycle(appx.Path(r, "id"), time.Now().UTC())
		if err != nil {
			appx.Err(w, 422, "SUBMIT_FAILED", err)
			return
		}
		appx.JSON(w, 200, map[string]string{"rts_quarter": q})
	})

	mux.HandleFunc("POST /v1/transfers/{id}/settle", func(w http.ResponseWriter, r *http.Request) {
		if err := svc.Settle(appx.Path(r, "id"), time.Now().UTC()); err != nil {
			appx.Err(w, 422, "SETTLE_FAILED", err)
			return
		}
		svc.Notify(appx.Path(r, "id"))
		appx.JSON(w, 200, map[string]string{"status": "NOTIFIED"})
	})

	mux.HandleFunc("GET /v1/transfers/{id}", func(w http.ResponseWriter, r *http.Request) {
		tr, ok := svc.Get(appx.Path(r, "id"))
		if !ok {
			appx.Err(w, 404, "NOT_FOUND", errS("transfer not found"))
			return
		}
		appx.JSON(w, 200, tr)
	})

	appx.Serve("transfer", appx.Env("PORT", "8093"), appx.TenantMiddleware(mux))
}

type errS string

func (e errS) Error() string { return string(e) }

// enqueueTransferWorkflow best-effort starts TransferWorkflow for an
// initiated transfer. Temporal is an enhancement, never a hard dependency:
// a nil starter (TEMPORAL_HOST_PORT unset) is a no-op, and any enqueue
// error is logged — the 201 response above and the in-process state
// machine are unaffected. The deterministic workflow ID (transfer:{id})
// dedupes retried enqueues.
func enqueueTransferWorkflow(ctx context.Context, st *wf.Starter, tr *transfer.Request) {
	if st == nil {
		return
	}
	id, err := st.StartTransfer(ctx, wf.TransferInput{
		TenantID: tr.TenantID, TransferID: tr.ID, RSAPIN: tr.RSAPIN,
		ValueKobo: int64(tr.Value), Quarter: tr.Quarter,
	})
	if err != nil {
		log.Printf("transfer: workflow enqueue skipped for %s (direct path continues): %v", tr.ID, err)
		return
	}
	log.Printf("transfer: TransferWorkflow started id=%s for transfer %s", id, tr.ID)
}
