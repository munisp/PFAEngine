// Package ebpf holds PFAEngine's first-party eBPF programs and their
// userspace scaffolding (Wave 31).
//
// Two programs ship today, each in two interchangeable build paths:
//
//   - XDP packet counter / service-port guard (xdp.c + xdp.go):
//     per-CPU packet accounting with an optional drop of non-TCP traffic
//     aimed at the service port range (8080-8110).
//   - TCP connect observer (tcpconnect.c + tcpconnect.go): a kprobe on
//     tcp_connect emitting FlowEvents over a ring buffer for flow audit.
//
// Build paths (see docs/EBPF-PROGRAMS.md):
//
//  1. Production: the C sources are compiled with clang via bpf2go in CI
//     (go:generate directives in gen.go) and embedded.
//  2. Sandbox / verification: pure-Go constructors using
//     github.com/cilium/ebpf/asm build the same programs instruction by
//     instruction. The instruction streams are unit-verified here (map
//     definitions, program type, GPL license, helper calls, marshalling)
//     WITHOUT loading into a kernel — the sandbox user has no capabilities
//     (CapEff=0), so program LOADING is feature-detected and skipped with a
//     log line. Live verification belongs to the CI live-stack / first EKS
//     bring-up (docs/CILIUM-EBPF.md, Wave-31 verification tiers).
//
// The asm path is not a toy fallback: it is the same instruction stream the
// C compiles to (bounded, verifier-safe: explicit packet bounds checks,
// stack-built map keys, single exit block), and it is what cmd/ebpfd loads
// when privileges exist.
package ebpf
