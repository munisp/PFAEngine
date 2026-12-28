// Package workflow implements the Temporal durable workflows (§7.1 AR-05):
// RTS transfers with quarterly timers and SLA alarms, benefit claims with
// maker-checker and compensation, and the annual I-Am-Alive campaign.
// State machines mirror internal/transfer and internal/benefit — Temporal
// adds durability, visibility, and automatic retries.
package workflow

import (
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// ---------- Signals & queries ----------

const (
	SignalClaimDecision  = "claim-decision" // maker-checker decision arrives here
	SignalDocsVerified   = "docs-verified"
	SignalRTSSettlement  = "rts-settlement"  // RTS cycle settles the transfer
	SignalLivenessDone   = "liveness-done"   // retiree completed verification
	SignalPenComDecision = "pencom-decision" // PenCom s.8(2) decision recorded
	QueryState           = "state"
)

// PenComDecision is the staff-recorded PenCom decision on a death-benefit
// (or depleted-RSA) approval application under PRA 2014 s.8(2) — these
// categories are excluded from the PenCom delegated-approvals circular
// (1 Jun 2025) and gate payout.
type PenComDecision struct {
	Ref      string // PenCom decision reference (empty = SLA timer fired)
	Approved bool
	Reason   string
}

// ---------- Activities (implemented in activities.go) ----------

var activityOpts = workflow.ActivityOptions{
	StartToCloseTimeout: 2 * time.Minute,
	RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 5}, // idempotent retries (INT-02)
}

// slaOr returns the production default SLA duration unless a positive
// seconds override was supplied (tests / live-verification harnesses only).
func slaOr(def time.Duration, overrideSec int) time.Duration {
	if overrideSec > 0 {
		return time.Duration(overrideSec) * time.Second
	}
	return def
}

// ---------- RTS Transfer workflow (FR-402, INT-01) ----------

type TransferInput struct {
	TenantID   string
	TransferID string
	RSAPIN     string
	ValueKobo  int64
	Quarter    string
	// SettlementSLASec optionally overrides the 30-day RTS settlement SLA
	// (seconds). Zero keeps the production default; set only by tests /
	// live-verification harnesses that need the SLA-breach branch to fire
	// in observable time.
	SettlementSLASec int `json:",omitempty"`
}

// TransferWorkflow: initiate → validate → wait for RTS quarterly window
// (durable timer) → submit → await settlement signal → notify. SLA alarm
// fires if the cycle SLA is breached (INT-01).
func TransferWorkflow(ctx workflow.Context, ti TransferInput) (string, error) {
	state := "INITIATED"
	_ = workflow.SetQueryHandler(ctx, QueryState, func() (string, error) { return state, nil })

	ao := workflow.WithActivityOptions(ctx, activityOpts)

	state = "VALIDATED"
	if err := workflow.ExecuteActivity(ao, "ValidateTransfer", ti).Get(ctx, nil); err != nil {
		return state, err
	}

	// Wait until the quarterly submission window opens (durable timer).
	state = "QUEUED_FOR_CYCLE:" + ti.Quarter
	if err := workflow.ExecuteActivity(ao, "AwaitRTSWindow", ti.TenantID, ti.Quarter).Get(ctx, nil); err != nil {
		return state, err
	}

	state = "SUBMITTED_TO_RTS"
	if err := workflow.ExecuteActivity(ao, "SubmitToRTS", ti.TenantID, ti.TransferID).Get(ctx, nil); err != nil {
		return state, err
	}

	// Await settlement with a 30-day SLA timer (INT-01 SLA alarms).
	state = "AWAITING_SETTLEMENT"
	settled := false
	sel := workflow.NewSelector(ctx)
	sigCh := workflow.GetSignalChannel(ctx, SignalRTSSettlement)
	sel.AddReceive(sigCh, func(c workflow.ReceiveChannel, more bool) {
		c.Receive(ctx, nil)
		settled = true
	})
	slaTimer := workflow.NewTimer(ctx, slaOr(30*24*time.Hour, ti.SettlementSLASec))
	sel.AddFuture(slaTimer, func(f workflow.Future) { /* SLA breach */ })
	sel.Select(ctx)
	if !settled {
		_ = workflow.ExecuteActivity(ao, "RaiseSLAAlarm", ti.TenantID, ti.TransferID).Get(ctx, nil)
		return "SLA_BREACHED", fmt.Errorf("transfer %s exceeded RTS SLA", ti.TransferID)
	}

	state = "SETTLING"
	if err := workflow.ExecuteActivity(ao, "SettleTransferValue", ti.TenantID, ti.TransferID, ti.ValueKobo).Get(ctx, nil); err != nil {
		// Wave 32 (saga completeness): a failed settlement after the RTS
		// confirmed receipt is an ambiguous money state — the value may
		// or may not have moved between the PFAs. Never leave it silent:
		// compensate (ops alert + transfer flagged for reconciliation)
		// before surfacing the failure. The compensation is best-effort;
		// the workflow error is the durable alarm.
		_ = workflow.ExecuteActivity(ao, "CompensateTransferSettlement", ti.TenantID, ti.TransferID).Get(ctx, nil)
		return "SETTLEMENT_FAILED_COMPENSATED", err
	}
	state = "SETTLED"
	state = "NOTIFIED"
	_ = workflow.ExecuteActivity(ao, "NotifyMember", ti.TenantID, ti.TransferID).Get(ctx, nil)
	return state, nil
}

// ---------- Benefit claim workflow (FR-401, maker-checker) ----------

type ClaimInput struct {
	TenantID   string
	ClaimID    string
	RSAID      string
	AmountKobo int64
	// DocsSLASec optionally overrides the 7-day docs-verification SLA
	// (seconds). Zero keeps the production default; verification hook only.
	DocsSLASec int `json:",omitempty"`
}

type ClaimDecision struct {
	Approver string
	Approve  bool
	Reason   string
}

// ClaimWorkflow: submitted → docs verification → maker-checker decision
// (signal, different approver enforced in activity) → payment instruction
// to custodian → confirmation. Compensation on rejection/timeout.
func ClaimWorkflow(ctx workflow.Context, ci ClaimInput) (string, error) {
	state := "SUBMITTED"
	_ = workflow.SetQueryHandler(ctx, QueryState, func() (string, error) { return state, nil })
	ao := workflow.WithActivityOptions(ctx, activityOpts)

	// Await docs verification (signal) — 7-day SLA, else auto-escalate.
	docsOK := false
	sel := workflow.NewSelector(ctx)
	workflow.GetSignalChannel(ctx, SignalDocsVerified)
	sel.AddReceive(workflow.GetSignalChannel(ctx, SignalDocsVerified), func(c workflow.ReceiveChannel, more bool) {
		c.Receive(ctx, nil)
		docsOK = true
	})
	sel.AddFuture(workflow.NewTimer(ctx, slaOr(7*24*time.Hour, ci.DocsSLASec)), func(f workflow.Future) {})
	sel.Select(ctx)
	if !docsOK {
		_ = workflow.ExecuteActivity(ao, "EscalateClaim", ci.TenantID, ci.ClaimID).Get(ctx, nil)
		return "ESCALATED_DOCS_PENDING", nil
	}
	state = "DOCS_VERIFIED"

	// Maker-checker decision signal.
	var decision ClaimDecision
	sel2 := workflow.NewSelector(ctx)
	sel2.AddReceive(workflow.GetSignalChannel(ctx, SignalClaimDecision), func(c workflow.ReceiveChannel, more bool) {
		c.Receive(ctx, &decision)
	})
	sel2.Select(ctx)
	if !decision.Approve {
		state = "REJECTED"
		_ = workflow.ExecuteActivity(ao, "NotifyMember", ci.TenantID, ci.ClaimID).Get(ctx, nil)
		return state, nil
	}
	state = "APPROVED"

	// Custodian payment instruction (INT-05) with compensation on failure.
	if err := workflow.ExecuteActivity(ao, "InstructCustodianPayment", ci.TenantID, ci.ClaimID, ci.AmountKobo).Get(ctx, nil); err != nil {
		_ = workflow.ExecuteActivity(ao, "CompensateClaimApproval", ci.TenantID, ci.ClaimID).Get(ctx, nil)
		return "PAYMENT_FAILED_COMPENSATED", err
	}
	state = "PAYMENT_INSTRUCTED"
	_ = workflow.ExecuteActivity(ao, "NotifyMember", ci.TenantID, ci.ClaimID).Get(ctx, nil)
	return state, nil
}

// ---------- I-Am-Alive annual campaign (FR-108) ----------

type LivenessInput struct {
	TenantID string
	RSAID    string
	// CycleSec / GraceSec optionally override the 12-month verification
	// cycle and the 3-month grace window (seconds, per-retiree mode only).
	// Zero keeps the production defaults; verification hooks only.
	CycleSec int `json:",omitempty"`
	GraceSec int `json:",omitempty"`
}

// LivenessCampaignWorkflow has two modes:
//
//   - Batch mode (RSAID == "", enqueued by member-svc's retiree-campaign
//     job route / scheduler tick): the workflow IS the executor — it runs
//     the campaign once via RunRetireeCampaign, which calls back into
//     member-svc's campaign job route in executor mode. The engine
//     re-derives GRACE / SUSPENDED / NOK-notification state from liveness
//     timestamps, so duplicate executions (retries, same-day re-ticks
//     deduped by the deterministic workflow ID) are safe.
//   - Per-retiree mode (RSAID set): the original long-running 12-month
//     cycle — reminders → 3-month grace → suspension; a liveness-done
//     signal resets the cycle (continue-as-new each cycle).
func LivenessCampaignWorkflow(ctx workflow.Context, li LivenessInput) error {
	ao := workflow.WithActivityOptions(ctx, activityOpts)

	if li.RSAID == "" {
		// Batch campaign tick (Wave 6): the workflow is the executor.
		// Suspension decisions stay exactly-once at the engine level —
		// Campaign() is a derived-state transition, not an event log, so
		// re-running it never double-suspends or double-pays.
		return workflow.ExecuteActivity(ao, "RunRetireeCampaign", li.TenantID).Get(ctx, nil)
	}

	// 12-month timer (durable); remind at due date.
	if err := workflow.Sleep(ctx, slaOr(365*24*time.Hour, li.CycleSec)); err != nil {
		return err
	}
	_ = workflow.ExecuteActivity(ao, "SendLivenessReminder", li.TenantID, li.RSAID).Get(ctx, nil)

	// 3-month grace window awaiting completion.
	verified := false
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(workflow.GetSignalChannel(ctx, SignalLivenessDone), func(c workflow.ReceiveChannel, more bool) {
		c.Receive(ctx, nil)
		verified = true
	})
	sel.AddFuture(workflow.NewTimer(ctx, slaOr(90*24*time.Hour, li.GraceSec)), func(f workflow.Future) {})
	sel.Select(ctx)

	if !verified {
		_ = workflow.ExecuteActivity(ao, "SuspendRetiree", li.TenantID, li.RSAID).Get(ctx, nil)
		// Stay suspended until verification arrives (no further timers needed).
		workflow.GetSignalChannel(ctx, SignalLivenessDone).Receive(ctx, nil)
		_ = workflow.ExecuteActivity(ao, "ReinstateRetiree", li.TenantID, li.RSAID).Get(ctx, nil)
	}
	// Continue as new for the next 12-month cycle.
	return workflow.NewContinueAsNewError(ctx, LivenessCampaignWorkflow, li)
}

// ---------- Death-benefit claim workflow (FR-512 / BR-20) ----------

// DeathClaimInput starts a death-benefit payout to the deceased member's
// beneficiaries under a Will admitted to probate or a Letter of
// Administration.
type DeathClaimInput struct {
	TenantID   string
	ClaimID    string
	RSAID      string
	NOKID      string
	AmountKobo int64
	// DocsSLASec / PenComSLASec optionally override the 7-day docs SLA and
	// the 30-day PenCom-decision SLA (seconds). Zero keeps the production
	// defaults; verification hooks only.
	DocsSLASec   int `json:",omitempty"`
	PenComSLASec int `json:",omitempty"`
}

// DeathClaimWorkflow: await docs-verified signal (Will/LoA, death
// certificate, burial warrant, NOK KYC) with a 7-day SLA escalation, then
// a maker-checker decision signal, then the PenCom approval stage (Wave 8
// / G4, PRA 2014 s.8(2): death-benefit applications are NOT delegated) —
// submit the application to PenCom via the PenCas channel, await the
// decision signal with a 30-day SLA escalation, and only then pay out and
// notify the NOK.
func DeathClaimWorkflow(ctx workflow.Context, di DeathClaimInput) (string, error) {
	state := "SUBMITTED"
	_ = workflow.SetQueryHandler(ctx, QueryState, func() (string, error) { return state, nil })
	ao := workflow.WithActivityOptions(ctx, activityOpts)

	// Await documentation with a 7-day SLA, else escalate.
	docsOK := false
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(workflow.GetSignalChannel(ctx, SignalDocsVerified), func(c workflow.ReceiveChannel, more bool) {
		c.Receive(ctx, nil)
		docsOK = true
	})
	sel.AddFuture(workflow.NewTimer(ctx, slaOr(7*24*time.Hour, di.DocsSLASec)), func(f workflow.Future) {})
	sel.Select(ctx)
	if !docsOK {
		_ = workflow.ExecuteActivity(ao, "EscalateDeathClaim", di.TenantID, di.ClaimID).Get(ctx, nil)
		return "ESCALATED_DOCS_PENDING", nil
	}
	state = "DOCS_VERIFIED"

	// Maker-checker decision signal (approver != submitter enforced by
	// the death.Claim domain object).
	var decision ClaimDecision
	sel2 := workflow.NewSelector(ctx)
	sel2.AddReceive(workflow.GetSignalChannel(ctx, SignalClaimDecision), func(c workflow.ReceiveChannel, more bool) {
		c.Receive(ctx, &decision)
	})
	sel2.Select(ctx)
	if !decision.Approve {
		state = "REJECTED"
		_ = workflow.ExecuteActivity(ao, "NotifyNOK", di.TenantID, di.NOKID, di.ClaimID).Get(ctx, nil)
		return state, nil
	}
	state = "APPROVED"

	// PenCom approval stage (Wave 8 / G4): lodge the s.8(2) application
	// via the PenCas channel, then await PenCom's decision. Fail-closed:
	// a submission failure surfaces and the payout never executes.
	state = "PENCOM_SUBMITTING"
	if err := workflow.ExecuteActivity(ao, "SubmitDeathClaimToPenCas", di.TenantID, di.ClaimID).Get(ctx, nil); err != nil {
		return "PENCOM_SUBMISSION_FAILED", err
	}
	state = "PENCOM_SUBMITTED"

	// Await PenCom's decision with a 30-day SLA, else escalate.
	var pcDecision PenComDecision
	sel3 := workflow.NewSelector(ctx)
	sel3.AddReceive(workflow.GetSignalChannel(ctx, SignalPenComDecision), func(c workflow.ReceiveChannel, more bool) {
		c.Receive(ctx, &pcDecision)
	})
	sel3.AddFuture(workflow.NewTimer(ctx, slaOr(30*24*time.Hour, di.PenComSLASec)), func(f workflow.Future) {})
	sel3.Select(ctx)
	if pcDecision.Ref == "" {
		_ = workflow.ExecuteActivity(ao, "EscalateDeathClaim", di.TenantID, di.ClaimID).Get(ctx, nil)
		return "ESCALATED_PENCOM_PENDING", nil
	}
	if !pcDecision.Approved {
		state = "PENCOM_REJECTED"
		_ = workflow.ExecuteActivity(ao, "NotifyNOK", di.TenantID, di.NOKID, di.ClaimID).Get(ctx, nil)
		return state, nil
	}
	state = "PENCOM_APPROVED"

	// Payout to beneficiaries, then notify the next-of-kin. On payout
	// failure the money state is ambiguous (the activity may have moved
	// funds partially), so compensate — alert ops to verify and reverse
	// — before the error surfaces (Wave 32 saga completeness; same
	// convention as ClaimWorkflow's CompensateClaimApproval).
	if err := workflow.ExecuteActivity(ao, "PayDeathBenefit", di.TenantID, di.ClaimID, di.AmountKobo).Get(ctx, nil); err != nil {
		_ = workflow.ExecuteActivity(ao, "CompensateClaimApproval", di.TenantID, di.ClaimID).Get(ctx, nil)
		return "PAYOUT_FAILED_COMPENSATED", err
	}
	state = "PAID"
	_ = workflow.ExecuteActivity(ao, "NotifyNOK", di.TenantID, di.NOKID, di.ClaimID).Get(ctx, nil)
	return "NOK_NOTIFIED", nil
}

// ---------- FCY 48-hour return workflow (FR-508 / BR-22) ----------

// SignalFCYReturned confirms an uncreditable FCY contribution was returned.
const SignalFCYReturned = "fcy-returned"

// FCYReturnInput starts the return of an uncreditable Fund VII (USD)
// contribution.
type FCYReturnInput struct {
	TenantID    string
	Ref         string
	AmountCents int64
	// ReturnWindowSec optionally overrides the 48-hour regulatory return
	// window (seconds, BR-22). Zero keeps the production default;
	// verification hook only.
	ReturnWindowSec int `json:",omitempty"`
}

// FCYReturnWorkflow: initiate the return of an uncreditable FCY
// contribution, then await confirmation within the 48-hour regulatory
// window (BR-22); on breach raise an SLA alarm (NFR-23).
func FCYReturnWorkflow(ctx workflow.Context, fi FCYReturnInput) (string, error) {
	state := "RECEIVED_UNCREDITABLE"
	_ = workflow.SetQueryHandler(ctx, QueryState, func() (string, error) { return state, nil })
	ao := workflow.WithActivityOptions(ctx, activityOpts)

	if err := workflow.ExecuteActivity(ao, "InitiateFCYReturn", fi.TenantID, fi.Ref, fi.AmountCents).Get(ctx, nil); err != nil {
		return state, err
	}
	state = "RETURN_INITIATED"

	returned := false
	sel := workflow.NewSelector(ctx)
	sel.AddReceive(workflow.GetSignalChannel(ctx, SignalFCYReturned), func(c workflow.ReceiveChannel, more bool) {
		c.Receive(ctx, nil)
		returned = true
	})
	sel.AddFuture(workflow.NewTimer(ctx, slaOr(48*time.Hour, fi.ReturnWindowSec)), func(f workflow.Future) {})
	sel.Select(ctx)
	if !returned {
		_ = workflow.ExecuteActivity(ao, "RaiseFCYSLAAlarm", fi.TenantID, fi.Ref).Get(ctx, nil)
		return "SLA_BREACHED", nil
	}
	state = "RETURNED"
	_ = workflow.ExecuteActivity(ao, "NotifyMember", fi.TenantID, fi.Ref).Get(ctx, nil)
	return state, nil
}
