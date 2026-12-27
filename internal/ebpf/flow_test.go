package ebpf

import (
	"testing"
)

func TestFlowEventCodecRoundTrip(t *testing.T) {
	in := FlowEvent{PIDTGID: uint64(4321)<<32 | uint64(1234), KtimeNS: 0xdeadbeef}
	b := in.Encode()
	if len(b) != FlowEventSize {
		t.Fatalf("encoded size = %d, want %d", len(b), FlowEventSize)
	}
	out, err := DecodeFlowEvent(b[:])
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out != in {
		t.Errorf("round trip: got %+v, want %+v", out, in)
	}
	if out.PID() != 1234 || out.TGID() != 4321 {
		t.Errorf("PID/TGID split: pid=%d tgid=%d, want 1234/4321",
			out.PID(), out.TGID())
	}
}

func TestDecodeFlowEventRejectsBadSize(t *testing.T) {
	for _, n := range []int{0, 8, FlowEventSize - 1, FlowEventSize + 1, 64} {
		if _, err := DecodeFlowEvent(make([]byte, n)); err == nil {
			t.Errorf("size %d: expected error, got nil", n)
		}
	}
}

// TestConsumeRecordsInjectedSamples is the userspace-reader test with
// injected sample events (no kernel required): two well-formed records and
// one truncated record exercise the deliver/drop accounting.
func TestConsumeRecordsInjectedSamples(t *testing.T) {
	e1 := FlowEvent{PIDTGID: uint64(100)<<32 | 7, KtimeNS: 111}
	e2 := FlowEvent{PIDTGID: uint64(200)<<32 | 8, KtimeNS: 222}
	b1, b2 := e1.Encode(), e2.Encode()
	truncated := b1[:FlowEventSize-4]

	records := [][]byte{b1[:], b2[:], truncated}
	var got []FlowEvent
	consumed, dropped := ConsumeRecords(records, func(ev FlowEvent) {
		got = append(got, ev)
	})

	if consumed != 2 || dropped != 1 {
		t.Errorf("consumed=%d dropped=%d, want 2/1", consumed, dropped)
	}
	if len(got) != 2 || got[0] != e1 || got[1] != e2 {
		t.Errorf("delivered events = %+v, want [%+v %+v]", got, e1, e2)
	}
}

func TestConsumeRecordsEmpty(t *testing.T) {
	called := false
	consumed, dropped := ConsumeRecords(nil, func(FlowEvent) { called = true })
	if consumed != 0 || dropped != 0 || called {
		t.Errorf("empty batch: consumed=%d dropped=%d called=%v", consumed, dropped, called)
	}
}
