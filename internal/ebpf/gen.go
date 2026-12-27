package ebpf

// Production build path (CI): compile the C sources with clang via bpf2go
// and embed the resulting objects. This requires clang + kernel headers
// (linux/bpf.h, bpf/bpf_helpers.h) — intentionally NOT run in the sandbox
// toolchain, where neither clang nor kernel privileges exist. The pure-Go
// asm constructors in xdp.go / tcpconnect.go produce the same programs and
// are the source of truth verified by the unit tests here; the bpf2go
// output (xdp_bpfel.go, xdpdrop_bpfel.go, tcpconnect_bpfel.go) is generated
// in CI and reviewed like any generated artifact. See docs/EBPF-PROGRAMS.md.

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -target bpfel xdp csrc/xdp.c -- -O2 -g -Wall -DSERVICE_PORT_LO=8080 -DSERVICE_PORT_HI=8110
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -target bpfel -tags drop xdpdrop csrc/xdp.c -- -O2 -g -Wall -DDROP_NON_TCP -DSERVICE_PORT_LO=8080 -DSERVICE_PORT_HI=8110
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -target bpfel -type flow_event tcpconnect csrc/tcpconnect.c -- -O2 -g -Wall
