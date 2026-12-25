package ledgerswitch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/tbgate"
)

// passingEvidence returns all six required capabilities passed with
// evidence — the shape operators produce after the drills.
func passingEvidence() []tbgate.Capability {
	out := make([]tbgate.Capability, 0, len(tbgate.RequiredCapabilities()))
	for _, name := range tbgate.RequiredCapabilities() {
		out = append(out, tbgate.Capability{Name: name, Passed: true, Evidence: "drill-report-" + name})
	}
	return out
}

func writeEvidence(t *testing.T, caps []tbgate.Capability) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "evidence.json")
	raw, err := json.Marshal(caps)
	if err != nil {
		t.Fatalf("marshal evidence: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write evidence: %v", err)
	}
	return path
}

type stubTB struct{}

func (stubTB) OpenAccount(ledger.Account) error { return nil }
func (stubTB) Post(tenantID, _, reference string, p []ledger.Posting) (ledger.Entry, error) {
	return ledger.Entry{ID: "tb-1", TenantID: tenantID, Reference: reference, Postings: p}, nil
}
func (stubTB) Balance(string) money.Kobo           { return 0 }
func (stubTB) Entries() []ledger.Entry             { return nil }
func (stubTB) TrialBalance() map[string]money.Kobo { return nil }

func TestResolvePostgresDefault(t *testing.T) {
	pg := ledger.New()
	for _, mode := range []string{"", "postgres", " POSTGRES "} {
		b, err := ResolveBackend(mode, pg, nil, "does-not-exist.json")
		if err != nil {
			t.Fatalf("mode %q: %v", mode, err)
		}
		if _, ok := b.(PostgresBackend); !ok {
			t.Fatalf("mode %q: want PostgresBackend, got %T", mode, b)
		}
	}
}

func TestResolvePostgresNilEngine(t *testing.T) {
	if _, err := ResolveBackend("postgres", nil, nil, ""); err == nil {
		t.Fatal("want error for nil Postgres engine")
	}
}

func TestResolveAllPassAdopts(t *testing.T) {
	path := writeEvidence(t, passingEvidence())
	for _, mode := range []string{"tigerbeetle", "dual", "Dual"} {
		b, err := ResolveBackend(mode, ledger.New(), stubTB{}, path)
		if err != nil {
			t.Fatalf("mode %q: %v", mode, err)
		}
		d, ok := b.(*DualBackend)
		if !ok {
			t.Fatalf("mode %q: want *DualBackend, got %T", mode, b)
		}
		if got := d.Status().Mode; got != NormalizeMode(mode) {
			t.Fatalf("mode %q: status mode %q", mode, got)
		}
	}
}

// TestResolveEachMissingCapabilityFailsClosed runs the gate once per
// required capability with exactly that capability failed; the error
// must name it.
func TestResolveEachMissingCapabilityFailsClosed(t *testing.T) {
	for _, missing := range tbgate.RequiredCapabilities() {
		caps := passingEvidence()
		for i := range caps {
			if caps[i].Name == missing {
				caps[i].Passed = false
				caps[i].Evidence = ""
			}
		}
		path := writeEvidence(t, caps)
		_, err := ResolveBackend("tigerbeetle", ledger.New(), stubTB{}, path)
		if err == nil {
			t.Fatalf("capability %s failed: want boot-blocking error", missing)
		}
		if !strings.Contains(err.Error(), missing) {
			t.Fatalf("error must name the missing capability %s: %v", missing, err)
		}
		// Entirely absent capability must also be named.
		var dropped []tbgate.Capability
		for _, c := range passingEvidence() {
			if c.Name != missing {
				dropped = append(dropped, c)
			}
		}
		path = writeEvidence(t, dropped)
		if _, err := ResolveBackend("dual", ledger.New(), stubTB{}, path); err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatalf("absent capability %s must be named, got %v", missing, err)
		}
	}
}

func TestResolveMissingEvidenceFile(t *testing.T) {
	_, err := ResolveBackend("tigerbeetle", ledger.New(), stubTB{}, filepath.Join(t.TempDir(), "nope.json"))
	if err == nil {
		t.Fatal("want error for missing evidence file")
	}
	if !strings.Contains(err.Error(), "evidence") {
		t.Fatalf("error must reference the evidence file: %v", err)
	}
}

func TestResolveMalformedEvidence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evidence.json")
	if err := os.WriteFile(path, []byte(`{"not":"an array"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveBackend("tigerbeetle", ledger.New(), stubTB{}, path); err == nil {
		t.Fatal("want error for malformed evidence")
	}
}

func TestResolveNilTigerBeetle(t *testing.T) {
	path := writeEvidence(t, passingEvidence())
	for _, mode := range []string{"tigerbeetle", "dual"} {
		if _, err := ResolveBackend(mode, ledger.New(), nil, path); err == nil {
			t.Fatalf("mode %q: want error for nil TigerBeetle engine", mode)
		}
	}
}

func TestResolveNilPostgresShadow(t *testing.T) {
	path := writeEvidence(t, passingEvidence())
	if _, err := ResolveBackend("tigerbeetle", nil, stubTB{}, path); err == nil {
		t.Fatal("want error: shadow journal is required even in tigerbeetle mode")
	}
}

func TestResolveUnknownMode(t *testing.T) {
	if _, err := ResolveBackend("cockroach", ledger.New(), stubTB{}, ""); err == nil {
		t.Fatal("want error for unknown mode")
	}
}
