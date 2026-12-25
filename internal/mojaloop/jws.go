package mojaloop

// jws.go — the security seams: JWS request verification (hub-facing
// routes) and ILP fulfil/condition validation. Both are fail-closed in
// hub mode and permissive-with-loud-log in simulator mode (see the
// package doc and docs/MOJALOOP.md — security model).

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// JWSVerifier verifies the compact JWS carried in the FSPIOP-Signature
// header against the hub's Ed25519 public key (Mojaloop signs
// inter-DFSP messages with EdDSA per the FSPIOP v1.0 signature spec).
type JWSVerifier interface {
	// Verify checks signatureHeader ("header.payload.signature") over
	// the raw request body's detached payload. Fail-closed: ANY
	// malformation or mismatch is ErrJWSVerification.
	Verify(body []byte, signatureHeader string) error
}

// edJWSVerifier is the hub-mode verifier (stdlib Ed25519, no new
// dependency).
type edJWSVerifier struct{ pub ed25519.PublicKey }

// NewJWSVerifier parses MOJALOOP_JWS_PUBLIC_KEY: a PEM "PUBLIC KEY"
// block or a base64 (std or URL) raw 32-byte Ed25519 key. Any other
// material is a construction error (fail-closed).
func NewJWSVerifier(keyMaterial string) (JWSVerifier, error) {
	raw := []byte(strings.TrimSpace(keyMaterial))
	if len(raw) == 0 {
		return nil, errors.New("mojaloop: empty JWS public key")
	}
	if block, _ := pem.Decode(raw); block != nil {
		raw = block.Bytes
	} else if decoded, err := base64.RawURLEncoding.DecodeString(string(raw)); err == nil && len(decoded) == ed25519.PublicKeySize {
		raw = decoded
	} else if decoded, err := base64.StdEncoding.DecodeString(string(raw)); err == nil && len(decoded) == ed25519.PublicKeySize {
		raw = decoded
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("mojaloop: JWS public key must be a %d-byte Ed25519 key (PEM or base64), got %d bytes", ed25519.PublicKeySize, len(raw))
	}
	return edJWSVerifier{pub: ed25519.PublicKey(raw)}, nil
}

// Verify checks the compact JWS. Mojaloop attaches the signature over
// the request body's signing input (header.payload); the detached
// payload must match the request body when present. Fail-closed on any
// malformation.
func (v edJWSVerifier) Verify(body []byte, signatureHeader string) error {
	parts := strings.Split(signatureHeader, ".")
	if len(parts) != 3 {
		return fmt.Errorf("%w: FSPIOP-Signature is not a compact JWS", ErrJWSVerification)
	}
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || !strings.Contains(string(header), `"alg":"EdDSA"`) {
		return fmt.Errorf("%w: JWS header must be EdDSA", ErrJWSVerification)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return fmt.Errorf("%w: JWS signature undecodable", ErrJWSVerification)
	}
	signingInput := parts[0] + "." + parts[1]
	if !ed25519.Verify(v.pub, []byte(signingInput), sig) {
		return fmt.Errorf("%w: Ed25519 signature mismatch", ErrJWSVerification)
	}
	// When a payload is attached it must match the request body exactly
	// (a signed-but-swapped body must never pass).
	if parts[1] != "" && len(body) > 0 {
		payload, err := base64.RawURLEncoding.DecodeString(parts[1])
		if err != nil || string(payload) != string(body) {
			return fmt.Errorf("%w: JWS payload does not match the request body", ErrJWSVerification)
		}
	}
	return nil
}

// BypassJWSVerifier is the simulator-mode verifier: checks are bypassed
// (the construction-time loud log is the operator signal; New logs it).
type BypassJWSVerifier struct{}

// Verify accepts everything — SIMULATOR MODE ONLY.
func (BypassJWSVerifier) Verify(body []byte, signatureHeader string) error { return nil }

// FulfilVerifier is the ILP fulfil/condition seam. Mojaloop's
// condition is base64url(sha256(fulfilment-preimage)); the payee
// validates the fulfilment before committing.
type FulfilVerifier interface {
	Verify(ctx context.Context, condition, fulfil string) error
}

// HashFulfilVerifier is the hub-mode verifier. FAIL-CLOSED: no
// condition on record means the fulfilment can never be validated.
type HashFulfilVerifier struct{}

// Verify checks sha256(base64url-decode(fulfil)) == base64url-decode(
// condition).
func (HashFulfilVerifier) Verify(ctx context.Context, condition, fulfil string) error {
	if condition == "" {
		return fmt.Errorf("%w: no ILP condition on record (fail-closed)", ErrFulfilInvalid)
	}
	if fulfil == "" {
		return fmt.Errorf("%w: empty fulfilment", ErrFulfilInvalid)
	}
	pre, err := base64.RawURLEncoding.DecodeString(fulfil)
	if err != nil {
		return fmt.Errorf("%w: fulfilment not base64url", ErrFulfilInvalid)
	}
	want, err := base64.RawURLEncoding.DecodeString(condition)
	if err != nil {
		return fmt.Errorf("%w: condition not base64url", ErrFulfilInvalid)
	}
	sum := sha256.Sum256(pre)
	if string(sum[:]) != string(want) {
		return fmt.Errorf("%w: fulfilment does not satisfy the condition", ErrFulfilInvalid)
	}
	return nil
}

// SimFulfilVerifier is the simulator-mode verifier: any non-empty
// fulfilment is accepted; an entirely absent condition+fulfilment pair
// is also accepted (dev loopback). Documented as permissive in
// docs/MOJALOOP.md; never valid in hub mode.
type SimFulfilVerifier struct{}

// Verify is permissive (SIMULATOR MODE ONLY).
func (SimFulfilVerifier) Verify(ctx context.Context, condition, fulfil string) error {
	return nil
}
