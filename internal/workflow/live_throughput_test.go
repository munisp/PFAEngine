package workflow

// live_throughput_test.go — Wave 31: LIVE throughput measurement for the
// worker poller tuning (docs/TEMPORAL-LIVE.md "Worker tuning knobs").
//
// Runs ONLY when TEMPORAL_LIVE_ADDR points at a live Temporal server
// (e.g. `temporal server start-dev` on 127.0.0.1:7233); skipped
// otherwise. Hermetic CI is unaffected.
//
// Method: N workflow executions, each running K sequential no-op
// activities, on a dedicated task queue. Wall-clock time to complete all
// of them gives activities/sec. Run twice on the same server: SDK
// default pollers (2/2) vs tuned (8/8), same code path
// (WorkerOptionsFromEnv honours the env knobs).

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	sdkworker "go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

var benchActivityCount int64

func benchNoOpActivity(ctx context.Context) error {
	atomic.AddInt64(&benchActivityCount, 1)
	return nil
}

func benchWorkflow(ctx workflow.Context, activities int) error {
	ao := workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
	}
	ctx = workflow.WithActivityOptions(ctx, ao)
	for i := 0; i < activities; i++ {
		if err := workflow.ExecuteActivity(ctx, "BenchNoOp").Get(ctx, nil); err != nil {
			return err
		}
	}
	return nil
}

// runBenchPhase starts a worker with the given poller counts, fires
// workflows*activities no-op activity executions, waits for all
// workflows to complete, and returns activities/sec.
func runBenchPhase(t *testing.T, c client.Client, taskQueue string, wfPollers, actPollers, workflows, activities int) float64 {
	t.Helper()
	w := sdkworker.New(c, taskQueue, sdkworker.Options{
		MaxConcurrentWorkflowTaskPollers: wfPollers,
		MaxConcurrentActivityTaskPollers: actPollers,
	})
	w.RegisterWorkflow(benchWorkflow)
	w.RegisterActivityWithOptions(benchNoOpActivity, activity.RegisterOptions{Name: "BenchNoOp"})
	if err := w.Start(); err != nil {
		t.Fatalf("worker start: %v", err)
	}
	defer w.Stop()

	ctx := context.Background()
	start := time.Now()
	runs := make([]client.WorkflowRun, 0, workflows)
	for i := 0; i < workflows; i++ {
		run, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
			ID:        fmt.Sprintf("%s-wf-%d", taskQueue, i),
			TaskQueue: taskQueue,
		}, benchWorkflow, activities)
		if err != nil {
			t.Fatalf("start workflow %d: %v", i, err)
		}
		runs = append(runs, run)
	}
	for _, run := range runs {
		if err := run.Get(ctx, nil); err != nil {
			t.Fatalf("workflow %s: %v", run.GetID(), err)
		}
	}
	elapsed := time.Since(start)
	total := float64(workflows * activities)
	return total / elapsed.Seconds()
}

func TestLiveWorkerPollerThroughput(t *testing.T) {
	addr := os.Getenv("TEMPORAL_LIVE_ADDR")
	if addr == "" {
		t.Skip("TEMPORAL_LIVE_ADDR unset — live throughput bench skipped")
	}
	c, err := client.Dial(client.Options{HostPort: addr})
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer c.Close()

	const workflows, activities = 60, 10 // 600 activity executions per phase
	stamp := time.Now().UnixNano()

	atomic.StoreInt64(&benchActivityCount, 0)
	before := runBenchPhase(t, c, fmt.Sprintf("perf-bench-default-%d", stamp), 2, 2, workflows, activities)
	after := runBenchPhase(t, c, fmt.Sprintf("perf-bench-tuned-%d", stamp), 8, 8, workflows, activities)

	t.Logf("LIVE activity throughput: default pollers (2/2) = %.1f activities/s; tuned pollers (8/8) = %.1f activities/s (%.2fx), %d activities each phase",
		before, after, after/before, workflows*activities)
}
