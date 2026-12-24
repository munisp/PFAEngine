package member

import (
	"errors"
	"sync"
	"testing"

	"github.com/munisp/pfaengine/internal/events"
)

type fakeBus struct {
	mu   sync.Mutex
	envs []events.Envelope
}

func (f *fakeBus) Publish(e events.Envelope) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.envs = append(f.envs, e)
}

func (f *fakeBus) topics() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.envs))
	for _, e := range f.envs {
		out = append(out, e.Topic)
	}
	return out
}

func openRSA(t *testing.T, r *Registry, tenant string) *RSA {
	t.Helper()
	p := r.CreatePerson(tenant, "PIN Holder", "1985-05-05", "+234800", "pin@example.com")
	rsa, err := r.OpenRSA(tenant, p.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	return rsa
}

func TestAckPINTransitionsAndIdempotency(t *testing.T) {
	r := NewRegistry()
	bus := &fakeBus{}
	r.SetBus(bus)
	rsa := openRSA(t, r, "t1")
	if rsa.PINStatus != PINRequested {
		t.Fatalf("new RSA PIN status = %s, want REQUESTED", rsa.PINStatus)
	}
	if err := r.AckPIN(rsa.ID, "PEN100001"); err != nil {
		t.Fatal(err)
	}
	got, _ := r.GetRSA(rsa.ID)
	if got.PINStatus != PINIssued || got.PIN != "PEN100001" {
		t.Fatalf("after ack: %+v", got)
	}
	// Idempotent replay with the same PIN.
	if err := r.AckPIN(rsa.ID, "PEN100001"); err != nil {
		t.Fatalf("replay ack: %v", err)
	}
	// A different PIN on an issued RSA is rejected.
	if err := r.AckPIN(rsa.ID, "PEN200002"); !errors.Is(err, ErrPINAlreadyIssued) {
		t.Fatalf("re-issue: %v", err)
	}
	// The PIN resolves via the byPIN index.
	if byPIN, ok := r.RSAByPIN("PEN100001"); !ok || byPIN.ID != rsa.ID {
		t.Fatalf("RSAByPIN: %+v ok=%v", byPIN, ok)
	}
	ts := bus.topics()
	if len(ts) != 1 || ts[0] != events.TopicRSAPINIssued {
		t.Fatalf("topics = %v, want [%s]", ts, events.TopicRSAPINIssued)
	}
}

func TestAckPINDuplicateAcrossRSAs(t *testing.T) {
	r := NewRegistry()
	a := openRSA(t, r, "t1")
	b := openRSA(t, r, "t1")
	if err := r.AckPIN(a.ID, "PEN100001"); err != nil {
		t.Fatal(err)
	}
	if err := r.AckPIN(b.ID, "PEN100001"); !errors.Is(err, ErrDuplicatePIN) {
		t.Fatalf("duplicate pin across RSAs: %v", err)
	}
	if err := r.AckPIN("rsa-999", "PEN300003"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown rsa: %v", err)
	}
}

func TestFailPINAndReAck(t *testing.T) {
	r := NewRegistry()
	bus := &fakeBus{}
	r.SetBus(bus)
	rsa := openRSA(t, r, "t1")

	if err := r.FailPIN(rsa.ID, ""); !errors.Is(err, ErrReasonRequired) {
		t.Fatalf("empty reason: %v", err)
	}
	if err := r.FailPIN("rsa-999", "duplicate biometrics"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown rsa: %v", err)
	}
	if err := r.FailPIN(rsa.ID, "duplicate biometrics at PenCom"); err != nil {
		t.Fatal(err)
	}
	got, _ := r.GetRSA(rsa.ID)
	if got.PINStatus != PINFailed || got.PINFailReason == "" {
		t.Fatalf("after fail: %+v", got)
	}
	// Idempotent replay, then a fresh reason updates the record.
	if err := r.FailPIN(rsa.ID, "duplicate biometrics at PenCom"); err != nil {
		t.Fatalf("replay fail: %v", err)
	}
	if err := r.FailPIN(rsa.ID, "registry timeout"); err != nil {
		t.Fatal(err)
	}
	got, _ = r.GetRSA(rsa.ID)
	if got.PINFailReason != "registry timeout" {
		t.Fatalf("reason update: %+v", got)
	}
	// PenCom re-processing succeeds: FAILED -> ISSUED.
	if err := r.AckPIN(rsa.ID, "PEN400004"); err != nil {
		t.Fatalf("ack after fail: %v", err)
	}
	got, _ = r.GetRSA(rsa.ID)
	if got.PINStatus != PINIssued || got.PIN != "PEN400004" || got.PINFailReason != "" {
		t.Fatalf("after re-ack: %+v", got)
	}
	// An issued PIN can never fail.
	if err := r.FailPIN(rsa.ID, "late failure"); !errors.Is(err, ErrPINAlreadyIssued) {
		t.Fatalf("fail after issue: %v", err)
	}
	ts := bus.topics()
	if len(ts) != 3 || ts[0] != events.TopicRSAPINFailed || ts[1] != events.TopicRSAPINFailed || ts[2] != events.TopicRSAPINIssued {
		t.Fatalf("topics = %v, want [rsa.pin.failed rsa.pin.failed rsa.pin.issued]", ts)
	}
}

func TestRSAByPerson(t *testing.T) {
	r := NewRegistry()
	p := r.CreatePerson("t1", "PIN Holder", "1985-05-05", "+234800", "pin@example.com")
	rsa, err := r.OpenRSA("t1", p.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := r.RSAByPerson(p.ID)
	if !ok || got.ID != rsa.ID {
		t.Fatalf("RSAByPerson: %+v ok=%v", got, ok)
	}
	if _, ok := r.RSAByPerson("prs-999"); ok {
		t.Fatal("unknown person must not resolve")
	}
	// Nil-registry safety (repo convention).
	var nilReg *Registry
	if _, ok := nilReg.RSAByPerson(p.ID); ok {
		t.Fatal("nil registry must not resolve")
	}
	if err := nilReg.AckPIN(rsa.ID, "PEN1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nil registry ack: %v", err)
	}
	if err := nilReg.FailPIN(rsa.ID, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nil registry fail: %v", err)
	}
	nilReg.SetBus(nil) // must not panic
}
