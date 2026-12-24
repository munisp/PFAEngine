package pencomrails

// photovalidator.go — PenCas photo-validation adapter (Wave 10, Track C):
// the pencomrails-side implementation of the liveness PhotoValidator seam
// (internal/liveness/photovalidator.go) required by the "I Am Alive"
// circular (July 2026, effective 1 December 2026). The seam is wired by
// the cmd layer via `livenessEngine.SetPhotoValidator(adapter)` — this
// package deliberately does NOT import internal/liveness; the adapter
// satisfies the contract structurally:
//
//	ValidatePhoto(ctx, rsaID, photoB64) (score float64, matched bool, err error)
//
// ASSUMED-SPEC — like every other PenCas operation, the endpoint path and
// verdict layout below are ASSUMPTIONS pending PenCom's bilateral PenCas
// specs and MUST be validated before production use. What is NOT assumed
// is the fail-closed behaviour: unconfigured client, transport error,
// non-2xx, malformed payload, out-of-range score, or a missing verdict
// field are all hard errors — the validation NEVER silently passes.
//
// Privacy: photoB64 is a base64 live capture passed straight through to
// PenCom; it is never stored, logged, or included in error strings here
// (same rule as Provider selfies).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// PenCasOpPhotoValidation is the PenCas operation validating a retiree's
// live photo against PenCom's database for one RSA.
const PenCasOpPhotoValidation PenCasOp = "PHOTO_VALIDATION"

// photoValidatePath is the assumed PenCas photo-validation endpoint.
const photoValidatePath = "/v1/pencas/photo-validations"

// photoValidationRequest is the ASSUMED wire layout for one validation:
// the RSA identifier plus the base64 live capture. The PFA code rides on
// the X-PFA-Code header like every other PenCas call.
type photoValidationRequest struct {
	PIN      string `json:"pin"`
	PhotoB64 string `json:"photo_b64"`
}

// photoValidationReply is the ASSUMED verdict layout. Score and Matched
// are pointers so a rail that omits them fails closed (missing verdict
// fields are indistinguishable from zero values otherwise).
type photoValidationReply struct {
	VerdictID string   `json:"verdict_id"`
	Score     *float64 `json:"score"`
	Matched   *bool    `json:"matched"`
}

// ValidatePhoto asks PenCas to validate a live photo (base64 JPEG/PNG)
// against PenCom's database record for one RSA, via the assumed endpoint
// POST {BaseURL}/v1/pencas/photo-validations. It returns PenCom's
// similarity score in [0,1] and PenCom's match verdict.
//
// FAIL-CLOSED: any transport error, non-2xx, malformed reply, missing
// verdict field, or out-of-range score is a hard error — never a pass.
// The photo is passed straight through and never stored or logged.
func (c *PenCasClient) ValidatePhoto(ctx context.Context, rsaID, photoB64 string) (float64, bool, error) {
	if err := c.ready(); err != nil {
		return 0, false, err
	}
	if strings.TrimSpace(rsaID) == "" {
		return 0, false, errors.New("pencomrails: photo validation: RSA identifier required")
	}
	if strings.TrimSpace(photoB64) == "" {
		return 0, false, errors.New("pencomrails: photo validation: photo payload required")
	}
	payload, err := json.Marshal(photoValidationRequest{PIN: rsaID, PhotoB64: photoB64})
	if err != nil {
		return 0, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+photoValidatePath, bytes.NewReader(payload))
	if err != nil {
		return 0, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	// Assumed auth: Bearer token; X-PFA-Code only when configured (same
	// convention as the envelope ops).
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	if c.PFACode != "" {
		req.Header.Set("X-PFA-Code", c.PFACode)
	}
	var out photoValidationReply
	if err := doJSON(httpOrDefault(c.HTTP), req, &out); err != nil {
		return 0, false, err
	}
	// Fail-closed verdict validation: both fields must be present and the
	// score must be a similarity in [0,1] — anything else is treated as a
	// broken rail, not as a non-match.
	if out.Score == nil || out.Matched == nil {
		return 0, false, errors.New("pencomrails: photo validation: rail returned an incomplete verdict")
	}
	if *out.Score < 0 || *out.Score > 1 {
		return 0, false, fmt.Errorf("pencomrails: photo validation: rail returned out-of-range score %v", *out.Score)
	}
	return *out.Score, *out.Matched, nil
}

// PhotoValidator adapts a PenCasClient to the liveness PhotoValidator seam
// (internal/liveness/photovalidator.go). The cmd layer wires it via
// `livenessEngine.SetPhotoValidator(pencomrails.NewPhotoValidator(client))`;
// this package never imports internal/liveness (the seam is satisfied
// structurally). A nil client stays fail-closed: every call errors.
type PhotoValidator struct {
	client *PenCasClient
}

// NewPhotoValidator builds the PenCas-backed photo validator. The client
// is env-configured via NewPenCasFromEnv (PENCAS_URL / PENCAS_KEY /
// PENCAS_PFA_CODE); wiring skips the adapter entirely when the client
// cannot be built, leaving the engine's fail-closed default in place.
func NewPhotoValidator(client *PenCasClient) *PhotoValidator {
	return &PhotoValidator{client: client}
}

// ValidatePhoto implements the liveness PhotoValidator contract over the
// PenCas channel. Fail-closed throughout: unconfigured client, transport
// error, non-2xx, or malformed verdict is (0, false, err) — a non-match
// verdict from PenCom is (score, false, nil).
func (v *PhotoValidator) ValidatePhoto(ctx context.Context, rsaID string, photoB64 string) (float64, bool, error) {
	if v == nil || v.client == nil {
		return 0, false, errNotConfigured
	}
	return v.client.ValidatePhoto(ctx, rsaID, photoB64)
}
