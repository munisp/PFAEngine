package workflow

// worker_options.go — Wave 31: env-tunable Temporal worker throughput
// knobs with safe defaults (the SDK defaults), so operators can trade
// throughput against load without a rebuild. See docs/TEMPORAL-LIVE.md
// "Worker tuning knobs" for guidance and the measured effect.
//
// Knobs (all optional; malformed values fail closed to the default with
// a logged warning — never panic on operator typos):
//
//	TEMPORAL_TASK_QUEUE_ACTIVITIES_PER_SECOND
//	        worker.Options.TaskQueueActivitiesPerSecond — per-worker rate
//	        limit for activity executions on this task queue. Default 0
//	        (unlimited, the SDK default): set e.g. "50" to shield the
//	        HTTP services the activities call from a retry storm.
//	TEMPORAL_WORKFLOW_POLLERS
//	        MaxConcurrentWorkflowTaskPollers — poller goroutines pulling
//	        workflow tasks. Default 2 (SDK defaultConcurrentPollRoutineSize).
//	TEMPORAL_ACTIVITY_POLLERS
//	        MaxConcurrentActivityTaskPollers — poller goroutines pulling
//	        activity tasks. Default 2 (SDK default). Raising this is the
//	        single most effective knob for activity throughput on a fast
//	        network (long-poll concurrency, see docs/TEMPORAL-LIVE.md).
//	TEMPORAL_STICKY_CACHE_SIZE
//	        Process-GLOBAL sticky workflow cache size (histories kept in
//	        memory to avoid replay). Default 10000 (SDK default
//	        defaultStickyCacheSize). Applied via
//	        ApplyStickyCacheSizeFromEnv, which must run before any worker
//	        starts (SDK constraint — the cache is created lazily by the
//	        first worker in the process).

import (
	"log"
	"os"
	"strconv"

	"go.temporal.io/sdk/worker"
)

// Defaults mirror the SDK v1.29.1 defaults so "unset" is byte-for-byte
// the old behaviour.
const (
	defaultWorkflowPollers = 2
	defaultActivityPollers = 2
	defaultStickyCacheSize = 10000
)

// envInt parses a positive int env var; unset/malformed/non-positive
// values fail closed to def (with a logged warning for set-but-invalid).
func envInt(name string, def int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return n
	}
	log.Printf("[workflow] %s=%q invalid (want positive int); using default %d", name, raw, def)
	return def
}

// envFloat parses a non-negative float env var; unset/malformed/negative
// values fail closed to def (0 = unlimited).
func envFloat(name string, def float64) float64 {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil && f >= 0 {
		return f
	}
	log.Printf("[workflow] %s=%q invalid (want non-negative float); using default %v", name, raw, def)
	return def
}

// WorkerOptionsFromEnv returns worker.Options carrying the env-tuned
// per-worker knobs (poller counts + activity rate limit). Everything
// else is left at the SDK zero value so future SDK defaults apply.
func WorkerOptionsFromEnv() worker.Options {
	return worker.Options{
		TaskQueueActivitiesPerSecond:     envFloat("TEMPORAL_TASK_QUEUE_ACTIVITIES_PER_SECOND", 0),
		MaxConcurrentWorkflowTaskPollers: envInt("TEMPORAL_WORKFLOW_POLLERS", defaultWorkflowPollers),
		MaxConcurrentActivityTaskPollers: envInt("TEMPORAL_ACTIVITY_POLLERS", defaultActivityPollers),
	}
}

// ApplyStickyCacheSizeFromEnv applies TEMPORAL_STICKY_CACHE_SIZE. The
// sticky cache is process-global in SDK v1.29.1 and must be sized before
// the first worker starts, so this lives outside WorkerOptionsFromEnv —
// cmd/worker calls it once at boot, before worker.New.
func ApplyStickyCacheSizeFromEnv() {
	worker.SetStickyWorkflowCacheSize(envInt("TEMPORAL_STICKY_CACHE_SIZE", defaultStickyCacheSize))
}
