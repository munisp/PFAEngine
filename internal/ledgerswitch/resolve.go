package ledgerswitch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/tbgate"
)

// Backend modes (LEDGER_BACKEND).
const (
	// ModePostgres is the default: the existing Postgres engine is the
	// single ledger authority (zero behavior change).
	ModePostgres = "postgres"
	// ModeTigerBeetle runs TigerBeetle as the main-ledger primary with
	// the Postgres journal as shadow/backup. Boot is gated on AC-05.
	ModeTigerBeetle = "tigerbeetle"
	// ModeDual is an alias of ModeTigerBeetle.
	//
	// DECISION (Wave 16 Track B): the distinction between a "dual" mode
	// (both live) and a "tigerbeetle" mode (TB primary, PG backup) is
	// artificial at runtime — in BOTH, TigerBeetle is the write-truth
	// primary and the Postgres journal keeps receiving shadow writes as
	// the backup/read-model. The only difference is operational
	// intent: "dual" signals that continuous parity enforcement
	// (tbgate.LedgerParity runs) is expected of ops. So there is ONE
	// implementation (DualBackend); the requested mode string is
	// preserved verbatim in Status.Mode so ops/alerting can tell the
	// intent apart.
	ModeDual = "dual"
)

// NormalizeMode canonicalizes a LEDGER_BACKEND value (trim + lowercase;
// empty means the default postgres mode).
func NormalizeMode(mode string) string {
	switch m := strings.ToLower(strings.TrimSpace(mode)); m {
	case "":
		return ModePostgres
	default:
		return m
	}
}

// ResolveBackend constructs the ledger backend for boot. It FAILS CLOSED
// (returns an error; callers abort boot) whenever a TigerBeetle-backed
// mode is requested without the prerequisites:
//
//   - the AC-05 gate must pass: the evidence file (TB_GATE_EVIDENCE)
//     must load and tbgate.Assess must report no missing capabilities;
//   - a TigerBeetle primary engine must be available (tb != nil — the
//     concrete internal/tbledger engine is wired by the boot factory);
//   - the Postgres engine must be available even in TigerBeetle modes —
//     it is the shadow journal / backup.
//
// Mode semantics: "postgres" returns the engine unchanged (default);
// "tigerbeetle" and its alias "dual" both return a DualBackend (see the
// ModeDual decision note). Any other mode value is an error.
func ResolveBackend(mode string, pg *ledger.Ledger, tb TBEngine, evidencePath string) (Backend, error) {
	m := NormalizeMode(mode)
	switch m {
	case ModePostgres:
		if pg == nil {
			return nil, errors.New("ledgerswitch: postgres backend requires the Postgres ledger engine")
		}
		return PostgresBackend{Engine: pg}, nil
	case ModeTigerBeetle, ModeDual:
	default:
		return nil, fmt.Errorf("ledgerswitch: unknown LEDGER_BACKEND %q (want postgres|tigerbeetle|dual)", mode)
	}
	// TigerBeetle-backed modes: gate + prerequisites, fail-closed.
	if pg == nil {
		return nil, fmt.Errorf("ledgerswitch: LEDGER_BACKEND=%s still requires the Postgres engine as the shadow journal (backup)", m)
	}
	if tb == nil {
		return nil, fmt.Errorf("ledgerswitch: LEDGER_BACKEND=%s requires a TigerBeetle primary engine (internal/tbledger, Track A) — none available; failing closed", m)
	}
	caps, err := LoadEvidence(evidencePath)
	if err != nil {
		return nil, err
	}
	adopt, missing := tbgate.Assess(caps)
	if !adopt {
		return nil, fmt.Errorf("ledgerswitch: AC-05 gate not passed — LEDGER_BACKEND=%s blocked, missing capabilities: %s (evidence %s); failing closed",
			m, strings.Join(missing, ", "), evidencePath)
	}
	return NewDualBackend(m, tb, pg), nil
}

// LoadEvidence reads the AC-05 gate evidence file (a JSON array of
// tbgate.Capability). An unreadable or malformed file is an error —
// callers must fail closed.
func LoadEvidence(path string) ([]tbgate.Capability, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("ledgerswitch: AC-05 gate evidence unreadable (%s): %w — failing closed", path, err)
	}
	var caps []tbgate.Capability
	if err := json.Unmarshal(raw, &caps); err != nil {
		return nil, fmt.Errorf("ledgerswitch: AC-05 gate evidence malformed (%s): %w — failing closed", path, err)
	}
	return caps, nil
}
