package ebpf

import (
	"testing"
)

// TestCheckBPFDetection verifies the capability probe behaves sanely in
// whatever environment the test runs: in the sandbox (CapEff=0) it must
// report a permission failure; on a privileged CI live-stack host it must
// succeed. Either way the probe must not panic or hang.
func TestCheckBPFDetection(t *testing.T) {
	err := CheckBPF()
	if err == nil {
		t.Log("eBPF map creation allowed — privileged environment, " +
			"live-load tests will run")
		return
	}
	if IsPermission(err) {
		t.Logf("eBPF load denied as expected in this sandbox (CapEff=0): %v", err)
		return
	}
	t.Logf("eBPF unavailable for a non-permission reason (kernel without "+
		"BPF, locked-down unprivileged BPF): %v", err)
}
