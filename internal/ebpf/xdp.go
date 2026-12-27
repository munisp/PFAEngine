package ebpf

import (
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
)

// XDP verdicts (linux/bpf.h).
const (
	xdpAborted = 0
	xdpDrop    = 1
	xdpPass    = 2
)

// xdp_md field offsets (uapi/linux/bpf.h).
const (
	xdpData    = 0 // __u32 data
	xdpDataEnd = 4 // __u32 data_end
)

// ethProtoIPv4 is the wire value of the IPv4 ethertype.
const ethProtoIPv4 = 0x0800

// ipProtoTCP is the IPv4 protocol number for TCP.
const ipProtoTCP = 6

// ServicePortLo / ServicePortHi bound the platform's service listener
// range (api-gateway 8080 .. storage-svc 8110; see the port matrix in
// deploy/k8s/cilium/network-policies.yaml). The optional drop rule only
// applies inside this range.
const (
	ServicePortLo = 8080
	ServicePortHi = 8110
)

// XDPProgramName is the symbol both the C source and the asm constructor
// expose for the XDP program.
const XDPProgramName = "xdp_service_guard"

// XDPServiceGuardSpec assembles the XDP service guard in pure Go.
//
// Semantics (identical to xdp.c — see docs/EBPF-PROGRAMS.md):
//
//   - every packet is counted in pkt_count[counterKeyTotal];
//   - if dropNonTCP is set, a packet that is IPv4, NOT TCP, and destined
//     for a port in [ServicePortLo, ServicePortHi] is counted in
//     pkt_count[counterKeyDropped] and dropped (XDP_DROP);
//   - everything else passes (XDP_PASS).
//
// The program is deliberately verifier-conservative: every packet access
// is preceded by an explicit data_end bounds check, the map key is built
// on the stack, and there is a single return site per verdict.
func XDPServiceGuardSpec(dropNonTCP bool) *ebpf.ProgramSpec {
	insns := asm.Instructions{
		// r2 = ctx->data, r3 = ctx->data_end
		asm.LoadMem(asm.R2, asm.R1, xdpData, asm.Word),
		asm.LoadMem(asm.R3, asm.R1, xdpDataEnd, asm.Word),

		// if (data + 14 > data_end) goto count_pass  (no full eth header)
		asm.Mov.Reg(asm.R4, asm.R2),
		asm.Add.Imm(asm.R4, 14),
		asm.JGT.Reg(asm.R4, asm.R3, "count_pass"),

		// r5 = eth->h_proto; if (r5 != htons(ETH_P_IP)) goto count_pass
		asm.LoadMem(asm.R5, asm.R2, 12, asm.Half),
		asm.HostTo(asm.BE, asm.R5, asm.Half),
		asm.JNE.Imm(asm.R5, ethProtoIPv4, "count_pass"),

		// if (data + 14 + 20 > data_end) goto count_pass (min IPv4 hdr)
		asm.Mov.Reg(asm.R4, asm.R2),
		asm.Add.Imm(asm.R4, 34),
		asm.JGT.Reg(asm.R4, asm.R3, "count_pass"),

		// r5 = ip->protocol
		asm.LoadMem(asm.R5, asm.R2, 23, asm.Byte),

		// r6 = (ip->ihl & 0x0f) * 4  — L4 header length offset
		asm.LoadMem(asm.R6, asm.R2, 14, asm.Byte),
		asm.And.Imm(asm.R6, 0x0f),
		asm.Mul.Imm(asm.R6, 4),

		// r7 = transport header start = data + 14 + r6
		asm.Mov.Reg(asm.R7, asm.R2),
		asm.Add.Imm(asm.R7, 14),
		asm.Add.Reg(asm.R7, asm.R6),

		// if (r7 + 4 > data_end) goto count_pass  (src+dst port)
		asm.Mov.Reg(asm.R4, asm.R7),
		asm.Add.Imm(asm.R4, 4),
		asm.JGT.Reg(asm.R4, asm.R3, "count_pass"),
	}

	if dropNonTCP {
		insns = append(insns,
			// if (ip->protocol == TCP) goto count_pass
			asm.JEq.Imm(asm.R5, ipProtoTCP, "count_pass"),

			// r8 = ntohs(l4->dest)
			asm.LoadMem(asm.R8, asm.R7, 2, asm.Half),
			asm.HostTo(asm.BE, asm.R8, asm.Half),

			// if (dport < ServicePortLo || dport > ServicePortHi) pass
			asm.JLT.Imm(asm.R8, ServicePortLo, "count_pass"),
			asm.JGT.Imm(asm.R8, ServicePortHi, "count_pass"),

			// Non-TCP traffic aimed at the service range: count + drop.
			// *(u32*)(r10-4) = counterKeyDropped
			asm.StoreImm(asm.R10, -4, int64(counterKeyDropped), asm.Word),
			asm.Mov.Reg(asm.R9, asm.R10),
			asm.Add.Imm(asm.R9, -4),
			asm.LoadMapPtr(asm.R1, 0).WithReference(MapPacketCount),
			asm.Mov.Reg(asm.R2, asm.R9),
			asm.FnMapLookupElem.Call(),
			// if (value == NULL) goto drop
			asm.JEq.Imm(asm.R0, 0, "drop"),
			// *value += 1
			asm.LoadMem(asm.R8, asm.R0, 0, asm.DWord),
			asm.Add.Imm(asm.R8, 1),
			asm.StoreMem(asm.R0, 0, asm.R8, asm.DWord),
			// return XDP_DROP
			asm.Mov.Imm(asm.R0, xdpDrop).WithSymbol("drop"),
			asm.Return(),
		)
	}

	// count_pass: pkt_count[counterKeyTotal]++ ; return XDP_PASS
	insns = append(insns,
		asm.StoreImm(asm.R10, -4, int64(counterKeyTotal), asm.Word).WithSymbol("count_pass"),
		asm.Mov.Reg(asm.R9, asm.R10),
		asm.Add.Imm(asm.R9, -4),
		asm.LoadMapPtr(asm.R1, 0).WithReference(MapPacketCount),
		asm.Mov.Reg(asm.R2, asm.R9),
		asm.FnMapLookupElem.Call(),
		// if (value == NULL) goto pass
		asm.JEq.Imm(asm.R0, 0, "pass"),
		asm.LoadMem(asm.R8, asm.R0, 0, asm.DWord),
		asm.Add.Imm(asm.R8, 1),
		asm.StoreMem(asm.R0, 0, asm.R8, asm.DWord),
		// return XDP_PASS
		asm.Mov.Imm(asm.R0, xdpPass).WithSymbol("pass"),
		asm.Return(),
	)

	return &ebpf.ProgramSpec{
		Name:         XDPProgramName,
		Type:         ebpf.XDP,
		License:      "GPL",
		Instructions: insns,
	}
}

// XDPServiceGuardCollection wires the XDP program and its map into a loadable
// CollectionSpec (used by cmd/ebpfd when privileges exist; constructing the
// spec itself never touches the kernel).
func XDPServiceGuardCollection(dropNonTCP bool) *ebpf.CollectionSpec {
	return &ebpf.CollectionSpec{
		Maps: map[string]*ebpf.MapSpec{
			MapPacketCount: PacketCountMapSpec(),
		},
		Programs: map[string]*ebpf.ProgramSpec{
			XDPProgramName: XDPServiceGuardSpec(dropNonTCP),
		},
	}
}
