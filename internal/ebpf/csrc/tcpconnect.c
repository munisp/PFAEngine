// PFAEngine TCP connect observer — production eBPF C source.
//
// Build path (CI only — requires clang + kernel headers):
//     go generate ./internal/ebpf/        (see ../gen.go)
//
// The pure-Go constructor in ../tcpconnect.go (TCPConnectSpec) assembles
// the same instruction stream with github.com/cilium/ebpf/asm. Keep the two
// in sync: one 16-byte FlowEvent (pid_tgid, ktime_ns) per tcp_connect()
// entry, submitted to the flow_events ring buffer. Observer only — always
// returns 0, never fails the connect; enforcement stays with Cilium
// network policy and Tetragon (policy 3 uses the same hook).

#include <linux/bpf.h>
#include <bpf/bpf_helpers.h>

struct flow_event {
	__u64 pid_tgid; /* bpf_get_current_pid_tgid(): tgid << 32 | pid */
	__u64 ktime_ns; /* bpf_ktime_get_ns() at connect entry */
};

struct {
	__uint(type, BPF_MAP_TYPE_RINGBUF);
	__uint(max_entries, 256 * 1024);
} flow_events SEC(".maps");

SEC("kprobe/tcp_connect")
int kprobe_tcp_connect(void *ctx)
{
	struct flow_event *e = bpf_ringbuf_reserve(&flow_events, sizeof(*e), 0);

	if (!e)
		return 0;

	e->pid_tgid = bpf_get_current_pid_tgid();
	e->ktime_ns = bpf_ktime_get_ns();
	bpf_ringbuf_submit(e, 0);
	return 0;
}

char __license[] SEC("license") = "GPL";
