package workflow

// activities.go — real HTTP activity implementations (Wave 6).
//
// Every activity is an HTTP client call to the owning service:
//
//	transfer-svc     :8093  ValidateTransfer, AwaitRTSWindow, SubmitToRTS,
//	                        SettleTransferValue
//	benefit-svc      :8092  InstructCustodianPayment, PayDeathBenefit
//	member-svc       :8096  RunRetireeCampaign, SuspendRetiree,
//	                        ReinstateRetiree (drive the campaign engine),
//	                        InitiateFCYReturn (Fund VII return surface)
//	notification-svc :8089  SendLivenessReminder, NotifyMember, NotifyNOK,
//	                        RaiseSLAAlarm, RaiseFCYSLAAlarm, EscalateClaim,
//	                        EscalateDeathClaim, CompensateClaimApproval
//
// Retry classification: 4xx is a validation failure — returned as a
// NON-RETRYABLE temporal.ApplicationError; 5xx and network errors are
// retryable so Temporal's retry policy (5 attempts, backoff) applies.
//
// Fail-closed money steps: InstructCustodianPayment, SettleTransferValue,
// PayDeathBenefit and RunRetireeCampaign surface every failure (they are
// never swallowed; the workflows propagate them). At-least-once activity
// execution is made exactly-once-safe by read-back idempotency: when the
// owning service rejects a duplicate with 4xx, the activity re-reads the
// entity and treats "already in the target state" as success.
//
// Service-to-service auth: when an svctoken.Issuer is configured every
// call carries a short-lived HMAC service token (RoleOps + SERVICE) that
// passes the services' verified-claims staff gates.
//
// Zero-value Activities{} (empty base URLs) is the structured-log stub
// mode used by the workflow testsuite and local dev without services.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"

	"github.com/munisp/pfaengine/internal/dapr"
	"github.com/munisp/pfaengine/internal/svctoken"
)

// Activities bridges durable workflows to the domain services over HTTP.
type Activities struct {
	// HTTPClient is used for every call; nil → a default client with a
	// bounded 30s timeout (activity StartToClose is 2 minutes).
	HTTPClient *http.Client

	TransferBaseURL string // TRANSFER_SERVICE_URL, default http://localhost:8093
	BenefitBaseURL  string // BENEFIT_SERVICE_URL, default http://localhost:8092
	MemberBaseURL   string // MEMBER_SERVICE_URL, default http://localhost:8096
	NotifyBaseURL   string // NOTIFICATION_SERVICE_URL, default http://localhost:8089

	// Tokens mints per-call service tokens; nil → no Authorization header
	// (dev mode where services run with AUTH_DEV_MODE header bridge).
	Tokens *svctoken.Issuer

	// Dapr routes the notification-svc dispatch through the optional
	// Dapr sidecar (Wave 24, docs/DAPR.md); nil keeps direct HTTP as the
	// only path. Transport errors fall back to the direct path with a
	// loud log; a non-2xx answer through the sidecar is authoritative.
	Dapr dapr.Sidecar
	// NotifyAppID is the notification service's Dapr app-id
	// (DAPR_NOTIFICATION_APP_ID, default "notification").
	NotifyAppID string
}

// ActivitiesFromEnv builds activities from the environment. Base URLs
// default to the established single-node ports; the service-token issuer
// resolves SIGNING_SECRET fail-closed in strict mode (a missing secret is
// logged loudly — calls will then fail 401, i.e. still closed).
func ActivitiesFromEnv() Activities {
	a := Activities{
		TransferBaseURL: envOr("TRANSFER_SERVICE_URL", "http://localhost:8093"),
		BenefitBaseURL:  envOr("BENEFIT_SERVICE_URL", "http://localhost:8092"),
		MemberBaseURL:   envOr("MEMBER_SERVICE_URL", "http://localhost:8096"),
		NotifyBaseURL:   envOr("NOTIFICATION_SERVICE_URL", "http://localhost:8089"),
	}
	iss, err := svctoken.IssuerFromEnv()
	if err != nil {
		log.Printf("[activity] WARNING: %v — outbound calls carry no service token; strict services will reject them (401)", err)
	} else {
		a.Tokens = iss
		log.Printf("[activity] service-token issuer configured (subject=%s)", iss.Subject())
	}
	// Wave 24 (Dapr): optional sidecar for the notification dispatch. The
	// direct HTTP path above remains primary — DAPR_HTTP_PORT unset keeps
	// Dapr nil; a configured-but-down sidecar falls back per call.
	if cfg := dapr.ConfigFromEnv(); cfg.Enabled() {
		a.Dapr = dapr.NewClient(cfg)
		a.NotifyAppID = envOr("DAPR_NOTIFICATION_APP_ID", "notification")
		log.Printf("[activity] dapr sidecar configured (port=%d) — notification dispatch routes via app-id %q with direct fallback", cfg.HTTPPort, a.NotifyAppID)
	}
	return a
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return strings.TrimRight(v, "/")
	}
	return def
}

// ---------- HTTP plumbing with retry classification ----------

// httpError classifies a non-2xx response: 4xx is non-retryable (validation
// / auth / state conflict), 5xx is retryable (Temporal backoff applies).
func httpError(method, url string, status int, body []byte) error {
	msg := fmt.Sprintf("%s %s -> %d: %s", method, url, status, truncate(body, 300))
	if status >= 400 && status < 500 {
		return temporal.NewNonRetryableApplicationError(msg, fmt.Sprintf("HTTP_%d", status), nil)
	}
	return fmt.Errorf("%s (retryable)", msg)
}

func truncate(b []byte, n int) string {
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// call performs one JSON HTTP call with auth + tenant headers and retry
// classification. out may be nil. Network errors are retryable.
func (a Activities) call(ctx context.Context, method, baseURL, path, tenant string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return temporal.NewNonRetryableApplicationError("marshal request: "+err.Error(), "ENCODE", nil)
		}
		rdr = bytes.NewReader(b)
	}
	url := baseURL + path
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return temporal.NewNonRetryableApplicationError("build request: "+err.Error(), "ENCODE", nil)
	}
	req.Header.Set("Content-Type", "application/json")
	if tenant != "" {
		req.Header.Set("X-Tenant-ID", tenant)
	}
	if a.Tokens != nil {
		req.Header.Set("Authorization", "Bearer "+a.Tokens.Token(tenant))
	}
	cli := a.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w (retryable)", method, url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return httpError(method, url, resp.StatusCode, data)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%s %s: decode response: %w (retryable)", method, url, err)
		}
	}
	return nil
}

// ---------- transfer-svc (:8093) ----------

// ValidateTransfer confirms the transfer exists on the transfer service
// (GET is read-only; a missing transfer is a non-retryable failure).
func (a Activities) ValidateTransfer(ctx context.Context, ti TransferInput) error {
	if a.TransferBaseURL == "" {
		actlog(ctx, "transfer.validated id=%s pin=%s (stub)", ti.TransferID, ti.RSAPIN)
		return nil
	}
	return a.call(ctx, http.MethodGet, a.TransferBaseURL, "/v1/transfers/"+ti.TransferID, ti.TenantID, nil, nil)
}

// AwaitRTSWindow: the quarterly window itself is enforced server-side by
// submit-cycle; this probe fails fast (retryable) when the transfer service
// is down before the workflow enters its long wait.
func (a Activities) AwaitRTSWindow(ctx context.Context, tenant, quarter string) error {
	if a.TransferBaseURL == "" {
		actlog(ctx, "rts.window.await quarter=%s (stub)", quarter)
		return nil
	}
	return a.call(ctx, http.MethodGet, a.TransferBaseURL, "/healthz", tenant, nil, nil)
}

// SubmitToRTS posts the transfer into the RTS quarterly cycle. A 4xx
// duplicate retry is made exactly-once-safe by read-back: a transfer
// already SUBMITTED_TO_RTS / QUEUED_FOR_CYCLE is success.
func (a Activities) SubmitToRTS(ctx context.Context, tenant, transferID string) error {
	if a.TransferBaseURL == "" {
		actlog(ctx, "rts.submitted id=%s (stub)", transferID)
		return nil
	}
	err := a.call(ctx, http.MethodPost, a.TransferBaseURL, "/v1/transfers/"+transferID+"/submit-cycle", tenant, map[string]string{}, nil)
	if err == nil || !temporal.IsApplicationError(err) {
		return err // success, or retryable transport failure
	}
	var tr struct {
		State string `json:"state"`
	}
	if gerr := a.call(ctx, http.MethodGet, a.TransferBaseURL, "/v1/transfers/"+transferID, tenant, nil, &tr); gerr == nil &&
		(tr.State == "SUBMITTED_TO_RTS" || tr.State == "QUEUED_FOR_CYCLE") {
		actlog(ctx, "rts.submitted id=%s (idempotent replay, state=%s)", transferID, tr.State)
		return nil
	}
	return err
}

// RaiseSLAAlarm alerts ops that a transfer exceeded the RTS SLA (INT-01)
// via the notification service. Best-effort: the workflow ignores failures.
func (a Activities) RaiseSLAAlarm(ctx context.Context, tenant, transferID string) error {
	if a.NotifyBaseURL == "" {
		actlog(ctx, "rts.sla.alarm id=%s (stub)", transferID)
		return nil
	}
	return a.notify(ctx, tenant, "sla-alarm", "ops", map[string]string{
		"subject": "RTS SLA breach", "transfer_id": transferID})
}

// SettleTransferValue settles the transfer value between PFAs (money step —
// fail-closed: every failure surfaces). A 4xx duplicate is reconciled by
// read-back: SETTLED / NOTIFIED means a previous attempt succeeded.
func (a Activities) SettleTransferValue(ctx context.Context, tenant, transferID string, valueKobo int64) error {
	if a.TransferBaseURL == "" {
		actlog(ctx, "rts.settled id=%s value=%d (stub)", transferID, valueKobo)
		return nil
	}
	err := a.call(ctx, http.MethodPost, a.TransferBaseURL, "/v1/transfers/"+transferID+"/settle", tenant, map[string]string{}, nil)
	if err == nil || !temporal.IsApplicationError(err) {
		return err
	}
	var tr struct {
		State string `json:"state"`
	}
	if gerr := a.call(ctx, http.MethodGet, a.TransferBaseURL, "/v1/transfers/"+transferID, tenant, nil, &tr); gerr == nil &&
		(tr.State == "SETTLED" || tr.State == "NOTIFIED") {
		actlog(ctx, "rts.settled id=%s (idempotent replay, state=%s)", transferID, tr.State)
		return nil
	}
	return err
}

// NotifyMember notifies the member of a transfer/claim/FCY outcome.
// Best-effort: the workflows ignore failures.
func (a Activities) NotifyMember(ctx context.Context, tenant, ref string) error {
	if a.NotifyBaseURL == "" {
		actlog(ctx, "member.notified ref=%s (stub)", ref)
		return nil
	}
	return a.notify(ctx, tenant, "member-notification", ref, map[string]string{"ref": ref})
}

// ---------- benefit-svc (:8092) ----------

// EscalateClaim alerts ops that claim docs are still pending after the
// 7-day SLA. Best-effort: the workflow ignores failures.
func (a Activities) EscalateClaim(ctx context.Context, tenant, claimID string) error {
	if a.NotifyBaseURL == "" {
		actlog(ctx, "claim.escalated id=%s (stub)", claimID)
		return nil
	}
	return a.notify(ctx, tenant, "sla-alarm", "ops", map[string]string{
		"subject": "claim docs SLA breach", "claim_id": claimID})
}

// InstructCustodianPayment instructs the custodian payout on the approved
// claim (INT-05; money step — fail-closed). A 4xx duplicate is reconciled
// by read-back: PAYMENT_INSTRUCTED / PAID means a previous attempt
// succeeded (the ledger reference is the service-side idempotency key).
func (a Activities) InstructCustodianPayment(ctx context.Context, tenant, claimID string, amountKobo int64) error {
	if a.BenefitBaseURL == "" {
		actlog(ctx, "custodian.instructed id=%s amount=%d (stub)", claimID, amountKobo)
		return nil
	}
	body := map[string]string{"CustodianRef": "temporal-wf:" + claimID}
	err := a.call(ctx, http.MethodPost, a.BenefitBaseURL, "/v1/claims/"+claimID+"/instruct-payment", tenant, body, nil)
	if err == nil || !temporal.IsApplicationError(err) {
		return err
	}
	var c struct {
		State string `json:"state"`
	}
	if gerr := a.call(ctx, http.MethodGet, a.BenefitBaseURL, "/v1/claims/"+claimID, tenant, nil, &c); gerr == nil &&
		(c.State == "PAYMENT_INSTRUCTED" || c.State == "PAID") {
		actlog(ctx, "custodian.instructed id=%s (idempotent replay, state=%s)", claimID, c.State)
		return nil
	}
	return err
}

// CompensateTransferSettlement alerts ops that an inter-PFA transfer's
// settlement failed AFTER the RTS confirmed receipt (Wave 32 saga
// completeness). The money state is ambiguous — value may have moved
// between PFAs — so the alert must fire a reconciliation runbook, not a
// blind retry (SettleTransferValue's own idempotent read-back has already
// ruled out a clean duplicate). Best-effort: the workflow error is the
// durable record.
func (a Activities) CompensateTransferSettlement(ctx context.Context, tenant, transferID string) error {
	if a.NotifyBaseURL == "" {
		actlog(ctx, "transfer.settlement.compensated id=%s (stub)", transferID)
		return nil
	}
	return a.notify(ctx, tenant, "sla-alarm", "ops", map[string]string{
		"subject": "transfer settlement compensation required — reconcile value position", "transfer_id": transferID})
}

// CompensateClaimApproval alerts ops to reverse an approval whose payment
// instruction failed (the benefit service has no reversal endpoint yet —
// the alert is the compensation trigger; the claim stays APPROVED for ops
// replay). Best-effort: the workflow ignores failures.
func (a Activities) CompensateClaimApproval(ctx context.Context, tenant, claimID string) error {
	if a.NotifyBaseURL == "" {
		actlog(ctx, "claim.compensated id=%s (stub)", claimID)
		return nil
	}
	return a.notify(ctx, tenant, "sla-alarm", "ops", map[string]string{
		"subject": "claim approval compensation required", "claim_id": claimID})
}

// EscalateDeathClaim alerts ops that death-benefit documentation is still
// pending after the 7-day SLA (FR-512). Best-effort.
func (a Activities) EscalateDeathClaim(ctx context.Context, tenant, claimID string) error {
	if a.NotifyBaseURL == "" {
		actlog(ctx, "death.escalated id=%s (stub)", claimID)
		return nil
	}
	return a.notify(ctx, tenant, "sla-alarm", "ops", map[string]string{
		"subject": "death-claim docs SLA breach", "claim_id": claimID})
}

// SubmitDeathClaimToPenCas lodges the death-benefit claim's PRA 2014
// s.8(2) approval application with PenCom through the benefit service's
// pencom-submit route, which forwards it over the unified PenCas channel
// (Wave 8 / G2+G4). Fail-closed: when the PenCas channel is unconfigured
// the route answers 503 RAIL_UNCONFIGURED — a 5xx, so Temporal retries
// with backoff and the claim stays safely blocked pre-payout. A 4xx
// duplicate is reconciled by read-back: a claim already PENCOM_SUBMITTED
// or PENCOM_APPROVED means a previous attempt succeeded.
func (a Activities) SubmitDeathClaimToPenCas(ctx context.Context, tenant, claimID string) error {
	if a.BenefitBaseURL == "" {
		actlog(ctx, "death.pencom.submitted id=%s (stub)", claimID)
		return nil
	}
	err := a.call(ctx, http.MethodPost, a.BenefitBaseURL, "/v1/death-claims/"+claimID+"/pencom-submit", tenant, map[string]string{}, nil)
	if err == nil || !temporal.IsApplicationError(err) {
		return err // success, or retryable transport/5xx failure
	}
	var dc struct {
		Status string `json:"status"`
	}
	if gerr := a.call(ctx, http.MethodGet, a.BenefitBaseURL, "/v1/death-claims/"+claimID, tenant, nil, &dc); gerr == nil &&
		(dc.Status == "PENCOM_SUBMITTED" || dc.Status == "PENCOM_APPROVED") {
		actlog(ctx, "death.pencom.submitted id=%s (idempotent replay, state=%s)", claimID, dc.Status)
		return nil
	}
	return err
}

// PayDeathBenefit executes the death-benefit payout via the benefit
// service's approve endpoint, which pays out through the standard clearing
// path (money step — fail-closed). A 4xx duplicate is reconciled by
// read-back: a claim that already carries a benefit_claim_id has paid out.
func (a Activities) PayDeathBenefit(ctx context.Context, tenant, claimID string, amountKobo int64) error {
	if a.BenefitBaseURL == "" {
		actlog(ctx, "death.payout id=%s amount=%d (stub)", claimID, amountKobo)
		return nil
	}
	body := map[string]string{"custodian_ref": "temporal-wf:" + claimID}
	err := a.call(ctx, http.MethodPost, a.BenefitBaseURL, "/v1/death-claims/"+claimID+"/approve", tenant, body, nil)
	if err == nil || !temporal.IsApplicationError(err) {
		return err
	}
	var dc struct {
		BenefitClaimID string `json:"benefit_claim_id"`
	}
	if gerr := a.call(ctx, http.MethodGet, a.BenefitBaseURL, "/v1/death-claims/"+claimID, tenant, nil, &dc); gerr == nil &&
		dc.BenefitClaimID != "" {
		actlog(ctx, "death.payout id=%s (idempotent replay, benefit_claim_id=%s)", claimID, dc.BenefitClaimID)
		return nil
	}
	return err
}

// NotifyNOK notifies the next-of-kin of a death-claim outcome (FR-513).
// Best-effort: the workflow ignores failures.
func (a Activities) NotifyNOK(ctx context.Context, tenant, nokID, claimID string) error {
	if a.NotifyBaseURL == "" {
		actlog(ctx, "nok.notified nok=%s claim=%s (stub)", nokID, claimID)
		return nil
	}
	return a.notify(ctx, tenant, "nok-notification", nokID, map[string]string{
		"nok_id": nokID, "claim_id": claimID})
}

// ---------- member-svc (:8096): I-Am-Alive campaign (FR-108) ----------

// RunRetireeCampaign drives the member-svc campaign job route in executor
// mode (X-Workflow-Executor: direct skips the workflow re-enqueue, so the
// call performs the actual campaign run). Money-adjacent (suspensions gate
// payroll) — fail-closed: errors propagate to the workflow. Exactly-once
// safe: the engine re-derives GRACE/SUSPENDED/NOK state from liveness
// timestamps, so duplicate ticks converge to the same state.
func (a Activities) RunRetireeCampaign(ctx context.Context, tenant string) error {
	if a.MemberBaseURL == "" {
		actlog(ctx, "campaign.run tenant=%s (stub)", tenant)
		return nil
	}
	err := a.callExecutor(ctx, a.MemberBaseURL, "/api/v1/jobs/retiree-campaign", tenant)
	if err != nil {
		return err
	}
	actlog(ctx, "campaign.run tenant=%s done", tenant)
	return nil
}

// SendLivenessReminder sends the FR-108 reminder through the notification
// service ("liveness-reminder" template).
func (a Activities) SendLivenessReminder(ctx context.Context, tenant, rsaID string) error {
	if a.NotifyBaseURL == "" {
		actlog(ctx, "liveness.reminder rsa=%s (stub)", rsaID)
		return nil
	}
	return a.notify(ctx, tenant, "liveness-reminder", rsaID, map[string]string{"rsa_id": rsaID})
}

// SuspendRetiree applies liveness-lapse suspension. member-svc exposes no
// per-retiree suspend endpoint, so the activity drives the same idempotent
// campaign engine: suspension is a derived state (due + 3-month grace), so
// re-running the engine is exactly-once safe and suspends this retiree if
// (and only if) they are past grace.
func (a Activities) SuspendRetiree(ctx context.Context, tenant, rsaID string) error {
	if a.MemberBaseURL == "" {
		actlog(ctx, "retiree.suspended rsa=%s (stub)", rsaID)
		return nil
	}
	return a.callExecutor(ctx, a.MemberBaseURL, "/api/v1/jobs/retiree-campaign", tenant)
}

// ReinstateRetiree reinstates after a successful liveness verification.
// Reinstatement itself happens inside member-svc when the liveness result
// is recorded; this activity re-drives the derived-state engine so any
// pending status convergence is applied idempotently.
func (a Activities) ReinstateRetiree(ctx context.Context, tenant, rsaID string) error {
	if a.MemberBaseURL == "" {
		actlog(ctx, "retiree.reinstated rsa=%s (stub)", rsaID)
		return nil
	}
	return a.callExecutor(ctx, a.MemberBaseURL, "/api/v1/jobs/retiree-campaign", tenant)
}

// callExecutor posts to a member-svc job route with the executor marker
// that forces the direct path (no workflow re-enqueue — prevents recursion).
func (a Activities) callExecutor(ctx context.Context, baseURL, path, tenant string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, strings.NewReader("{}"))
	if err != nil {
		return temporal.NewNonRetryableApplicationError("build request: "+err.Error(), "ENCODE", nil)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Workflow-Executor", "direct")
	if tenant != "" {
		req.Header.Set("X-Tenant-ID", tenant)
	}
	if a.Tokens != nil {
		req.Header.Set("Authorization", "Bearer "+a.Tokens.Token(tenant))
	}
	cli := a.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s%s: %w (retryable)", baseURL, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return httpError(http.MethodPost, baseURL+path, resp.StatusCode, data)
	}
	return nil
}

// ---------- notification-svc (:8089) ----------

// notify dispatches one templated notification (FR-503/INT-07). When the
// optional Dapr sidecar is configured the call routes through service
// invocation (app-id NotifyAppID) with the same tenant/auth headers; a
// sidecar transport failure falls back to direct HTTP with a loud log —
// the notification must still attempt delivery, never block the
// workflow's money path. A non-2xx answer through the sidecar is the
// app's authoritative answer (no duplicate direct retry).
func (a Activities) notify(ctx context.Context, tenant, templateID, to string, vars map[string]string) error {
	if a.Dapr != nil {
		body, merr := json.Marshal(map[string]any{"template_id": templateID, "to": to, "vars": vars})
		if merr != nil {
			return temporal.NewNonRetryableApplicationError("marshal request: "+merr.Error(), "ENCODE", nil)
		}
		hdr := http.Header{"X-Tenant-ID": {tenant}}
		if a.Tokens != nil {
			hdr.Set("Authorization", "Bearer "+a.Tokens.Token(tenant))
		}
		appID := a.NotifyAppID
		if appID == "" {
			appID = "notification"
		}
		_, err := a.Dapr.Invoke(ctx, appID, http.MethodPost, "v1/notifications/send", hdr, body)
		var he *dapr.HTTPError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &he):
			// The app answered through the sidecar: classify like direct.
			return httpError(http.MethodPost, "dapr://"+appID+"/v1/notifications/send", he.Status, []byte(he.Body))
		default:
			log.Printf("[activity] dapr invoke notification failed (%v) — falling back to direct HTTP", err)
		}
	}
	return a.call(ctx, http.MethodPost, a.NotifyBaseURL, "/v1/notifications/send", tenant,
		map[string]any{"template_id": templateID, "to": to, "vars": vars}, nil)
}

// ---------- FCY 48-hour return (FR-508 / BR-22) ----------

// InitiateFCYReturn starts the return of an uncreditable FCY contribution
// via the member-svc Fund VII surface (Wave 7: POST /api/v1/fcy/returns;
// money step — fail-closed, the ledger leg is the service-side idempotency
// key fcy:{tenant}|returns|{ref}). A 4xx duplicate is made exactly-once-
// safe by read-back: a return already INITIATED/RETURNED service-side
// means a previous attempt succeeded.
func (a Activities) InitiateFCYReturn(ctx context.Context, tenant, ref string, amountCents int64) error {
	if a.MemberBaseURL == "" {
		actlog(ctx, "fcy.return.initiated ref=%s cents=%d tenant=%s (stub)", ref, amountCents, tenant)
		return nil
	}
	body := map[string]any{"ref": ref, "amount_cents": amountCents}
	err := a.call(ctx, http.MethodPost, a.MemberBaseURL, "/api/v1/fcy/returns", tenant, body, nil)
	if err == nil || !temporal.IsApplicationError(err) {
		return err // success, or retryable transport/5xx failure
	}
	// 4xx (e.g. 409 FCY_RETURN_EXISTS): read back the return — a prior
	// attempt that already initiated (or completed) the return is success.
	var ret struct {
		State string `json:"state"`
	}
	if gerr := a.call(ctx, http.MethodGet, a.MemberBaseURL, "/api/v1/fcy/returns/"+url.PathEscape(ref), tenant, nil, &ret); gerr == nil &&
		(ret.State == "INITIATED" || ret.State == "RETURNED") {
		actlog(ctx, "fcy.return.initiated ref=%s (idempotent replay, state=%s)", ref, ret.State)
		return nil
	}
	return err
}

// RaiseFCYSLAAlarm raises the 48-hour FCY-return SLA breach alarm (NFR-23).
// Best-effort: the workflow ignores failures.
func (a Activities) RaiseFCYSLAAlarm(ctx context.Context, tenant, ref string) error {
	if a.NotifyBaseURL == "" {
		actlog(ctx, "fcy.return.sla.alarm ref=%s (stub)", ref)
		return nil
	}
	return a.notify(ctx, tenant, "sla-alarm", "ops", map[string]string{
		"subject": "FCY 48h return SLA breach", "ref": ref})
}

func actlog(ctx context.Context, format string, args ...any) {
	log.Printf("[activity] "+format, args...)
}
