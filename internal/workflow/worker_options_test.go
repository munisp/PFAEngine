package workflow

import "testing"

func TestWorkerOptionsFromEnvDefaults(t *testing.T) {
	// Unset env must reproduce the SDK defaults exactly (old behaviour).
	opts := WorkerOptionsFromEnv()
	if opts.TaskQueueActivitiesPerSecond != 0 {
		t.Fatalf("TaskQueueActivitiesPerSecond = %v, want 0 (unlimited)", opts.TaskQueueActivitiesPerSecond)
	}
	if opts.MaxConcurrentWorkflowTaskPollers != 2 {
		t.Fatalf("workflow pollers = %d, want 2", opts.MaxConcurrentWorkflowTaskPollers)
	}
	if opts.MaxConcurrentActivityTaskPollers != 2 {
		t.Fatalf("activity pollers = %d, want 2", opts.MaxConcurrentActivityTaskPollers)
	}
}

func TestWorkerOptionsFromEnvOverrides(t *testing.T) {
	t.Setenv("TEMPORAL_TASK_QUEUE_ACTIVITIES_PER_SECOND", "50")
	t.Setenv("TEMPORAL_WORKFLOW_POLLERS", "8")
	t.Setenv("TEMPORAL_ACTIVITY_POLLERS", "16")
	t.Setenv("TEMPORAL_STICKY_CACHE_SIZE", "2048")
	opts := WorkerOptionsFromEnv()
	if opts.TaskQueueActivitiesPerSecond != 50 {
		t.Fatalf("TaskQueueActivitiesPerSecond = %v, want 50", opts.TaskQueueActivitiesPerSecond)
	}
	if opts.MaxConcurrentWorkflowTaskPollers != 8 {
		t.Fatalf("workflow pollers = %d, want 8", opts.MaxConcurrentWorkflowTaskPollers)
	}
	if opts.MaxConcurrentActivityTaskPollers != 16 {
		t.Fatalf("activity pollers = %d, want 16", opts.MaxConcurrentActivityTaskPollers)
	}
	if got := envInt("TEMPORAL_STICKY_CACHE_SIZE", defaultStickyCacheSize); got != 2048 {
		t.Fatalf("sticky cache size = %d, want 2048", got)
	}
}

func TestWorkerOptionsFromEnvMalformedFailsClosed(t *testing.T) {
	t.Setenv("TEMPORAL_TASK_QUEUE_ACTIVITIES_PER_SECOND", "-3")
	t.Setenv("TEMPORAL_WORKFLOW_POLLERS", "garbage")
	t.Setenv("TEMPORAL_ACTIVITY_POLLERS", "0")
	opts := WorkerOptionsFromEnv()
	if opts.TaskQueueActivitiesPerSecond != 0 {
		t.Fatalf("negative rate = %v, want 0 (unlimited default)", opts.TaskQueueActivitiesPerSecond)
	}
	if opts.MaxConcurrentWorkflowTaskPollers != 2 || opts.MaxConcurrentActivityTaskPollers != 2 {
		t.Fatalf("malformed pollers = %d/%d, want defaults 2/2",
			opts.MaxConcurrentWorkflowTaskPollers, opts.MaxConcurrentActivityTaskPollers)
	}
}
