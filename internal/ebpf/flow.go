package ebpf

import (
	"encoding/binary"
	"fmt"
)

// FlowEvent is one TCP-connect observation emitted by the kprobe observer
// over the flow_events ring buffer. Layout matches the 16-byte reservation
// in TCPConnectSpec / tcpconnect.c.
type FlowEvent struct {
	// PIDTGID is the raw bpf_get_current_pid_tgid() value:
	// TGID (process) in the upper 32 bits, PID (thread) in the lower.
	PIDTGID uint64
	// KtimeNS is bpf_ktime_get_ns() at connect entry (monotonic).
	KtimeNS uint64
}

// PID returns the thread id that initiated the connect.
func (e FlowEvent) PID() uint32 { return uint32(e.PIDTGID) }

// TGID returns the process id that initiated the connect.
func (e FlowEvent) TGID() uint32 { return uint32(e.PIDTGID >> 32) }

// Encode serialises the event in its on-the-wire (ring buffer) form.
func (e FlowEvent) Encode() [FlowEventSize]byte {
	var b [FlowEventSize]byte
	binary.LittleEndian.PutUint64(b[0:8], e.PIDTGID)
	binary.LittleEndian.PutUint64(b[8:16], e.KtimeNS)
	return b
}

// DecodeFlowEvent parses one ring-buffer record. Records that do not have
// exactly FlowEventSize bytes are rejected — a size mismatch means the
// kernel program and userspace disagree on the layout and every record is
// suspect.
func DecodeFlowEvent(b []byte) (FlowEvent, error) {
	if len(b) != FlowEventSize {
		return FlowEvent{}, fmt.Errorf("ebpf: flow event size %d, want %d",
			len(b), FlowEventSize)
	}
	return FlowEvent{
		PIDTGID: binary.LittleEndian.Uint64(b[0:8]),
		KtimeNS: binary.LittleEndian.Uint64(b[8:16]),
	}, nil
}

// ConsumeRecords decodes a batch of raw ring-buffer records and delivers
// well-formed events to sink. It returns how many records were delivered
// and how many were dropped as malformed. This is the unit-testable core
// of the ringbuf reader loop: the kernel-side reader (reader.go) calls it
// per poll, and tests inject synthetic records directly.
func ConsumeRecords(records [][]byte, sink func(FlowEvent)) (consumed, dropped int) {
	for _, rec := range records {
		ev, err := DecodeFlowEvent(rec)
		if err != nil {
			dropped++
			continue
		}
		sink(ev)
		consumed++
	}
	return consumed, dropped
}
