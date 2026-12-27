package ebpf

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
)

func isBuiltinCall(fn asm.BuiltinFunc) func(asm.Instruction) bool {
	return func(ins asm.Instruction) bool {
		return ins.OpCode.JumpOp() == asm.Call && ins.Constant == int64(fn)
	}
}

func TestTCPConnectSpecProperties(t *testing.T) {
	spec := TCPConnectSpec()
	if spec.Type != ebpf.Kprobe {
		t.Errorf("type = %v, want Kprobe", spec.Type)
	}
	if spec.AttachTo != TCPConnectSymbol {
		t.Errorf("AttachTo = %q, want %q", spec.AttachTo, TCPConnectSymbol)
	}
	if spec.License != "GPL" {
		t.Errorf("license = %q, want GPL", spec.License)
	}
	if refs := instructionsWith(spec.Instructions, mapRef(MapFlowEvents)); len(refs) == 0 {
		t.Errorf("no reference to map %q", MapFlowEvents)
	}
	// The observer is exactly a reserve/submit pair plus pid_tgid + ktime.
	if got := instructionsWith(spec.Instructions, isBuiltinCall(asm.FnRingbufReserve)); len(got) != 1 {
		t.Errorf("ringbuf_reserve calls = %d, want 1", len(got))
	}
	if got := instructionsWith(spec.Instructions, isBuiltinCall(asm.FnRingbufSubmit)); len(got) != 1 {
		t.Errorf("ringbuf_submit calls = %d, want 1", len(got))
	}
	if got := instructionsWith(spec.Instructions, isBuiltinCall(asm.FnGetCurrentPidTgid)); len(got) != 1 {
		t.Errorf("get_current_pid_tgid calls = %d, want 1", len(got))
	}
	if got := instructionsWith(spec.Instructions, isBuiltinCall(asm.FnKtimeGetNs)); len(got) != 1 {
		t.Errorf("ktime_get_ns calls = %d, want 1", len(got))
	}
	// Observer contract: single exit returning 0 (never fails the connect).
	if exits := instructionsWith(spec.Instructions, isReturnTo(0)); len(exits) != 1 {
		t.Errorf("return-0 exits = %d, want exactly 1", len(exits))
	}

	var buf bytes.Buffer
	if err := spec.Instructions.Marshal(&buf, binary.LittleEndian); err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var want uint64
	for _, ins := range spec.Instructions {
		want += ins.Size() // LoadMapPtr is a double-wide instruction
	}
	if uint64(buf.Len()) != want {
		t.Errorf("marshalled %d bytes, want %d", buf.Len(), want)
	}
}

func TestTCPConnectCollection(t *testing.T) {
	cs := TCPConnectCollection()
	m, ok := cs.Maps[MapFlowEvents]
	if !ok {
		t.Fatalf("collection missing map %q", MapFlowEvents)
	}
	if m.Type != ebpf.RingBuf || m.MaxEntries != 256*1024 {
		t.Errorf("unexpected map spec: %+v", m)
	}
	if cs.Programs[TCPConnectProgramName] == nil {
		t.Errorf("collection missing program %q", TCPConnectProgramName)
	}
}

// TestTCPConnectLoadWhenPrivileged mirrors the XDP load smoke test: skipped
// (with a log line) where the process lacks CAP_BPF.
func TestTCPConnectLoadWhenPrivileged(t *testing.T) {
	if err := CheckBPF(); err != nil {
		t.Skipf("no eBPF load privileges (CapEff lacks CAP_BPF: %v) — "+
			"spec-level verification only", err)
	}
	coll, err := ebpf.NewCollection(TCPConnectCollection())
	if err != nil {
		t.Fatalf("load collection: %v", err)
	}
	defer coll.Close()
}
