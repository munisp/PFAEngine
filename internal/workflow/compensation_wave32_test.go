package workflow

import (
	"errors"
	"testing"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"
)

// Wave 32 (saga completeness): a failed inter-PFA settlement AFTER the RTS
// confirmed receipt is an ambiguous money state. The workflow must run
// CompensateTransferSettlement before surfacing the error, and return the
// compensated state marker.
func TestTransferWorkflowSettlementCompensated(t *testing.T) {
	ts := &testsuite.WorkflowTestSuite{}
	env := ts.NewTestWorkflowEnvironment()
	a := Activities{}
	settleErr := errors.New("rts gateway 500")
	compensated := ""
	env.RegisterActivityWithOptions(a.ValidateTransfer, activity.RegisterOptions{Name: "ValidateTransfer"})
	env.RegisterActivityWithOptions(a.AwaitRTSWindow, activity.RegisterOptions{Name: "AwaitRTSWindow"})
	env.RegisterActivityWithOptions(a.SubmitToRTS, activity.RegisterOptions{Name: "SubmitToRTS"})
	env.RegisterActivityWithOptions(a.RaiseSLAAlarm, activity.RegisterOptions{Name: "RaiseSLAAlarm"})
	env.RegisterActivityWithOptions(func(tenant, transferID string, valueKobo int64) error { return settleErr },
		activity.RegisterOptions{Name: "SettleTransferValue"})
	env.RegisterActivityWithOptions(func(tenant, transferID string) error {
		compensated = transferID
		return nil
	}, activity.RegisterOptions{Name: "CompensateTransferSettlement"})
	env.RegisterActivityWithOptions(a.NotifyMember, activity.RegisterOptions{Name: "NotifyMember"})

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalRTSSettlement, nil)
	}, 0)

	env.ExecuteWorkflow(TransferWorkflow, TransferInput{TenantID: "t1", TransferID: "tr-1", Quarter: "Q1", ValueKobo: 5000})
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	err := env.GetWorkflowError()
	if err == nil {
		t.Fatal("settlement failure must surface as a workflow error")
	}
	if compensated != "tr-1" {
		t.Fatalf("compensation not executed for the failed settlement: %q", compensated)
	}
	var state string
	if gerr := env.GetWorkflowResult(&state); gerr == nil {
		t.Fatalf("errored workflow must not yield a clean result: %s", state)
	}
}

// Wave 32: a failed death-benefit payout (ambiguous money state) must
// trigger the ops compensation alert before the error surfaces.
func TestDeathClaimPayoutCompensated(t *testing.T) {
	ts := &testsuite.WorkflowTestSuite{}
	env := ts.NewTestWorkflowEnvironment()
	a := Activities{}
	compensated := ""
	env.RegisterActivityWithOptions(a.EscalateDeathClaim, activity.RegisterOptions{Name: "EscalateDeathClaim"})
	env.RegisterActivityWithOptions(a.SubmitDeathClaimToPenCas, activity.RegisterOptions{Name: "SubmitDeathClaimToPenCas"})
	env.RegisterActivityWithOptions(func(tenant, claimID string, amount int64) error {
		return errors.New("custodian timeout after debit")
	}, activity.RegisterOptions{Name: "PayDeathBenefit"})
	env.RegisterActivityWithOptions(func(tenant, claimID string) error {
		compensated = claimID
		return nil
	}, activity.RegisterOptions{Name: "CompensateClaimApproval"})
	env.RegisterActivityWithOptions(a.NotifyNOK, activity.RegisterOptions{Name: "NotifyNOK"})

	env.RegisterDelayedCallback(func() { env.SignalWorkflow(SignalDocsVerified, nil) }, 0)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalClaimDecision, ClaimDecision{Approver: "checker1", Approve: true})
	}, 0)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(SignalPenComDecision, PenComDecision{Ref: "pc-1", Approved: true})
	}, 0)

	env.ExecuteWorkflow(DeathClaimWorkflow, DeathClaimInput{TenantID: "t1", ClaimID: "dc-1", NOKID: "nok-1", AmountKobo: 250000})
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err == nil {
		t.Fatal("payout failure must surface as a workflow error")
	}
	if compensated != "dc-1" {
		t.Fatalf("payout compensation not executed: %q", compensated)
	}
}

// Wave 32: the new activity is registered under the exact name the
// workflows invoke (string-name dispatch panics on a mismatch at runtime).
func TestActivityRegistryIncludesCompensations(t *testing.T) {
	reg := ActivityRegistry(Activities{})
	for _, name := range []string{"CompensateTransferSettlement", "CompensateClaimApproval"} {
		if _, ok := reg[name]; !ok {
			t.Fatalf("activity %s missing from registry", name)
		}
	}
}
