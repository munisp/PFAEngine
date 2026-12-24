// photovalidator.go defines the seam for validating a retiree's live photo
// against PenCom's database, required by the "I Am Alive" circular (July
// 2026, effective 1 December 2026). The PenCas channel client is owned by
// the pencomrails track; this package deliberately depends only on the
// small PhotoValidator contract below so that adapter can plug in later
// without touching this engine.
//
// PENCAS ADAPTER CONTRACT (for the pencomrails track):
//   - Implement PhotoValidator over the PenCas channel (see
//     internal/pencomrails for the client; do NOT import it here — the cmd
//     layer wires the adapter via SetPhotoValidator).
//   - ValidatePhoto must be FAIL-CLOSED: any transport error, timeout,
//     5xx, or unexpected response is (0, false, err), never a pass.
//   - photoB64 is a base64 JPEG/PNG live capture. It is passed straight
//     through to PenCom and must never be stored or logged here (same rule
//     as Provider selfies).
//   - score is a similarity in [0,1]; matched is PenCom's verdict.
//   - Suggested adapter shape: `pencomrails.NewPhotoValidator(client)` in
//     the pencomrails package (or a small adapter in cmd) satisfying this
//     interface, wired in main via
//     `livenessEngine.SetPhotoValidator(adapter)`.
//
// HTTP mapping (service layer): ErrPhotoValidatorUnconfigured → 503 (or
// 501 where the route is not yet mounted); a (0,false,nil) verdict →
// 200 with matched=false.
package liveness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

// ErrPhotoValidatorUnconfigured is returned by the fail-closed default
// when no PenCom photo validator has been wired. Handlers should map it to
// 503 Service Unavailable (fail-closed: the exercise cannot proceed).
var ErrPhotoValidatorUnconfigured = errors.New("liveness: PenCom photo validator not configured (fail-closed)")

// PhotoValidator validates a live photo against PenCom's database for one
// RSA. Implementations MUST be fail-closed (see package contract above).
type PhotoValidator interface {
	ValidatePhoto(ctx context.Context, rsaID string, photoB64 string) (score float64, matched bool, err error)
}

// failClosedValidator is the default: unconfigured means unavailable,
// never a silent pass.
type failClosedValidator struct{}

func (failClosedValidator) ValidatePhoto(context.Context, string, string) (float64, bool, error) {
	return 0, false, ErrPhotoValidatorUnconfigured
}

// DevPhotoValidator is a deterministic dev/test implementation: a
// submission matches when the SHA-256 of the submitted photo bytes equals
// the reference hash registered for the RSA. Unknown RSAs return a clean
// non-match (no error), so tests can exercise both paths without a PenCom
// dependency. NEVER wire this in production.
type DevPhotoValidator struct {
	// ReferenceHashes maps rsaID -> lowercase hex SHA-256 of the reference
	// photo bytes.
	ReferenceHashes map[string]string
}

// ValidatePhoto implements PhotoValidator deterministically: score is 1.0
// on an exact hash match and 0.0 otherwise.
func (d DevPhotoValidator) ValidatePhoto(_ context.Context, rsaID string, photoB64 string) (float64, bool, error) {
	ref, ok := d.ReferenceHashes[rsaID]
	if !ok {
		return 0, false, nil
	}
	sum := sha256.Sum256([]byte(photoB64))
	if hex.EncodeToString(sum[:]) == ref {
		return 1.0, true, nil
	}
	return 0, false, nil
}

// SetPhotoValidator wires the PenCom photo validator (nil resets to the
// fail-closed default). The PenCas adapter from the pencomrails track is
// attached here by the cmd layer.
func (e *Engine) SetPhotoValidator(v PhotoValidator) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if v == nil {
		v = failClosedValidator{}
	}
	e.photoValidator = v
}

// ValidatePhoto verifies a live photo against PenCom's database through
// the configured PhotoValidator. With no validator wired it fails closed
// with ErrPhotoValidatorUnconfigured; any validator error is returned
// verbatim (already fail-closed by contract). The photo is never stored.
func (e *Engine) ValidatePhoto(ctx context.Context, rsaID string, photoB64 string) (float64, bool, error) {
	e.mu.Lock()
	v := e.photoValidator
	e.mu.Unlock()
	return v.ValidatePhoto(ctx, rsaID, photoB64)
}
