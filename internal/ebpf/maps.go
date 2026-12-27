package ebpf

import (
	"github.com/cilium/ebpf"
)

// Map names shared by the C sources (bpf2go) and the asm constructors.
const (
	// MapPacketCount is the XDP accounting map: per-CPU array indexed by
	// counterKey*.
	MapPacketCount = "pkt_count"
	// MapFlowEvents is the ring buffer carrying FlowEvents from the TCP
	// connect observer to userspace.
	MapFlowEvents = "flow_events"
)

// Indexes into MapPacketCount.
const (
	counterKeyTotal   uint32 = 0 // every packet seen on the interface
	counterKeyDropped uint32 = 1 // non-TCP packets to the service range, dropped
)

// PacketCountMapSpec returns the per-CPU accounting map used by the XDP
// program. Per-CPU so increments need no atomics; userspace sums the
// per-CPU values when reading.
func PacketCountMapSpec() *ebpf.MapSpec {
	return &ebpf.MapSpec{
		Name:       MapPacketCount,
		Type:       ebpf.PerCPUArray,
		KeySize:    4, // uint32 counter key
		ValueSize:  8, // uint64 counter
		MaxEntries: 2, // counterKeyTotal, counterKeyDropped
	}
}

// FlowEventMapSpec returns the ring buffer map used by the TCP connect
// observer. 256 KiB == ~16k FlowEvents in flight before the kernel starts
// dropping (reader lag is surfaced as ebpfd_tcp_connect_events_lost_total
// in cmd/ebpfd via the ringbuf reader error path).
func FlowEventMapSpec() *ebpf.MapSpec {
	return &ebpf.MapSpec{
		Name:       MapFlowEvents,
		Type:       ebpf.RingBuf,
		KeySize:    0,
		ValueSize:  0,
		MaxEntries: 256 * 1024,
	}
}
