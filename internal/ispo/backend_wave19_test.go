package ispo

// Wave 19 Track A: recon and ispo now depend on the switchable
// ledgerswitch.Backend (never the concrete *ledger.Ledger), closing the
// known dual-mode bypass where their postings landed shadow-only when
// LEDGER_BACKEND=dual. These tests pin the interface seam at compile
// time and prove a posting through the ispo engine lands in the injected
// backend's primary (mirrored into the shadow by the switch).

import (
	"context"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/recon"
)

// Compile-time assertions: both engines wire against the switchable
// Backend interface, so cmd/member-svc can inject d.moneyLedger() and
// postings route to the active primary in dual/tigerbeetle mode.
var (
	_ func(*Engine, ledgerswitch.Backend)                            = (*Engine).SetLedger
	_ func(*recon.Engine, ledgerswitch.Backend, func(string) string) = (*recon.Engine).AttachLedger
	// The postgres default keeps satisfying the seam with zero behavior
	// change (postgres mode = single Postgres authority).
	_ ledgerswitch.Backend = ledgerswitch.PostgresBackend{}
)

// recordingPrimary is a minimal ledgerswitch.TBEngine stub that records
// postings instead of writing to a TigerBeetle cluster.
type recordingPrimary struct {
	accounts []ledger.Account
	entries  []ledger.Entry
}

func (p *recordingPrimary) OpenAccount(a ledger.Account) error {
	p.accounts = append(p.accounts, a)
	return nil
}

func (p *recordingPrimary) Post(tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error) {
	e := ledger.Entry{
		ID:        "tb-entry-" + reference,
		TenantID:  tenantID,
		Memo:      memo,
		Reference: reference,
		Postings:  postings,
	}
	p.entries = append(p.entries, e)
	return e, nil
}

// TestExecutionPostingLandsInInjectedBackend injects a dual backend
// (stub TigerBeetle primary + Postgres shadow) and asserts an ispo
// execution posting hits the PRIMARY (the Wave-19 fix — previously the
// concrete engine was attached and postings bypassed the primary) and is
// mirrored into the shadow journal by the switch.
func TestExecutionPostingLandsInInjectedBackend(t *testing.T) {
	primary := &recordingPrimary{}
	shadow := ledger.New()
	backend := ledgerswitch.NewDualBackend(ledgerswitch.ModeDual, primary, shadow)

	e := NewEngine()
	e.SetLedger(backend)
	inst, _, err := e.RegisterInstrument("t", RegisterInstrumentInput{
		EmployerID: "emp", IssuerRef: "SO-1", Kind: FixedAmount, AmountKobo: koboPtr(100_000),
		SignedOn: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), EffectiveFrom: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		RegisteredBy: "registrar@pfa",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.GeneratePeriod(context.Background(), "t", "2026-02"); err != nil {
		t.Fatal(err)
	}
	d, err := e.RecordExecution("t", inst.ID, "2026-02", 100_000, time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != Executed || d.LedgerRef == "" {
		t.Fatalf("deduction = %+v", d)
	}

	ref := ExecutionRef("emp", "2026-02", inst.ID)
	// The posting landed in the injected backend's primary.
	if len(primary.entries) != 1 || primary.entries[0].Reference != ref {
		t.Fatalf("primary entries = %+v, want ref %q", primary.entries, ref)
	}
	// ... and the switch mirrored it into the shadow journal (read model).
	mirrored := false
	for _, ent := range shadow.Entries() {
		if ent.Reference == ref {
			mirrored = true
		}
	}
	if !mirrored {
		t.Fatalf("ref %q not mirrored into the shadow journal", ref)
	}
	// The dual backend reports primary-healthy with no shadow lag.
	st := backend.Status()
	if !st.PrimaryOK || st.ShadowLag != 0 {
		t.Fatalf("backend status = %+v", st)
	}
}
