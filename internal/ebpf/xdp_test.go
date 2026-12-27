package ebpf

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
)

// instructionsWith returns the instructions for which pred holds.
func instructionsWith(insns asm.Instructions, pred func(asm.Instruction) bool) []asm.Instruction {
	var out []asm.Instruction
	for _, ins := range insns {
		if pred(ins) {
			out = append(out, ins)
		}
	}
	return out
}

func isReturnTo(r0val int64) func(asm.Instruction) bool {
	return func(ins asm.Instruction) bool {
		return ins.Dst == asm.R0 && ins.OpCode.ALUOp() == asm.Mov && ins.Constant == r0val
	}
}

func mapRef(name string) func(asm.Instruction) bool {
	return func(ins asm.Instruction) bool { return ins.Reference() == name }
}

func dataEndCheck(ins asm.Instruction) bool {
	// Every packet bounds check is a JGT against R3 (data_end).
	return ins.OpCode.JumpOp() == asm.JGT && ins.Src == asm.R3
}

func TestXDPServiceGuardSpecProperties(t *testing.T) {
	for _, drop := range []bool{false, true} {
		spec := XDPServiceGuardSpec(drop)
		if spec.Type != ebpf.XDP {
			t.Errorf("drop=%v: type = %v, want XDP", drop, spec.Type)
		}
		if spec.License != "GPL" {
			t.Errorf("drop=%v: license = %q, want GPL", drop, spec.License)
		}
		if spec.Name != XDPProgramName {
			t.Errorf("drop=%v: name = %q, want %q", drop, spec.Name, XDPProgramName)
		}

		// The program must reference the accounting map.
		if refs := instructionsWith(spec.Instructions, mapRef(MapPacketCount)); len(refs) == 0 {
			t.Errorf("drop=%v: no reference to map %q", drop, MapPacketCount)
		}
		// Verifier-visible: at least three explicit data_end bounds checks
		// (eth header, IPv4 header, transport ports).
		if checks := instructionsWith(spec.Instructions, dataEndCheck); len(checks) < 3 {
			t.Errorf("drop=%v: only %d data_end bounds checks, want >= 3",
				drop, len(checks))
		}
	}
}

func TestXDPServiceGuardVerdicts(t *testing.T) {
	passOnly := XDPServiceGuardSpec(false)
	if drops := instructionsWith(passOnly.Instructions, isReturnTo(xdpDrop)); len(drops) != 0 {
		t.Errorf("count-only variant must never drop; found %d XDP_DROP returns", len(drops))
	}
	if passes := instructionsWith(passOnly.Instructions, isReturnTo(xdpPass)); len(passes) != 1 {
		t.Errorf("count-only variant: %d XDP_PASS returns, want exactly 1 (single exit)", len(passes))
	}

	guard := XDPServiceGuardSpec(true)
	if drops := instructionsWith(guard.Instructions, isReturnTo(xdpDrop)); len(drops) != 1 {
		t.Errorf("guard variant: %d XDP_DROP returns, want exactly 1", len(drops))
	}
	if passes := instructionsWith(guard.Instructions, isReturnTo(xdpPass)); len(passes) != 1 {
		t.Errorf("guard variant: %d XDP_PASS returns, want exactly 1", len(passes))
	}
	// The drop variant is strictly larger (guard block prepended).
	if len(guard.Instructions) <= len(passOnly.Instructions) {
		t.Errorf("guard variant (%d insns) should exceed count-only (%d)",
			len(guard.Instructions), len(passOnly.Instructions))
	}
}

func TestXDPServiceGuardMarshal(t *testing.T) {
	for _, drop := range []bool{false, true} {
		spec := XDPServiceGuardSpec(drop)
		var buf bytes.Buffer
		if err := spec.Instructions.Marshal(&buf, binary.LittleEndian); err != nil {
			t.Fatalf("drop=%v: marshal: %v", drop, err)
		}
		// LoadMapPtr (64-bit immediate) encodes as two slots; Instruction.Size
		// accounts for that.
		var want uint64
		for _, ins := range spec.Instructions {
			want += ins.Size()
		}
		if uint64(buf.Len()) != want {
			t.Errorf("drop=%v: marshalled %d bytes, want %d (%d instructions)",
				drop, buf.Len(), want, len(spec.Instructions))
		}
		// Instruction stream is small and bounded — well under the 1M-insn
		// verifier limit and, more importantly, reviewable.
		if len(spec.Instructions) > 64 {
			t.Errorf("drop=%v: %d instructions, expected a small reviewable program (<= 64)",
				drop, len(spec.Instructions))
		}
	}
}

func TestXDPServiceGuardCollection(t *testing.T) {
	cs := XDPServiceGuardCollection(true)
	m, ok := cs.Maps[MapPacketCount]
	if !ok {
		t.Fatalf("collection missing map %q", MapPacketCount)
	}
	if m.Type != ebpf.PerCPUArray || m.KeySize != 4 || m.ValueSize != 8 || m.MaxEntries != 2 {
		t.Errorf("unexpected map spec: %+v", m)
	}
	if cs.Programs[XDPProgramName] == nil {
		t.Errorf("collection missing program %q", XDPProgramName)
	}
}

// TestXDPServiceGuardLoadWhenPrivileged is the live-load smoke test. In the
// sandbox (CapEff=0) the capability probe fails with EPERM and the test
// skips with a log line — per the platform's fail-soft convention, the
// instruction stream is verified instead (above). Live loading is exercised
// by the CI live-stack / first EKS bring-up.
func TestXDPServiceGuardLoadWhenPrivileged(t *testing.T) {
	if err := CheckBPF(); err != nil {
		t.Skipf("no eBPF load privileges (CapEff lacks CAP_BPF: %v) — "+
			"spec-level verification only", err)
	}
	coll, err := ebpf.NewCollection(XDPServiceGuardCollection(false))
	if err != nil {
		t.Fatalf("load collection: %v", err)
	}
	defer coll.Close()
	total, _, err := (&LoadedXDP{coll: coll}).PacketCounters()
	if err != nil {
		t.Fatalf("read counters: %v", err)
	}
	if total != 0 {
		t.Errorf("fresh counter map: total = %d, want 0", total)
	}
}
