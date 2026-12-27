# First-party eBPF programs (Wave 31)

This document describes the two eBPF programs PFAEngine ships in
`internal/ebpf/`, their maps and attach points, the dual build path
(bpf2go/clang in CI vs. the pure-Go asm fallback), and what is — and is
not — verified. The orchestration layer around them is `cmd/ebpfd`.
For the Cilium/Tetragon layer (network policy, runtime enforcement) see
`docs/CILIUM-EBPF.md`.

## Verification tier statement (honest)

| Tier | What | Where verified |
|---|---|---|
| **Config** | Cilium CNPs + Tetragon policies parse, selectors match the deploy surface, ports match the port matrix | `scripts/validate-cilium.py` — runs hermetically in CI |
| **Program spec** | Instruction streams assemble, marshal, carry the right maps/verdicts/license; event codec round-trips | `go test ./internal/ebpf/` — **passes in this sandbox without privileges** |
| **Live load** | `bpf()` syscalls accepted, programs verified by the kernel, XDP/kprobe attached, counters move | **Not possible in this sandbox** (CapEff=0, no clang/bpftool). Belongs to the CI live-stack / first EKS bring-up; the load path is feature-detected (`CheckBPF`) and skipped with a log line everywhere else |

Nothing in this repo claims the programs were loaded on a live kernel in
the development sandbox. The sandbox user has `CapEff: 0x0`; `bpf()`
returns `EPERM`, and that is asserted by the tests (they skip with a log
line instead of pretending).

## Program inventory

### 1. XDP service guard — `xdp_service_guard`

- **Source of truth:** `internal/ebpf/csrc/xdp.c` (production),
  `internal/ebpf/xdp.go` (`XDPServiceGuardSpec`, pure-Go asm — identical
  semantics).
- **Attach point:** XDP on a configurable NIC (`ebpfd -iface`, default
  `eth0`), via netlink (`link.AttachXDP`).
- **Maps:** `pkt_count` — `BPF_MAP_TYPE_PERCPU_ARRAY`, key `u32`, value
  `u64`, 2 entries:
  - index 0 — every packet seen;
  - index 1 — packets dropped by the guard (only in drop mode).
  Per-CPU so increments need no atomics; userspace (`LoadedXDP.
  PacketCounters`) sums per-CPU slots on read.
- **Logic:** parse Ethernet → require IPv4 → require the full IPv4 header →
  compute the IHL-derived transport offset → bounds-check every access
  against `data_end` → count. With drop mode enabled
  (`ebpfd -drop-non-tcp`): IPv4 **non-TCP** traffic destined for the
  service port range **8080–8110** (api-gateway 8080 … storage-svc 8110;
  the port matrix in `deploy/k8s/cilium/network-policies.yaml`) is counted
  and `XDP_DROP`ped. Everything else `XDP_PASS`es.
- **Why it exists:** a pre-CNI, pre-conntrack tripwire in front of the
  service range. UDP floods or protocol scans aimed at the Go listeners
  are shed in the driver path before they cost socket memory; in count-only
  mode it is a zero-risk always-on packet census.
- **Verifier-visible properties asserted by unit tests:** program type
  `XDP`, license `GPL`, map reference present, ≥3 explicit `data_end`
  bounds checks, single-exit-per-verdict (exactly one `XDP_PASS` return in
  both variants, exactly one `XDP_DROP` return in drop mode, none in
  count-only mode), instruction stream marshals to the expected byte count,
  program is small (< 64 instructions) and reviewable.

### 2. TCP connect observer — `kprobe_tcp_connect`

- **Source of truth:** `internal/ebpf/csrc/tcpconnect.c` (production),
  `internal/ebpf/tcpconnect.go` (`TCPConnectSpec`, pure-Go asm).
- **Attach point:** kprobe on `tcp_connect` — the same hook Tetragon
  policy 3 (`alert-data-tier-egress`) uses, so the first-party flow audit
  and the Tetragon detection layer agree on what "an outbound connect" is.
- **Maps:** `flow_events` — `BPF_MAP_TYPE_RINGBUF`, 256 KiB (≈16k events
  in flight).
- **Event:** `FlowEvent` — 16 bytes: `pid_tgid` (`bpf_get_current_pid_tgid()`,
  TGID in the upper 32 bits) + `ktime_ns` (`bpf_ktime_get_ns()`). Wire
  layout and codec: `internal/ebpf/flow.go` (`Encode` / `DecodeFlowEvent`).
- **Logic:** reserve 16 bytes on the ring buffer → on `NULL` reservation
  (reader lag) return 0 silently → store pid/tgid + ktime → submit →
  return 0. **Observer contract: it never fails the connect.** Enforcement
  stays with Cilium policy (blocks) and Tetragon (kills); this program only
  *sees*.
- **Userspace:** `ringbuf.Reader` in `internal/ebpf/loader.go`; the
  record-consumption core (`ConsumeRecords`) is kernel-independent and
  unit-tested with injected sample records (2 well-formed + 1 truncated →
  2 delivered, 1 dropped).
- **Verifier-visible properties asserted by unit tests:** program type
  `Kprobe`, `AttachTo: tcp_connect`, license `GPL`, exactly one each of
  `ringbuf_reserve` / `ringbuf_submit` / `get_current_pid_tgid` /
  `ktime_get_ns` calls, exactly one return-0 exit, marshals cleanly.

## The daemon — `cmd/ebpfd`

`ebpfd` loads and attaches both programs **when privileges exist** and
serves Prometheus text metrics on `-metrics` (default `:9464`, plain
`net/http`, no framework):

```
ebpfd_up 1
ebpfd_bpf_enabled 0|1
ebpfd_xdp_packets_total <n>
ebpfd_xdp_dropped_total <n>
ebpfd_tcp_connect_events_total <n>
```

Fail-soft is the platform convention, and it applies twice:

1. **No privileges** (`CheckBPF` returns `EPERM` — the sandbox, or a node
   without `CAP_BPF`): the daemon logs one clear line
   (`eBPF unavailable … running NO-OP metrics-only mode`) and serves
   zeroed metrics with `ebpfd_bpf_enabled 0` — dashboards see a
   healthy-but-inert daemon instead of a crashloop.
2. **Per-program attach failure** (e.g. the NIC name is wrong): that
   program's metric stays at zero, the rest of the daemon keeps running.

Flags: `-iface` (XDP NIC), `-drop-non-tcp`, `-no-xdp`, `-no-tcpconnect`.

## Build path: bpf2go in CI vs. the asm fallback

| Path | When | How |
|---|---|---|
| **bpf2go (production)** | CI / release builds with clang + kernel headers | `go generate ./internal/ebpf/` runs the `bpf2go` directives in `internal/ebpf/gen.go`: compiles `csrc/xdp.c` twice (counter-only and `-DDROP_NON_TCP`) and `csrc/tcpconnect.c` for `bpfel`, emitting `xdp_bpfel.go`, `xdpdrop_bpfel.go`, `tcpconnect_bpfel.go` with embedded objects. Generated code is reviewed like any artifact. |
| **asm fallback (this repo, always available)** | Everywhere, incl. the sandbox | `XDPServiceGuardSpec` / `TCPConnectSpec` build the same programs instruction-by-instruction with `github.com/cilium/ebpf/asm` — no clang, no C toolchain. The instruction streams are what the unit tests verify and what `cmd/ebpfd` loads. |

The two paths are kept semantically identical by convention: the C sources
carry a "keep in sync" comment pointing at the Go constructors and vice
versa. If they ever diverge, the asm path is authoritative for the shipped
binary (it is what `ebpfd` links), and the divergence is a bug to fix in
the C.

Why keep the C at all? Because bpf2go/clang is the path a reviewer,
auditor, or upstream eBPF engineer can cross-check against kernel headers
and BTF; the asm path is how we stay buildable and testable in a
clang-free sandbox. Both are first-class.

## What these programs deliberately do NOT do

- **No payload inspection.** The XDP guard reads headers only; TLS
  termination and request authz remain application-layer
  (`internal/httpsrv`, APISIX/OpenAppSec at the edge).
- **No enforcement in the observer.** `kprobe_tcp_connect` cannot and does
  not block connections — that is Cilium policy (L3/L4/L7 blocks) and
  Tetragon (Sigkill enforcement, policies 1 and 5).
- **No replacement for Hubble.** Hubble already gives identity-aware flow
  visibility cluster-wide; the connect observer exists so the *node* has a
  dependency-free tripwire that works even if the Cilium agent is down, and
  as a minimal, auditable reference implementation of the platform's own
  eBPF code.
