package workflow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"

	"github.com/munisp/pfaengine/internal/svctoken"
)

// 4xx responses must surface as NON-RETRYABLE application errors.
func TestCallClassifies4xxNonRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"CLAIM_REJECTED"}`, http.StatusUnprocessableEntity)
	}))
	defer srv.Close()
	a := Activities{TransferBaseURL: srv.URL}
	err := a.ValidateTransfer(context.Background(), TransferInput{TenantID: "t1", TransferID: "x"})
	if err == nil {
		t.Fatal("expected error")
	}
	if !temporal.IsApplicationError(err) {
		t.Fatalf("4xx must be an ApplicationError, got %T: %v", err, err)
	}
}

// Network failure must be retryable (plain error, not ApplicationError).
func TestCallNetworkErrorRetryable(t *testing.T) {
	a := Activities{TransferBaseURL: "http://127.0.0.1:1"}
	err := a.ValidateTransfer(context.Background(), TransferInput{TenantID: "t1", TransferID: "x"})
	if err == nil {
		t.Fatal("expected error")
	}
	if temporal.IsApplicationError(err) {
		t.Fatalf("network error must be retryable, got ApplicationError: %v", err)
	}
}

// 5xx responses are retryable.
func TestCall5xxRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer srv.Close()
	a := Activities{TransferBaseURL: srv.URL}
	err := a.ValidateTransfer(context.Background(), TransferInput{TenantID: "t1", TransferID: "x"})
	if err == nil || temporal.IsApplicationError(err) {
		t.Fatalf("5xx must be a retryable error, got %T: %v", err, err)
	}
}

// Money-step fail-closed: SettleTransferValue surfaces a real 4xx failure
// when the transfer is NOT already settled (no swallowing).
func TestSettleTransferValueFailClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/transfers/tr-1/settle":
			http.Error(w, `{"code":"SETTLE_FAILED"}`, http.StatusUnprocessableEntity)
		case "/v1/transfers/tr-1":
			_ = json.NewEncoder(w).Encode(map[string]string{"state": "INITIATED"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := Activities{TransferBaseURL: srv.URL}
	err := a.SettleTransferValue(context.Background(), "t1", "tr-1", 100)
	if err == nil || !temporal.IsApplicationError(err) {
		t.Fatalf("settle failure must surface as non-retryable, got %v", err)
	}
}

// Idempotent replay: a duplicate settle (already SETTLED service-side) is
// success, not an error — at-least-once activity execution stays
// exactly-once at the domain level.
func TestSettleTransferValueIdempotentReplay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/transfers/tr-1/settle":
			http.Error(w, `{"code":"SETTLE_FAILED"}`, http.StatusUnprocessableEntity)
		case "/v1/transfers/tr-1":
			_ = json.NewEncoder(w).Encode(map[string]string{"state": "SETTLED"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := Activities{TransferBaseURL: srv.URL}
	if err := a.SettleTransferValue(context.Background(), "t1", "tr-1", 100); err != nil {
		t.Fatalf("duplicate settle must be idempotent success, got %v", err)
	}
}

// InstructCustodianPayment hits the benefit-svc instruct-payment route and
// reconciles duplicates via the claim read-back.
func TestInstructCustodianPaymentIdempotent(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		switch r.URL.Path {
		case "/v1/claims/clm-1/instruct-payment":
			http.Error(w, `{"code":"BAD_STATE"}`, http.StatusConflict)
		case "/v1/claims/clm-1":
			_ = json.NewEncoder(w).Encode(map[string]string{"state": "PAYMENT_INSTRUCTED"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	a := Activities{BenefitBaseURL: srv.URL}
	if err := a.InstructCustodianPayment(context.Background(), "t1", "clm-1", 50); err != nil {
		t.Fatalf("duplicate instruct must reconcile to success, got %v", err)
	}
}

// RunRetireeCampaign posts to the member-svc campaign route with the
// executor marker that forces the direct run (no re-enqueue recursion).
func TestRunRetireeCampaignExecutorMarker(t *testing.T) {
	var sawExecutor, sawTenant, sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawExecutor = r.Header.Get("X-Workflow-Executor")
		sawTenant = r.Header.Get("X-Tenant-ID")
		sawAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/api/v1/jobs/retiree-campaign" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"job": "retiree-campaign"})
	}))
	defer srv.Close()
	t.Setenv("SIGNING_SECRET", "act-test-secret")
	t.Setenv("AUTH_DEV_MODE", "")
	iss, err := svctoken.IssuerFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	a := Activities{MemberBaseURL: srv.URL, Tokens: iss}
	if err := a.RunRetireeCampaign(context.Background(), "tenant-x"); err != nil {
		t.Fatal(err)
	}
	if sawExecutor != "direct" {
		t.Fatalf("executor marker missing: %q", sawExecutor)
	}
	if sawTenant != "tenant-x" {
		t.Fatalf("tenant header: %q", sawTenant)
	}
	if sawAuth == "" {
		t.Fatal("service token must be attached when an issuer is configured")
	}
}

// Batch mode: the LivenessCampaignWorkflow with an empty RSAID executes
// RunRetireeCampaign once and completes (the workflow is the executor).
func TestLivenessCampaignWorkflowBatchMode(t *testing.T) {
	ts := &testsuite.WorkflowTestSuite{}
	env := ts.NewTestWorkflowEnvironment()
	registerAll(env)
	var ran int32
	env.RegisterActivityWithOptions(
		func(ctx context.Context, tenant string) error {
			atomic.AddInt32(&ran, 1)
			return nil
		}, activity.RegisterOptions{Name: "RunRetireeCampaign"})
	env.ExecuteWorkflow(LivenessCampaignWorkflow, LivenessInput{TenantID: "t1"})
	if !env.IsWorkflowCompleted() {
		t.Fatal("batch campaign workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&ran) != 1 {
		t.Fatalf("RunRetireeCampaign ran %d times, want 1", ran)
	}
}
