package ebpf

import (
	"errors"
	"fmt"
	"net"
	"syscall"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/ringbuf"
)

// CheckBPF probes whether this process may create even a trivial eBPF map.
// It is the platform's fail-soft capability probe (same convention as the
// rest of PFAEngine: degrade, log, never crash). Returns nil when the
// kernel will accept loads; otherwise the wrapped kernel error (EPERM when
// the process lacks CAP_BPF/CAP_SYS_ADMIN — the sandbox case, EOPNOTSUPP /
// ENOSYS on kernels built without BPF).
func CheckBPF() error {
	m, err := ebpf.NewMap(&ebpf.MapSpec{
		Type:       ebpf.Array,
		KeySize:    4,
		ValueSize:  4,
		MaxEntries: 1,
	})
	if err != nil {
		return fmt.Errorf("ebpf capability probe: %w", err)
	}
	_ = m.Close()
	return nil
}

// IsPermission reports whether err is a privilege failure (CAP_BPF /
// CAP_SYS_ADMIN missing) as opposed to a real programming error.
func IsPermission(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES)
}

// LoadedXDP is a live XDP attachment: collection + netlink link + the
// accounting map. Construct only when CheckBPF() == nil.
type LoadedXDP struct {
	coll *ebpf.Collection
	link link.Link
}

// LoadAndAttachXDP loads the XDP service guard and attaches it to iface.
func LoadAndAttachXDP(iface string, dropNonTCP bool) (*LoadedXDP, error) {
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, fmt.Errorf("resolve iface %q: %w", iface, err)
	}
	coll, err := ebpf.NewCollection(XDPServiceGuardCollection(dropNonTCP))
	if err != nil {
		return nil, fmt.Errorf("load xdp collection: %w", err)
	}
	prog := coll.Programs[XDPProgramName]
	if prog == nil {
		coll.Close()
		return nil, fmt.Errorf("program %q missing after load", XDPProgramName)
	}
	l, err := link.AttachXDP(link.XDPOptions{
		Program:   prog,
		Interface: ifi.Index,
	})
	if err != nil {
		coll.Close()
		return nil, fmt.Errorf("attach xdp to %s: %w", iface, err)
	}
	return &LoadedXDP{coll: coll, link: l}, nil
}

// PacketCounters reads and sums the per-CPU accounting map.
func (l *LoadedXDP) PacketCounters() (total, dropped uint64, err error) {
	m := l.coll.Maps[MapPacketCount]
	if m == nil {
		return 0, 0, fmt.Errorf("map %q missing", MapPacketCount)
	}
	var perCPU0, perCPU1 []uint64
	if err := m.Lookup(counterKeyTotal, &perCPU0); err != nil {
		return 0, 0, fmt.Errorf("read total counter: %w", err)
	}
	if err := m.Lookup(counterKeyDropped, &perCPU1); err != nil {
		return 0, 0, fmt.Errorf("read dropped counter: %w", err)
	}
	for _, v := range perCPU0 {
		total += v
	}
	for _, v := range perCPU1 {
		dropped += v
	}
	return total, dropped, nil
}

// Close detaches the program and releases the collection.
func (l *LoadedXDP) Close() error {
	l.link.Close()
	l.coll.Close()
	return nil
}

// LoadedTCPConnect is a live kprobe attachment plus its ring-buffer reader.
type LoadedTCPConnect struct {
	coll   *ebpf.Collection
	link   link.Link
	Reader *ringbuf.Reader
}

// LoadAndAttachTCPConnect loads the connect observer and attaches it to
// tcp_connect.
func LoadAndAttachTCPConnect() (*LoadedTCPConnect, error) {
	coll, err := ebpf.NewCollection(TCPConnectCollection())
	if err != nil {
		return nil, fmt.Errorf("load tcpconnect collection: %w", err)
	}
	prog := coll.Programs[TCPConnectProgramName]
	if prog == nil {
		coll.Close()
		return nil, fmt.Errorf("program %q missing after load", TCPConnectProgramName)
	}
	l, err := link.Kprobe(TCPConnectSymbol, prog, nil)
	if err != nil {
		coll.Close()
		return nil, fmt.Errorf("attach kprobe %s: %w", TCPConnectSymbol, err)
	}
	m := coll.Maps[MapFlowEvents]
	if m == nil {
		l.Close()
		coll.Close()
		return nil, fmt.Errorf("map %q missing", MapFlowEvents)
	}
	rd, err := ringbuf.NewReader(m)
	if err != nil {
		l.Close()
		coll.Close()
		return nil, fmt.Errorf("ringbuf reader: %w", err)
	}
	return &LoadedTCPConnect{coll: coll, link: l, Reader: rd}, nil
}

// Close detaches the probe and releases reader + collection.
func (l *LoadedTCPConnect) Close() error {
	l.Reader.Close()
	l.link.Close()
	l.coll.Close()
	return nil
}
