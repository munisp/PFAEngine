package workflow

// starter.go — production enqueue path for the durable workflows.
//
// Design rules (money paths must NEVER hard-depend on Temporal):
//   - StarterFromEnv returns nil when TEMPORAL_HOST_PORT is unset, and nil
//     means "workflow enqueue disabled — the direct in-process path stays
//     the default".
//   - Starter lazily dials on first use; dial failures are cached for
//     RetryAfter so a down Temporal server costs one fast error per caller
//     instead of a blocking dial per request. Callers always degrade to
//     the direct path on error.
//   - Workflow IDs are deterministic (transfer:{id},
//     liveness-campaign:{tenant}:{YYYY-MM-DD}) so a retried enqueue is
//     deduped by Temporal itself: a duplicate start surfaces as
//     WorkflowExecutionAlreadyStarted and is treated as success.
//     Exactly-once honesty: Temporal gives at-least-once activity
//     execution; the real exactly-once guards are activity-level
//     idempotency keys (ledger references, statement doc keys, etc.).
//     Workflow IDs only prevent duplicate ORCHESTRATION.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

// DefaultTaskQueue is the queue cmd/worker serves.
const DefaultTaskQueue = "pfaengine-core"

// ErrStarterDisabled is returned when the starter is nil (TEMPORAL_HOST_PORT
// unset) — callers treat it as "use the direct path", never as a failure.
var ErrStarterDisabled = errors.New("workflow: TEMPORAL_HOST_PORT unset — starter disabled, direct path applies")

// Starter is a lazy, fault-tolerant Temporal client wrapper.
type Starter struct {
	HostPort  string
	Namespace string
	TaskQueue string

	// DialTimeout bounds each dial attempt; RetryAfter is how long a dial
	// failure is cached before retrying (both default sensibly when zero;
	// fields so tests can compress them).
	DialTimeout time.Duration
	RetryAfter  time.Duration

	mu        sync.Mutex
	cli       client.Client
	lastErr   error
	failUntil time.Time

	// Test hooks.
	dial func(context.Context, client.Options) (client.Client, error)
	now  func() time.Time
}

// StarterFromEnv builds a starter from the environment, or returns nil when
// TEMPORAL_HOST_PORT is unset (direct path stays the default).
//
//	TEMPORAL_HOST_PORT  e.g. temporal-frontend:7233 (required to enable)
//	TEMPORAL_NAMESPACE  default "default"
//	TEMPORAL_TASK_QUEUE default "pfaengine-core"
func StarterFromEnv() *Starter {
	hp := os.Getenv("TEMPORAL_HOST_PORT")
	if hp == "" {
		return nil
	}
	ns := os.Getenv("TEMPORAL_NAMESPACE")
	if ns == "" {
		ns = "default"
	}
	tq := os.Getenv("TEMPORAL_TASK_QUEUE")
	if tq == "" {
		tq = DefaultTaskQueue
	}
	return &Starter{HostPort: hp, Namespace: ns, TaskQueue: tq}
}

// Client returns the cached client or dials lazily. Dial failures are
// cached for RetryAfter to keep a down server cheap.
func (s *Starter) Client(ctx context.Context) (client.Client, error) {
	if s == nil {
		return nil, ErrStarterDisabled
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cli != nil {
		return s.cli, nil
	}
	if s.lastErr != nil && s.nowf().Before(s.failUntil) {
		return nil, fmt.Errorf("workflow: temporal unavailable (cached for %s): %w",
			time.Until(s.failUntil).Round(time.Second), s.lastErr)
	}
	d := s.dial
	if d == nil {
		d = client.DialContext
	}
	to := s.DialTimeout
	if to <= 0 {
		to = 5 * time.Second
	}
	dctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	cli, err := d(dctx, client.Options{HostPort: s.HostPort, Namespace: s.Namespace})
	if err != nil {
		ra := s.RetryAfter
		if ra <= 0 {
			ra = 30 * time.Second
		}
		s.lastErr = err
		s.failUntil = s.nowf().Add(ra)
		return nil, fmt.Errorf("workflow: temporal dial %s: %w", s.HostPort, err)
	}
	s.cli = cli
	s.lastErr = nil
	return cli, nil
}

func (s *Starter) nowf() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// ---------- Deterministic workflow IDs (enqueue dedupe) ----------

// TransferWorkflowID is the deterministic ID for one transfer's workflow:
// retrying the enqueue for the same transfer is a no-op.
func TransferWorkflowID(transferID string) string { return "transfer:" + transferID }

// LivenessCampaignWorkflowID is the deterministic ID for one tenant's
// campaign run on one UTC day: re-ticking the cron the same day dedupes.
func LivenessCampaignWorkflowID(tenant string, asOf time.Time) string {
	return "liveness-campaign:" + tenant + ":" + asOf.UTC().Format("2006-01-02")
}

// ---------- Typed starts ----------

// StartTransfer enqueues TransferWorkflow for an initiated transfer
// (FR-402/INT-01). Returns the workflow ID; a duplicate enqueue for the
// same transfer is deduped (AlreadyStarted is success).
func (s *Starter) StartTransfer(ctx context.Context, in TransferInput) (string, error) {
	id := TransferWorkflowID(in.TransferID)
	return id, s.start(ctx, id, TransferWorkflow, in)
}

// StartLivenessCampaign enqueues LivenessCampaignWorkflow for one campaign
// run (FR-108), carrying the tenant + campaign date. Returns the workflow
// ID; same-day duplicate enqueues are deduped.
func (s *Starter) StartLivenessCampaign(ctx context.Context, tenant string, asOf time.Time) (string, error) {
	id := LivenessCampaignWorkflowID(tenant, asOf)
	return id, s.start(ctx, id, LivenessCampaignWorkflow, LivenessInput{TenantID: tenant})
}

// start executes one workflow with dedupe semantics. Any error (starter
// disabled, dial failure, start failure other than AlreadyStarted) is
// returned for the caller to degrade to the direct path.
func (s *Starter) start(ctx context.Context, id string, wf any, args ...any) error {
	cli, err := s.Client(ctx)
	if err != nil {
		return err
	}
	tq := s.TaskQueue
	if tq == "" {
		tq = DefaultTaskQueue
	}
	_, err = cli.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        id,
		TaskQueue: tq,
		// Reject duplicates of an in-flight OR completed run — the
		// deterministic ID is the enqueue idempotency key.
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}, wf, args...)
	var alreadyStarted *serviceerror.WorkflowExecutionAlreadyStarted
	if errors.As(err, &alreadyStarted) {
		return nil // retry/duplicate enqueue: deduped, not an error
	}
	return err
}
