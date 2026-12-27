// PFAEngine XDP service guard — production eBPF C source.
//
// Build path (CI only — requires clang + kernel headers):
//     go generate ./internal/ebpf/        (see ../gen.go)
//
// The pure-Go constructor in ../xdp.go (XDPServiceGuardSpec) assembles the
// same instruction stream with github.com/cilium/ebpf/asm so the program
// is spec-verifiable without clang or kernel privileges. Keep the two in
// sync: semantics are
//   - count every packet in pkt_count[0];
//   - with DROP_NON_TCP defined, count + XDP_DROP IPv4 non-TCP packets
//     destined for [SERVICE_PORT_LO, SERVICE_PORT_HI];
//   - everything else XDP_PASS.

#include <linux/bpf.h>
#include <linux/if_ether.h>
#include <linux/ip.h>
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_endian.h>

#ifndef SERVICE_PORT_LO
#define SERVICE_PORT_LO 8080
#endif
#ifndef SERVICE_PORT_HI
#define SERVICE_PORT_HI 8110
#endif

#define COUNTER_TOTAL   0
#define COUNTER_DROPPED 1

struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 2);
	__type(key, __u32);
	__type(value, __u64);
} pkt_count SEC(".maps");

static __always_inline void bump(__u32 key)
{
	__u64 *value = bpf_map_lookup_elem(&pkt_count, &key);
	if (value)
		(*value)++;
}

SEC("xdp")
int xdp_service_guard(struct xdp_md *ctx)
{
	void *data = (void *)(long)ctx->data;
	void *data_end = (void *)(long)ctx->data_end;

	struct ethhdr *eth = data;
	if ((void *)(eth + 1) > data_end)
		goto pass;
	if (eth->h_proto != bpf_htons(ETH_P_IP))
		goto pass;

	struct iphdr *ip = (void *)(eth + 1);
	if ((void *)(ip + 1) > data_end)
		goto pass;

	__u8 proto = ip->protocol;
	void *l4 = (void *)ip + ip->ihl * 4;
	if (l4 + 4 > data_end)
		goto pass;

#ifdef DROP_NON_TCP
	if (proto != IPPROTO_TCP) {
		__u16 dport = bpf_ntohs(*(__u16 *)(l4 + 2));

		if (dport >= SERVICE_PORT_LO && dport <= SERVICE_PORT_HI) {
			bump(COUNTER_DROPPED);
			return XDP_DROP;
		}
	}
#endif

pass:
	bump(COUNTER_TOTAL);
	return XDP_PASS;
}

char __license[] SEC("license") = "GPL";
