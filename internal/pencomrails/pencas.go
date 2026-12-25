package pencomrails

// pencas.go — PenCas client (Gap 2): PenCom's unified industry-services
// platform, live 7 Dec 2026 (data migration 21 Nov–6 Dec 2026). PenCas
// consolidates RSA registration, data recapture, RSA transfers and
// identity/record fixes onto one rail, and is the channel through which
// PenCom receives non-delegated approval applications — notably
// death-benefit applications and depleted-RSA (en-bloc) benefit claims
// under PRA 2014 s.8(2).
//
// ASSUMED-SPEC — PenCom has not published the PenCas API/file layouts
// (industry-private bilateral documentation pending). Every endpoint
// path, auth scheme and receipt layout below is an ASSUMPTION mirroring
// the PENCAP pattern and MUST be validated against the official PenCas
// bilateral specs before production use. What is NOT assumed: fail-closed
// behaviour (missing config / non-2xx / malformed payload / missing
// receipt are all hard errors) and the SHA-256 + record-count envelope
// discipline, which is sound engineering regardless of the final layout.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// PenCasOp identifies the unified-platform operation a receipt relates to.
type PenCasOp string

const (
	PenCasOpRegisterRSA     PenCasOp = "REGISTER_RSA"
	PenCasOpRecaptureData   PenCasOp = "RECAPTURE_DATA"
	PenCasOpTransferRequest PenCasOp = "TRANSFER_REQUEST"
	PenCasOpIdentityFix     PenCasOp = "IDENTITY_FIX"
	// PenCasOpDeathBenefitApproval is the PRA 2014 s.8(2) approval
	// application for death-benefit / depleted-RSA (en-bloc) claims —
	// these are NOT covered by the PenCom delegated-approvals circular
	// (1 Jun 2025) and still require an explicit PenCom decision.
	PenCasOpDeathBenefitApproval PenCasOp = "DEATH_BENEFIT_APPROVAL"
	// Wave 13 (Track C, R3): PenCas delegated functions. PenCom's PenCas
	// platform delegates EMPLOYER CODE GENERATION to PFAs, and PFAs must
	// support the MULTIPLE-PIN and MANUAL-NIN resolution workflows.
	PenCasOpEmployerCodeGen    PenCasOp = "EMPLOYER_CODE_GEN"
	PenCasOpResolveMultiplePIN PenCasOp = "RESOLVE_MULTIPLE_PIN"
	PenCasOpResolveManualNIN   PenCasOp = "RESOLVE_MANUAL_NIN"
)

// PenCasReceipt is the rail's acknowledgement for a submitted envelope.
// ASSUMED wire layout (response body):
//
//	{"receipt_id":"PC-2026-000123","operation":"REGISTER_RSA","ref":"...",
//	 "status":"ACCEPTED","record_count":1,"envelope_sha256":"...","received_at":"RFC3339"}
//
// The client fail-closed verifies receipt_id is present and, when the rail
// echoes envelope_sha256, that it matches the submitted envelope hash.
type PenCasReceipt struct {
	ReceiptID      string    `json:"receipt_id"`
	Operation      PenCasOp  `json:"operation"`
	Ref            string    `json:"ref"`             // client idempotency reference
	Status         string    `json:"status"`          // ACCEPTED
	RecordCount    int       `json:"record_count"`    // echoed envelope record count
	EnvelopeSHA256 string    `json:"envelope_sha256"` // echo of the submitted envelope hash
	ReceivedAt     time.Time `json:"received_at"`
}

// PenCasStatusAccepted is the only receipt status the client trusts.
const PenCasStatusAccepted = "ACCEPTED"

// penCasEnvelope mirrors the PENCAP HDR/REC/TRAILER discipline as a JSON
// object: a header line, pipe-delimited record lines, the record count,
// and a SHA-256 over the record lines joined with "\n" so the receiving
// side can verify integrity before trusting any record.
//
// ASSUMED wire layout (request body):
//
//	{"header":"HDR|PENCAS-REGISTER_RSA|1.0|1",
//	 "records":["REC|<field>|..."], "record_count":1,
//	 "sha256":"<hex sha256 of records joined with \\n>",
//	 "ref":"<client idempotency ref>"}
type penCasEnvelope struct {
	Header      string   `json:"header"`
	Records     []string `json:"records"`
	RecordCount int      `json:"record_count"`
	SHA256      string   `json:"sha256"`
	Ref         string   `json:"ref"`
}

// buildPenCasEnvelope assembles the integrity envelope for one operation.
// recs are pre-serialised pipe-delimited record lines (without the "REC"
// tag — it is added here).
func buildPenCasEnvelope(op PenCasOp, ref string, recs []string) penCasEnvelope {
	lines := make([]string, len(recs))
	for i, r := range recs {
		lines[i] = "REC|" + r
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return penCasEnvelope{
		Header:      fmt.Sprintf("HDR|PENCAS-%s|1.0|%d", op, len(lines)),
		Records:     lines,
		RecordCount: len(lines),
		SHA256:      hex.EncodeToString(sum[:]),
		Ref:         ref,
	}
}

// PenCasClient speaks to PenCom's unified PenCas platform.
type PenCasClient struct {
	BaseURL string // PENCAS_URL
	APIKey  string // PENCAS_KEY
	PFACode string // PENCAS_PFA_CODE (optional — sent when set)
	HTTP    *http.Client
}

// NewPenCasFromEnv builds a client from PENCAS_URL and PENCAS_KEY
// (PENCAS_PFA_CODE optional, identifying this licensed PFA). It fails
// closed when URL or key is missing — callers surface that as
// 503 RAIL_UNCONFIGURED, never a mock success.
func NewPenCasFromEnv() (*PenCasClient, error) {
	c := &PenCasClient{
		BaseURL: strings.TrimRight(envOr("PENCAS_URL"), "/"),
		APIKey:  envOr("PENCAS_KEY"),
		PFACode: envOr("PENCAS_PFA_CODE"),
	}
	if !c.Configured() {
		return nil, errNotConfigured
	}
	return c, nil
}

// Configured reports whether the mandatory PenCas settings are present.
func (c *PenCasClient) Configured() bool {
	return c != nil && c.BaseURL != "" && c.APIKey != ""
}

func (c *PenCasClient) ready() error {
	if !c.Configured() {
		return errNotConfigured
	}
	return nil
}

// submit posts one envelope to the (assumed) PenCas endpoint for the op
// and fail-closed validates the receipt: 2xx only, receipt_id present,
// status ACCEPTED, and any echoed envelope hash must match what was sent
// (tamper/mix-up detection).
func (c *PenCasClient) submit(ctx context.Context, op PenCasOp, path, ref string, recs []string) (PenCasReceipt, error) {
	var zero PenCasReceipt
	if err := c.ready(); err != nil {
		return zero, err
	}
	if len(recs) == 0 {
		return zero, errors.New("pencomrails: pencas: no records to submit")
	}
	env := buildPenCasEnvelope(op, ref, recs)
	payload, err := json.Marshal(env)
	if err != nil {
		return zero, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(payload))
	if err != nil {
		return zero, err
	}
	req.Header.Set("Content-Type", "application/json")
	// Assumed auth: Bearer token; X-PFA-Code only when configured.
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	if c.PFACode != "" {
		req.Header.Set("X-PFA-Code", c.PFACode)
	}
	var out PenCasReceipt
	if err := doJSON(httpOrDefault(c.HTTP), req, &out); err != nil {
		return zero, err
	}
	if out.ReceiptID == "" {
		return zero, errors.New("pencomrails: pencas: rail returned no receipt_id")
	}
	if out.Status != "" && out.Status != PenCasStatusAccepted {
		return zero, fmt.Errorf("pencomrails: pencas: envelope not accepted (status %q)", out.Status)
	}
	if out.EnvelopeSHA256 != "" && !strings.EqualFold(out.EnvelopeSHA256, env.SHA256) {
		return zero, errors.New("pencomrails: pencas: receipt envelope_sha256 does not match submission")
	}
	if out.Operation == "" {
		out.Operation = op
	}
	if out.Ref == "" {
		out.Ref = ref
	}
	return out, nil
}

// RegisterRSA submits a new RSA registration (member enrolment) to PenCas
// via POST {BaseURL}/v1/pencas/rsa-registrations (assumed endpoint).
// The record reuses the recapture field layout (biodata + NIN).
func (c *PenCasClient) RegisterRSA(ctx context.Context, ref string, rec RecaptureRecord) (PenCasReceipt, error) {
	if err := rec.Validate(); err != nil {
		return PenCasReceipt{}, err
	}
	line := strings.Join([]string{
		rec.PIN, rec.NIN, rec.Surname, rec.FirstName, rec.MiddleName,
		rec.DOB, strings.ToUpper(rec.Gender), rec.Phone, rec.Email, rec.EmployerCode,
	}, "|")
	return c.submit(ctx, PenCasOpRegisterRSA, "/v1/pencas/rsa-registrations", ref, []string{line})
}

// RecaptureData submits a member data-recapture batch via
// POST {BaseURL}/v1/pencas/recaptures (assumed endpoint) — the PenCas
// successor of the PENCAP recapture file exchange.
func (c *PenCasClient) RecaptureData(ctx context.Context, ref string, recs []RecaptureRecord) (PenCasReceipt, error) {
	lines := make([]string, len(recs))
	for i, r := range recs {
		if err := r.Validate(); err != nil {
			return PenCasReceipt{}, fmt.Errorf("pencomrails: pencas: record %d: %w", i, err)
		}
		lines[i] = strings.Join([]string{
			r.PIN, r.NIN, r.Surname, r.FirstName, r.MiddleName,
			r.DOB, strings.ToUpper(r.Gender), r.Phone, r.Email, r.EmployerCode,
		}, "|")
	}
	return c.submit(ctx, PenCasOpRecaptureData, "/v1/pencas/recaptures", ref, lines)
}

// TransferRequest submits an RSA transfer request (member moving to
// another PFA) via POST {BaseURL}/v1/pencas/transfers (assumed endpoint).
func (c *PenCasClient) TransferRequest(ctx context.Context, ref, pin, toPFA string) (PenCasReceipt, error) {
	if err := c.ready(); err != nil {
		return PenCasReceipt{}, err
	}
	if !pinRe.MatchString(pin) {
		return PenCasReceipt{}, fmt.Errorf("pencomrails: invalid RSA PIN %q", pin)
	}
	if strings.TrimSpace(toPFA) == "" {
		return PenCasReceipt{}, errors.New("pencomrails: destination PFA code required")
	}
	line := strings.Join([]string{pin, c.PFACode, toPFA}, "|")
	return c.submit(ctx, PenCasOpTransferRequest, "/v1/pencas/transfers", ref, []string{line})
}

// IdentityFixRequest is one member identity/record correction (name, DOB,
// NIN, contact details) with its supporting evidence reference.
type IdentityFixRequest struct {
	PIN         string // RSA PIN, PEN + 12 digits
	Field       string // SURNAME | FIRST_NAME | DOB | NIN | PHONE | EMAIL
	OldValue    string
	NewValue    string
	EvidenceRef string // supporting document reference (fail-closed required)
}

// Validate enforces the field-level rules of the (assumed) identity-fix layout.
func (r IdentityFixRequest) Validate() error {
	if !pinRe.MatchString(r.PIN) {
		return fmt.Errorf("pencomrails: invalid RSA PIN %q", r.PIN)
	}
	switch strings.ToUpper(strings.TrimSpace(r.Field)) {
	case "SURNAME", "FIRST_NAME", "DOB", "NIN", "PHONE", "EMAIL":
	default:
		return fmt.Errorf("pencomrails: identity fix field %q not supported", r.Field)
	}
	if strings.TrimSpace(r.NewValue) == "" {
		return errors.New("pencomrails: identity fix new value is required")
	}
	if strings.TrimSpace(r.EvidenceRef) == "" {
		return errors.New("pencomrails: identity fix evidence reference is required")
	}
	return nil
}

// IdentityFix submits a member identity/record fix via
// POST {BaseURL}/v1/pencas/identity-fixes (assumed endpoint).
func (c *PenCasClient) IdentityFix(ctx context.Context, ref string, fix IdentityFixRequest) (PenCasReceipt, error) {
	if err := fix.Validate(); err != nil {
		return PenCasReceipt{}, err
	}
	line := strings.Join([]string{
		fix.PIN, strings.ToUpper(fix.Field), fix.OldValue, fix.NewValue, fix.EvidenceRef,
	}, "|")
	return c.submit(ctx, PenCasOpIdentityFix, "/v1/pencas/identity-fixes", ref, []string{line})
}

// DeathBenefitApplication is the PRA 2014 s.8(2) PenCom-approval
// application for a death-benefit claim (and, per the depleted-RSA rule,
// any benefit claim that would exhaust the RSA en-bloc). These categories
// are excluded from the PenCom delegated-approvals circular (1 Jun 2025):
// the PFA must NOT pay out until PenCom's decision is recorded.
type DeathBenefitApplication struct {
	ClaimID      string // internal claim reference (idempotency key)
	PIN          string // deceased member's RSA identifier
	DeceasedName string
	DocType      string // WILL_PROBATE | LETTER_OF_ADMIN
	NOKID        string // next-of-kin / beneficiary reference
	AmountKobo   int64  // 0 = full RSA balance (en-bloc)
	DepletedRSA  bool   // payout would exhaust the RSA (PRA s.8(2) en-bloc flag)
}

// Validate enforces the mandatory fields of the (assumed) layout.
func (a DeathBenefitApplication) Validate() error {
	if strings.TrimSpace(a.ClaimID) == "" {
		return errors.New("pencomrails: death-benefit application claim ID required")
	}
	if strings.TrimSpace(a.PIN) == "" {
		return errors.New("pencomrails: death-benefit application RSA reference required")
	}
	if strings.TrimSpace(a.DeceasedName) == "" {
		return errors.New("pencomrails: death-benefit application deceased name required")
	}
	switch strings.ToUpper(strings.TrimSpace(a.DocType)) {
	case "WILL_PROBATE", "LETTER_OF_ADMIN", "LETTER_OF_ADMINISTRATION":
	default:
		return fmt.Errorf("pencomrails: death-benefit application doc type %q must be WILL_PROBATE or LETTER_OF_ADMIN", a.DocType)
	}
	if a.AmountKobo < 0 {
		return errors.New("pencomrails: death-benefit application amount must not be negative")
	}
	return nil
}

// SubmitDeathBenefitApproval lodges the s.8(2) approval application via
// POST {BaseURL}/v1/pencas/death-benefit-approvals (assumed endpoint).
// The returned receipt is the claim's proof of submission; the payout
// stays blocked until staff record PenCom's decision against it.
func (c *PenCasClient) SubmitDeathBenefitApproval(ctx context.Context, app DeathBenefitApplication) (PenCasReceipt, error) {
	if err := app.Validate(); err != nil {
		return PenCasReceipt{}, err
	}
	depleted := "false"
	if app.DepletedRSA {
		depleted = "true"
	}
	line := strings.Join([]string{
		app.ClaimID, app.PIN, app.DeceasedName, strings.ToUpper(app.DocType),
		app.NOKID, fmt.Sprintf("%d", app.AmountKobo), depleted,
	}, "|")
	return c.submit(ctx, PenCasOpDeathBenefitApproval, "/v1/pencas/death-benefit-approvals", app.ClaimID, []string{line})
}

// ---------------------------------------------------------------------------
// Wave 13 (Track C, R3): PenCas delegated functions — employer-code
// generation, multiple-PIN resolution and manual-NIN resolution. Same
// ASSUMED-SPEC caveat as the rest of this file: endpoint layouts mirror
// the envelope discipline and MUST be validated against the official
// PenCas bilateral specs before production use. Fail-closed behaviour
// (validation before any HTTP call, unconfigured client hard-fails) is
// NOT assumed — it is the house rule.
// ---------------------------------------------------------------------------

// EmployerCodeRequest is one delegated employer-code generation: PenCas
// (live 1 Dec 2026) delegates EMPLOYER CODE GENERATION to PFAs, so the
// PFA registers an employer (name + CAC RC number) and PenCas issues the
// employer code used across RSA registrations and contribution
// remittances. EmployerRef is the internal employer reference and the
// idempotency key — re-submitting the same reference returns the same
// code on the rail side.
type EmployerCodeRequest struct {
	EmployerRef string // internal employer reference (idempotency key)
	Name        string // registered employer name
	RCNumber    string // CAC registration number
}

// Validate enforces the mandatory fields of the (assumed) layout.
func (r EmployerCodeRequest) Validate() error {
	if strings.TrimSpace(r.EmployerRef) == "" {
		return errors.New("pencomrails: employer reference is required")
	}
	if strings.TrimSpace(r.Name) == "" {
		return errors.New("pencomrails: employer name is required")
	}
	if strings.TrimSpace(r.RCNumber) == "" {
		return errors.New("pencomrails: employer RC number is required")
	}
	return nil
}

// GenerateEmployerCode requests an employer code via
// POST {BaseURL}/v1/pencas/employer-codes (assumed endpoint), idempotent
// by EmployerRef.
func (c *PenCasClient) GenerateEmployerCode(ctx context.Context, ref string, req EmployerCodeRequest) (PenCasReceipt, error) {
	if err := req.Validate(); err != nil {
		return PenCasReceipt{}, err
	}
	line := strings.Join([]string{req.EmployerRef, req.Name, req.RCNumber}, "|")
	return c.submit(ctx, PenCasOpEmployerCodeGen, "/v1/pencas/employer-codes", ref, []string{line})
}

// ResolveMultiplePIN submits a multiple-PIN resolution workflow request
// via POST {BaseURL}/v1/pencas/multiple-pin-resolutions (assumed
// endpoint): one person holds several RSA PINs (e.g. pre-harmonisation
// duplicates) and PenCas resolves them to a single PIN. At least two
// valid PINs are required — a single PIN is not a multiple-PIN case.
func (c *PenCasClient) ResolveMultiplePIN(ctx context.Context, ref, personRef string, pins []string) (PenCasReceipt, error) {
	if strings.TrimSpace(personRef) == "" {
		return PenCasReceipt{}, errors.New("pencomrails: person reference is required")
	}
	if len(pins) < 2 {
		return PenCasReceipt{}, errors.New("pencomrails: multiple-PIN resolution requires at least two PINs")
	}
	fields := make([]string, 0, len(pins)+1)
	fields = append(fields, strings.TrimSpace(personRef))
	for i, pin := range pins {
		if !pinRe.MatchString(pin) {
			return PenCasReceipt{}, fmt.Errorf("pencomrails: invalid RSA PIN %q at position %d", pin, i)
		}
		fields = append(fields, pin)
	}
	return c.submit(ctx, PenCasOpResolveMultiplePIN, "/v1/pencas/multiple-pin-resolutions", ref, []string{strings.Join(fields, "|")})
}

// ResolveManualNIN submits a manual-NIN resolution workflow request via
// POST {BaseURL}/v1/pencas/manual-nin-resolutions (assumed endpoint) for
// members whose NIN could not be verified through the automated channel
// (NIMC outage, record mismatch). Fail-closed: at least one supporting
// evidence reference is mandatory — a manual override without evidence
// is never submitted.
func (c *PenCasClient) ResolveManualNIN(ctx context.Context, ref, nin string, evidenceRefs []string) (PenCasReceipt, error) {
	if !ninRe.MatchString(nin) {
		return PenCasReceipt{}, fmt.Errorf("pencomrails: invalid NIN %q (want 11 digits)", nin)
	}
	var cleaned []string
	for _, ev := range evidenceRefs {
		if ev = strings.TrimSpace(ev); ev != "" {
			cleaned = append(cleaned, ev)
		}
	}
	if len(cleaned) == 0 {
		return PenCasReceipt{}, errors.New("pencomrails: manual-NIN resolution requires at least one evidence reference")
	}
	fields := append([]string{nin}, cleaned...)
	return c.submit(ctx, PenCasOpResolveManualNIN, "/v1/pencas/manual-nin-resolutions", ref, []string{strings.Join(fields, "|")})
}
