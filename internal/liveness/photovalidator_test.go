package liveness

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
)

// Fail-closed default: no validator wired means ErrPhotoValidatorUnconfigured
// (handlers map to 503), never a pass.
func TestPhotoValidatorFailClosedDefault(t *testing.T) {
	e := New(0)
	_, matched, err := e.ValidatePhoto(context.Background(), "rsa-1", "cGhvdG8=")
	if !errors.Is(err, ErrPhotoValidatorUnconfigured) || matched {
		t.Fatalf("default must fail closed: matched=%v err=%v", matched, err)
	}
	// nil reset keeps the fail-closed default.
	e.SetPhotoValidator(nil)
	if _, _, err := e.ValidatePhoto(context.Background(), "rsa-1", "cGhvdG8="); !errors.Is(err, ErrPhotoValidatorUnconfigured) {
		t.Fatalf("nil reset must restore fail-closed default: %v", err)
	}
}

func photoHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Deterministic dev implementation: exact hash match passes, anything else
// returns a clean non-match.
func TestDevPhotoValidator(t *testing.T) {
	ref := "ref-photo-bytes"
	d := DevPhotoValidator{ReferenceHashes: map[string]string{"rsa-1": photoHash(ref)}}
	e := New(0)
	e.SetPhotoValidator(d)

	score, matched, err := e.ValidatePhoto(context.Background(), "rsa-1", ref)
	if err != nil || !matched || score != 1.0 {
		t.Fatalf("exact match: score=%v matched=%v err=%v", score, matched, err)
	}
	score, matched, err = e.ValidatePhoto(context.Background(), "rsa-1", "different-bytes")
	if err != nil || matched || score != 0 {
		t.Fatalf("mismatch: score=%v matched=%v err=%v", score, matched, err)
	}
	if _, matched, err := e.ValidatePhoto(context.Background(), "rsa-unknown", ref); err != nil || matched {
		t.Fatalf("unknown rsa must be a clean non-match: matched=%v err=%v", matched, err)
	}
}

// PenCas adapter contract: adapter errors propagate (fail-closed) and are
// never converted into a pass.
type errValidator struct{ err error }

func (v errValidator) ValidatePhoto(context.Context, string, string) (float64, bool, error) {
	return 0, false, v.err
}

func TestPhotoValidatorErrorsPropagate(t *testing.T) {
	want := errors.New("pencas unreachable")
	e := New(0)
	e.SetPhotoValidator(errValidator{err: want})
	_, matched, err := e.ValidatePhoto(context.Background(), "rsa-1", "cGhvdG8=")
	if !errors.Is(err, want) || matched {
		t.Fatalf("adapter error must propagate: matched=%v err=%v", matched, err)
	}
}
