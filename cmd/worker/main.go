// worker hosts the Temporal durable workers (§7.1): transfer, claim, and
// liveness-campaign workflows with activity retries.
package main

import (
	"context"
	"log"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/store"
	"github.com/munisp/pfaengine/internal/workflow"
)

func main() {
	// DATABASE_URL wiring (remediation wave): open+ping the pool at boot so
	// deploy healthchecks are honest. Workflow activities resolve their own
	// repos; no domain tables are invented here.
	if dsn := appx.Env("DATABASE_URL", ""); dsn != "" {
		pool, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("[worker] DATABASE_URL set but store.Open failed: %v", err)
		}
		defer pool.Close()
		log.Printf("[worker] db: connected (DATABASE_URL set)")
	} else {
		log.Printf("[worker] DATABASE_URL unset — activities run without a shared pool")
	}

	hostPort := appx.Env("TEMPORAL_HOST_PORT", "localhost:7233")
	c, err := client.Dial(client.Options{HostPort: hostPort, Namespace: appx.Env("TEMPORAL_NAMESPACE", "default")})
	if err != nil {
		log.Fatalf("[worker] temporal dial: %v", err)
	}
	defer c.Close()

	// Wave 31: env-tunable worker throughput knobs (poller counts,
	// per-queue activity rate, sticky cache size) with SDK-safe defaults
	// — see internal/workflow/worker_options.go and docs/TEMPORAL-LIVE.md.
	// The sticky cache is process-global and must be sized before the
	// first worker starts.
	workflow.ApplyStickyCacheSizeFromEnv()
	w := worker.New(c, "pfaengine-core", workflow.WorkerOptionsFromEnv())
	workflow.RegisterAll(w)

	log.Printf("[worker] task queue pfaengine-core on %s", hostPort)
	if err := w.Run(worker.InterruptCh()); err != nil {
		log.Fatalf("[worker] %v", err)
	}
}
