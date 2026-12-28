// ledger-service: double-entry postings, trial balance, replay (§4, FR-302/306).
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"
	"syscall"
	"os/signal"
	"sort"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/store"
)

func main() {
	lg := ledger.New()
	var acctRepo *store.LedgerAccountRepo

	// Wave 2 (money integrity): Postgres is the single ledger authority.
	// With DATABASE_URL set every posted entry writes through to
	// ledger_entry/ledger_posting and balance reads refresh from the
	// durable journal (Restore), so postings from any service are visible
	// here. Without it the engine falls back to in-memory only.
	if dsn := os.Getenv("DATABASE_URL"); dsn != "" {
		db, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("[ledger] DATABASE_URL set but store.Open failed: %v", err)
		}
		defer db.Close()
		lg.AttachRepo(store.NewLedgerRepo(db))
		// Wave 5 (0017): durable chart of accounts. GET /v1/ledger/accounts
		// merges the durable registry (incl. the 0017 backfill) with the
		// in-memory engine; OpenAccount writes through to the registry.
		acctRepo = store.NewLedgerAccountRepo(db)
		lg.AttachAccountRecorder(acctRepo)
		ledger.OnError = func(err error) { log.Printf("[ledger] durable write-through: %v", err) }
		log.Printf("[ledger] PostgreSQL ledger authority enabled (write-through + restore)")
		// Wave 32 (fund-flow atomicity): retry transient write-through
		// failures in the background instead of stranding entries in RAM;
		// LEDGER_PERSIST_MODE=fail_closed makes Post fail rather than
		// accept money into a memory-only journal (this service is always
		// the primary — no TB switch here).
		retryCtx, stopRetry := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stopRetry()
		lg.StartPersistRetry(retryCtx, 2*time.Second)
		if os.Getenv("LEDGER_PERSIST_MODE") == "fail_closed" {
			lg.SetPersistFailClosed(true)
			log.Printf("[ledger] LEDGER_PERSIST_MODE=fail_closed — money never enters a memory-only journal")
		}
	} else {
		log.Printf("[ledger] DATABASE_URL unset — in-memory ledger only (state evaporates on restart)")
	}
	// Read-through refresh: merge anything another service wrote before
	// answering balance-type reads. No-op when no repo is attached.
	refresh := func(r *http.Request) {
		if _, err := lg.Restore(r.Context(), appx.TenantOf(r)); err != nil {
			ledger.OnError(err)
		}
	}

	mux := http.NewServeMux()
	appx.Health(mux, "ledger")

	mux.HandleFunc("POST /v1/ledger/accounts", func(w http.ResponseWriter, r *http.Request) {
		var a ledger.Account
		if err := appx.Decode(r, &a); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		a.TenantID = appx.TenantOf(r)
		if err := lg.OpenAccount(a); err != nil {
			appx.Err(w, 409, "ACCOUNT_EXISTS", err)
			return
		}
		appx.JSON(w, 201, a)
	})

	mux.HandleFunc("POST /v1/ledger/entries", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Memo      string           `json:"memo"`
			Reference string           `json:"reference"`
			Postings  []ledger.Posting `json:"postings"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		e, err := lg.Post(appx.TenantOf(r), in.Memo, in.Reference, in.Postings)
		if err != nil {
			appx.Err(w, 422, "POST_FAILED", err)
			return
		}
		appx.JSON(w, 201, e)
	})

	mux.HandleFunc("POST /v1/ledger/entries/{id}/reverse", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Memo string }
		_ = appx.Decode(r, &in)
		refresh(r) // the original entry may have been posted by another service
		e, err := lg.Reverse(appx.Path(r, "id"), in.Memo)
		if err != nil {
			appx.Err(w, 422, "REVERSAL_FAILED", err)
			return
		}
		appx.JSON(w, 201, e)
	})

	// Wave 5 (0017): account registry listing. Read-through: durable
	// ledger_account rows (including the migration backfill) merged with
	// the engine's in-memory accounts — the engine wins on overlap (it is
	// the hot path). Falls back to in-memory only without DATABASE_URL.
	// The engine registry is process-global, so in-memory rows are
	// filtered to the request tenant (durable rows are tenant-scoped by
	// the query already).
	mux.HandleFunc("GET /v1/ledger/accounts", func(w http.ResponseWriter, r *http.Request) {
		tenant := appx.TenantOf(r)
		merged := map[string]ledger.Account{}
		if acctRepo != nil {
			accts, err := acctRepo.Accounts(r.Context(), tenant)
			if err != nil {
				appx.Err(w, 500, "REGISTRY_READ_FAILED", err)
				return
			}
			for _, a := range accts {
				merged[a.ID] = a
			}
		}
		for _, a := range lg.Accounts() {
			if a.TenantID == tenant {
				merged[a.ID] = a
			}
		}
		out := make([]ledger.Account, 0, len(merged))
		for _, a := range merged {
			out = append(out, a)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		appx.JSON(w, 200, out)
	})

	mux.HandleFunc("GET /v1/ledger/accounts/{id}/balance", func(w http.ResponseWriter, r *http.Request) {
		refresh(r)
		appx.JSON(w, 200, map[string]any{"account_id": appx.Path(r, "id"), "balance_kobo": lg.Balance(appx.Path(r, "id"))})
	})

	mux.HandleFunc("GET /v1/ledger/trial-balance", func(w http.ResponseWriter, r *http.Request) {
		refresh(r)
		tb := lg.TrialBalance()
		out := map[string]string{}
		for id, b := range tb {
			out[id] = b.Naira()
		}
		appx.JSON(w, 200, out)
	})

	mux.HandleFunc("POST /v1/ledger/replay", func(w http.ResponseWriter, r *http.Request) {
		refresh(r)
		tb := lg.Replay()
		appx.JSON(w, 200, map[string]any{"entries": len(lg.Entries()), "trial_balance_accounts": len(tb)})
	})

	_ = money.NGN // keep import for money semantics in postings
	appx.Serve("ledger", appx.Env("PORT", "8086"), appx.TenantMiddleware(mux))
}
