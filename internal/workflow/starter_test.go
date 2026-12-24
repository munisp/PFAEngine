package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

// fakeClient implements just enough of client.Client to capture starts.
type fakeClient struct {
	client.Client
	startedIDs []string
	taskQueues []string
	err        error
}

func (f *fakeClient) ExecuteWorkflow(_ context.Context, opts client.StartWorkflowOptions, _ any, _ ...any) (client.WorkflowRun, error) {
	f.startedIDs = append(f.startedIDs, opts.ID)
	f.taskQueues = append(f.taskQueues, opts.TaskQueue)
	return nil, f.err
}

// TestStarterFromEnvDisabled: no TEMPORAL_HOST_PORT → nil starter → callers
// use the direct path (the default).
func TestStarterFromEnvDisabled(t *testing.T) {
	t.Setenv("TEMPORAL_HOST_PORT", "")
	if s := StarterFromEnv(); s != nil {
		t.Fatalf("starter must be nil without TEMPORAL_HOST_PORT, got %+v", s)
	}
	var s *Starter
	if _, err := s.Client(context.Background()); !errors.Is(err, ErrStarterDisabled) {
		t.Fatalf("nil starter must return ErrStarterDisabled, got %v", err)
	}
	if _, err := s.StartTransfer(context.Background(), TransferInput{TransferID: "trf-1"}); !errors.Is(err, ErrStarterDisabled) {
		t.Fatalf("nil starter StartTransfer must degrade, got %v", err)
	}
}

// TestStarterFromEnvConfigured: env wiring picks host/namespace/queue.
func TestStarterFromEnvConfigured(t *testing.T) {
	t.Setenv("TEMPORAL_HOST_PORT", "temporal:7233")
	t.Setenv("TEMPORAL_NAMESPACE", "pencom")
	t.Setenv("TEMPORAL_TASK_QUEUE", "q1")
	s := StarterFromEnv()
	if s == nil {
		t.Fatal("starter expected")
	}
	if s.HostPort != "temporal:7233" || s.Namespace != "pencom" || s.TaskQueue != "q1" {
		t.Fatalf("starter = %+v", s)
	}
	t.Setenv("TEMPORAL_NAMESPACE", "")
	t.Setenv("TEMPORAL_TASK_QUEUE", "")
	s = StarterFromEnv()
	if s.Namespace != "default" || s.TaskQueue != DefaultTaskQueue {
		t.Fatalf("defaults = %+v", s)
	}
}

// TestWorkflowIDDeterminism pins the enqueue idempotency keys.
func TestWorkflowIDDeterminism(t *testing.T) {
	if TransferWorkflowID("trf-7") != "transfer:trf-7" {
		t.Fatal("transfer id format drifted")
	}
	day := time.Date(2026, 3, 4, 10, 15, 0, 0, time.UTC)
	want := "liveness-campaign:acme:2026-03-04"
	if got := LivenessCampaignWorkflowID("acme", day); got != want {
		t.Fatalf("campaign id = %q, want %q", got, want)
	}
	// Same day, different wall-clock time → same ID (same-day dedupe).
	later := day.Add(30 * time.Minute)
	if LivenessCampaignWorkflowID("acme", later) != want {
		t.Fatal("same-day campaign runs must share the workflow ID")
	}
	if LivenessCampaignWorkflowID("acme", day.Add(24*time.Hour)) == want {
		t.Fatal("next-day campaign must get a new workflow ID")
	}
	if LivenessCampaignWorkflowID("other", day) == want {
		t.Fatal("different tenant must get a different workflow ID")
	}
}

// TestStartDialFailureCaches: a dial failure degrades gracefully AND is
// cached — the second call within RetryAfter must not re-dial.
func TestStartDialFailureCaches(t *testing.T) {
	dialCalls := 0
	s := &Starter{
		HostPort: "127.0.0.1:1", Namespace: "default", TaskQueue: DefaultTaskQueue,
		DialTimeout: time.Second, RetryAfter: time.Hour,
		dial: func(context.Context, client.Options) (client.Client, error) {
			dialCalls++
			return nil, errors.New("connection refused")
		},
	}
	for i := 0; i < 3; i++ {
		if _, err := s.StartTransfer(context.Background(), TransferInput{TransferID: "trf-9"}); err == nil {
			t.Fatal("dial failure must surface as an error (caller degrades)")
		}
	}
	if dialCalls != 1 {
		t.Fatalf("dial failure must be cached for RetryAfter: %d dials", dialCalls)
	}
}

// TestStartDedupesAlreadyStarted: WorkflowExecutionAlreadyStarted from a
// retried enqueue is success, and the deterministic ID is what was sent.
func TestStartDedupesAlreadyStarted(t *testing.T) {
	fc := &fakeClient{err: &serviceerror.WorkflowExecutionAlreadyStarted{}}
	s := &Starter{
		HostPort: "x", Namespace: "default", TaskQueue: DefaultTaskQueue,
		dial: func(context.Context, client.Options) (client.Client, error) { return fc, nil },
	}
	id, err := s.StartTransfer(context.Background(), TransferInput{TransferID: "trf-42"})
	if err != nil {
		t.Fatalf("AlreadyStarted must be deduped, got %v", err)
	}
	if id != "transfer:trf-42" || fc.startedIDs[0] != "transfer:trf-42" {
		t.Fatalf("workflow id = %q (sent %v)", id, fc.startedIDs)
	}
	if fc.taskQueues[0] != DefaultTaskQueue {
		t.Fatalf("task queue = %q", fc.taskQueues[0])
	}
}

// TestStartLivenessCampaign: campaign start carries tenant + deterministic
// per-day ID.
func TestStartLivenessCampaign(t *testing.T) {
	fc := &fakeClient{}
	s := &Starter{
		HostPort: "x", Namespace: "default", TaskQueue: DefaultTaskQueue,
		dial: func(context.Context, client.Options) (client.Client, error) { return fc, nil },
	}
	day := time.Date(2026, 5, 6, 3, 7, 0, 0, time.UTC)
	id, err := s.StartLivenessCampaign(context.Background(), "acme", day)
	if err != nil {
		t.Fatal(err)
	}
	if id != "liveness-campaign:acme:2026-05-06" || fc.startedIDs[0] != id {
		t.Fatalf("campaign id = %q (sent %v)", id, fc.startedIDs)
	}
}

// TestStartPropagatesRealErrors: a non-duplicate start failure must surface
// so the caller falls back loudly.
func TestStartPropagatesRealErrors(t *testing.T) {
	fc := &fakeClient{err: errors.New("namespace not found")}
	s := &Starter{
		HostPort: "x", Namespace: "default",
		dial: func(context.Context, client.Options) (client.Client, error) { return fc, nil },
	}
	if _, err := s.StartTransfer(context.Background(), TransferInput{TransferID: "trf-1"}); err == nil ||
		!strings.Contains(err.Error(), "namespace not found") {
		t.Fatalf("real start errors must propagate, got %v", err)
	}
}
