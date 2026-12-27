package ebpf

import (
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
)

// TCPConnectProgramName is the symbol both the C source and the asm
// constructor expose for the flow-audit observer.
const TCPConnectProgramName = "kprobe_tcp_connect"

// TCPConnectSymbol is the kernel function the observer attaches to — the
// same hook Tetragon policy 3 (alert-data-tier-egress) uses, so the two
// layers agree on what "an outbound connect" means.
const TCPConnectSymbol = "tcp_connect"

// FlowEventSize is the fixed wire size of FlowEvent on the ring buffer.
const FlowEventSize = 16

// TCPConnectSpec assembles the TCP connect observer in pure Go.
//
// Semantics (identical to tcpconnect.c): on every tcp_connect() entry,
// reserve 16 bytes on the flow_events ring buffer, store
// bpf_get_current_pid_tgid() and bpf_ktime_get_ns(), and submit. The
// program never fails the syscall (always returns 0) — it is an observer,
// not an enforcer; enforcement stays with Cilium policy + Tetragon.
//
// Verifier-visible properties: single map reference (flow_events), one
// reserve/submit pair, NULL-checked reservation, no packet pointer
// arithmetic, single exit.
func TCPConnectSpec() *ebpf.ProgramSpec {
	insns := asm.Instructions{
		// r7 = bpf_get_current_pid_tgid()
		asm.FnGetCurrentPidTgid.Call(),
		asm.Mov.Reg(asm.R7, asm.R0),

		// r0 = bpf_ringbuf_reserve(flow_events, FlowEventSize, 0)
		asm.LoadMapPtr(asm.R1, 0).WithReference(MapFlowEvents),
		asm.Mov.Imm(asm.R2, FlowEventSize),
		asm.Mov.Imm(asm.R3, 0),
		asm.FnRingbufReserve.Call(),

		// if (r0 == NULL) goto out
		asm.JEq.Imm(asm.R0, 0, "out"),
		asm.Mov.Reg(asm.R8, asm.R0),

		// event->pid_tgid = r7
		asm.StoreMem(asm.R8, 0, asm.R7, asm.DWord),

		// event->ktime_ns = bpf_ktime_get_ns()
		asm.FnKtimeGetNs.Call(),
		asm.StoreMem(asm.R8, 8, asm.R0, asm.DWord),

		// bpf_ringbuf_submit(event, 0)
		asm.Mov.Reg(asm.R1, asm.R8),
		asm.Mov.Imm(asm.R2, 0),
		asm.FnRingbufSubmit.Call(),

		// return 0 (observer: never fail the connect)
		asm.Mov.Imm(asm.R0, 0).WithSymbol("out"),
		asm.Return(),
	}

	return &ebpf.ProgramSpec{
		Name:         TCPConnectProgramName,
		Type:         ebpf.Kprobe,
		AttachTo:     TCPConnectSymbol,
		License:      "GPL",
		Instructions: insns,
	}
}

// TCPConnectCollection wires the observer program and its ring buffer into
// a loadable CollectionSpec (see XDPServiceGuardCollection).
func TCPConnectCollection() *ebpf.CollectionSpec {
	return &ebpf.CollectionSpec{
		Maps: map[string]*ebpf.MapSpec{
			MapFlowEvents: FlowEventMapSpec(),
		},
		Programs: map[string]*ebpf.ProgramSpec{
			TCPConnectProgramName: TCPConnectSpec(),
		},
	}
}
