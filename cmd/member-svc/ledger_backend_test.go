package main

// Wave 16 Track B: boot-wiring env matrix for the ledger backend switch
// (AC-05). Pure env/seam test — no DB, no network.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/tbgate"
)

// tbFactoryOK returns a factory that hands out a working TigerBeetle
// primary (the reference engine satisfies ledgerswitch.TBEngine).
func tbFactoryOK() (ledgerswitch.TBEngine, error) { return ledger.New(), nil }

func tbFactoryBroken() (ledgerswitch.TBEngine, error) {
	return nil, errors.New("tb cluster unreachable")
}

func writeGateEvidence(t *testing.T, caps []tbgate.Capability) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tb-gate-evidence.json")
	raw, err := json.Marshal(caps)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

func passingGateEvidence(t *testing.T) string {
	t.Helper()
	caps := make([]tbgate.Capability, 0, len(tbgate.RequiredCapabilities()))
	for _, name := range tbgate.RequiredCapabilities() {
		caps = append(caps, tbgate.Capability{Name: name, Passed: true, Evidence: "drill-" + name})
	}
	return writeGateEvidence(t, caps)
}

// TestLedgerBackendBootEnvMatrix drives resolveLedgerBackendFromEnv —
// the exact boot seam main() uses — across the LEDGER_BACKEND /
// TB_GATE_EVIDENCE matrix.
func TestLedgerBackendBootEnvMatrix(t *testing.T) {
	passEvidence := passingGateEvidence(t)
	missingFile := filepath.Join(t.TempDir(), "absent.json")

	cases := []struct {
		name        string
		backend     string // unset → default
		evidence    string
		factory     func() (ledgerswitch.TBEngine, error)
		wantMode    string
		wantErrPart string // "" → expect success
	}{
		{name: "default is postgres", wantMode: "postgres", factory: tbFactoryBroken},
		{name: "explicit postgres", backend: "postgres", wantMode: "postgres", factory: tbFactoryBroken},
		{name: "postgres ignores gate/evidence", backend: "postgres", evidence: missingFile, wantMode: "postgres", factory: tbFactoryBroken},
		{name: "unknown mode fails closed", backend: "sqlite", wantErrPart: "unknown LEDGER_BACKEND", factory: tbFactoryOK},
		{name: "tigerbeetle adopts when gate passes", backend: "tigerbeetle", evidence: passEvidence, wantMode: "tigerbeetle", factory: tbFactoryOK},
		{name: "dual alias adopts when gate passes", backend: "dual", evidence: passEvidence, wantMode: "dual", factory: tbFactoryOK},
		{name: "case-insensitive mode", backend: "Dual", evidence: passEvidence, wantMode: "dual", factory: tbFactoryOK},
		{name: "tigerbeetle without TB engine fails closed", backend: "tigerbeetle", evidence: passEvidence, wantErrPart: "tb cluster unreachable", factory: tbFactoryBroken},
		{name: "dual without evidence file fails closed", backend: "dual", evidence: missingFile, wantErrPart: "evidence", factory: tbFactoryOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.backend != "" {
				t.Setenv("LEDGER_BACKEND", tc.backend)
			}
			if tc.evidence != "" {
				t.Setenv("TB_GATE_EVIDENCE", tc.evidence)
			}
			b, err := resolveLedgerBackendFromEnv(ledger.New(), tc.factory)
			if tc.wantErrPart != "" {
				if err == nil {
					t.Fatalf("want boot-blocking error containing %q", tc.wantErrPart)
				}
				if !strings.Contains(err.Error(), tc.wantErrPart) {
					t.Fatalf("error %v must contain %q", err, tc.wantErrPart)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected boot failure: %v", err)
			}
			if got := b.Status().Mode; got != tc.wantMode {
				t.Fatalf("mode: got %q want %q", got, tc.wantMode)
			}
		})
	}

	// Failing gate names the missing capability at boot.
	t.Run("failed capability blocks boot and is named", func(t *testing.T) {
		caps := []tbgate.Capability{}
		for _, name := range tbgate.RequiredCapabilities() {
			c := tbgate.Capability{Name: name, Passed: true, Evidence: "drill"}
			if name == "soak-test-72h" {
				c.Passed = false
				c.Evidence = ""
			}
			caps = append(caps, c)
		}
		t.Setenv("LEDGER_BACKEND", "tigerbeetle")
		t.Setenv("TB_GATE_EVIDENCE", writeGateEvidence(t, caps))
		_, err := resolveLedgerBackendFromEnv(ledger.New(), tbFactoryOK)
		if err == nil || !strings.Contains(err.Error(), "soak-test-72h") {
			t.Fatalf("boot must fail naming soak-test-72h, got %v", err)
		}
	})
}

// TestMoneyLedgerFallback proves deps built without a wired backend
// (every existing test/dev flow) behave exactly like the engine.
func TestMoneyLedgerFallback(t *testing.T) {
	d := &deps{ledger: ledger.New()}
	b := d.moneyLedger()
	if _, ok := b.(ledgerswitch.PostgresBackend); !ok {
		t.Fatalf("fallback must be PostgresBackend, got %T", b)
	}
	d.ledgerBackend = ledger2DualForTest(d.ledger)
	if got := d.moneyLedger(); got != d.ledgerBackend {
		t.Fatal("wired backend must win over the fallback")
	}
}

func ledger2DualForTest(pg *ledger.Ledger) ledgerswitch.Backend {
	return ledgerswitch.NewDualBackend("tigerbeetle", ledger.New(), pg)
}
