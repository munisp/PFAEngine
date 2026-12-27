// Command ebpfd is PFAEngine's node-level eBPF daemon (Wave 31): it loads
// the first-party programs in internal/ebpf (XDP service guard, TCP connect
// observer) when the process holds eBPF privileges, and NO-OPs with a clear
// log line when it doesn't — the platform's fail-soft convention. It exposes
// Prometheus-style counters on /metrics with plain net/http (no new
// framework).
//
// Verification tier (docs/CILIUM-EBPF.md): the program instruction streams
// are unit-verified in internal/ebpf; this binary's live-load path runs only
// where CheckBPF succeeds (CI live-stack / EKS nodes with CAP_BPF).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/munisp/pfaengine/internal/ebpf"
)

// counters is the metrics surface. xdpCounters is a callback reading the
// live per-CPU accounting map (nil when not attached); flowEvents is bumped
// by the ring-buffer reader goroutine.
type counters struct {
	bpfEnabled  atomic.Bool
	flowEvents  atomic.Uint64
	xdpCounters func() (total, dropped uint64, err error)
}

// snapshot renders the current metric values. It is deliberately pure so
// the metrics handler is unit-testable without a kernel.
func (c *counters) snapshot() (enabled bool, total, dropped, flows uint64) {
	enabled = c.bpfEnabled.Load()
	flows = c.flowEvents.Load()
	if c.xdpCounters != nil {
		if t, d, err := c.xdpCounters(); err == nil {
			total, dropped = t, d
		}
	}
	return enabled, total, dropped, flows
}

// metricsHandler writes a Prometheus text exposition. Plain net/http, no
// client library — the series here are stable and few.
func (c *counters) metricsHandler(w http.ResponseWriter, _ *http.Request) {
	enabled, total, dropped, flows := c.snapshot()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	enabledInt := 0
	if enabled {
		enabledInt = 1
	}
	fmt.Fprintf(w, `# HELP ebpfd_up 1 when the daemon is serving metrics.
# TYPE ebpfd_up gauge
ebpfd_up 1
# HELP ebpfd_bpf_enabled 1 when eBPF programs are loaded and attached.
# TYPE ebpfd_bpf_enabled gauge
ebpfd_bpf_enabled %d
# HELP ebpfd_xdp_packets_total Packets seen by the XDP service guard.
# TYPE ebpfd_xdp_packets_total counter
ebpfd_xdp_packets_total %d
# HELP ebpfd_xdp_dropped_total Non-TCP packets to the service range dropped by XDP.
# TYPE ebpfd_xdp_dropped_total counter
ebpfd_xdp_dropped_total %d
# HELP ebpfd_tcp_connect_events_total Outbound TCP connects observed via kprobe.
# TYPE ebpfd_tcp_connect_events_total counter
ebpfd_tcp_connect_events_total %d
`, enabledInt, total, dropped, flows)
}

func healthHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	fmt.Fprintln(w, "ok")
}

func main() {
	var (
		iface      = flag.String("iface", "eth0", "interface to attach the XDP service guard to")
		metrics    = flag.String("metrics", ":9464", "listen address for /metrics and /healthz")
		dropNonTCP = flag.Bool("drop-non-tcp", false,
			"drop (not just count) non-TCP traffic to the service port range 8080-8110")
		noXDP = flag.Bool("no-xdp", false, "do not attach the XDP program")
		noTCP = flag.Bool("no-tcpconnect", false, "do not attach the TCP connect observer")
	)
	flag.Parse()
	if *iface == "" {
		log.Fatal("ebpfd: -iface must not be empty")
	}

	c := &counters{}
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", c.metricsHandler)
	mux.HandleFunc("/healthz", healthHandler)

	// Fail-soft capability gate: without eBPF privileges the daemon still
	// serves metrics (all zeros, ebpfd_bpf_enabled 0) so dashboards and the
	// scrape pipeline see a healthy-but-inert daemon instead of a crashloop.
	if err := ebpf.CheckBPF(); err != nil {
		log.Printf("ebpfd: eBPF unavailable (%v) — running NO-OP metrics-only mode "+
			"(fail-soft; load requires CAP_BPF/CAP_SYS_ADMIN)", err)
	} else {
		c.bpfEnabled.Store(true)
		attach(*iface, *dropNonTCP, !*noXDP, !*noTCP, c)
	}

	srv := &http.Server{Addr: *metrics, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	log.Printf("ebpfd: serving /metrics on %s (bpf_enabled=%v)", *metrics, c.bpfEnabled.Load())
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("ebpfd: metrics server: %v", err)
	}
}

// attach loads and attaches the requested programs. Attach failures degrade
// per-program (log + that metric stays zero) — one bad hook must not take
// the whole daemon down.
func attach(iface string, dropNonTCP, wantXDP, wantTCP bool, c *counters) {
	if wantXDP {
		if lx, err := ebpf.LoadAndAttachXDP(iface, dropNonTCP); err != nil {
			log.Printf("ebpfd: XDP guard not attached on %s (%v) — packet counters disabled", iface, err)
		} else {
			log.Printf("ebpfd: XDP service guard attached on %s (drop-non-tcp=%v)", iface, dropNonTCP)
			c.xdpCounters = lx.PacketCounters
		}
	}
	if !wantTCP {
		return
	}
	lt, err := ebpf.LoadAndAttachTCPConnect()
	if err != nil {
		log.Printf("ebpfd: TCP connect observer not attached (%v) — flow events disabled", err)
		return
	}
	log.Printf("ebpfd: TCP connect observer attached (kprobe %s)", ebpf.TCPConnectSymbol)
	go func() {
		for {
			rec, err := lt.Reader.Read()
			if err != nil {
				if errors.Is(err, os.ErrClosed) {
					return
				}
				log.Printf("ebpfd: ringbuf read: %v", err)
				return
			}
			if _, err := ebpf.DecodeFlowEvent(rec.RawSample); err != nil {
				continue // malformed record; see DecodeFlowEvent contract
			}
			c.flowEvents.Add(1)
		}
	}()
}
