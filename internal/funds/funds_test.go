package funds

import (
	"errors"
	"testing"

	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

func TestMultiFundDefaults(t *testing.T) {
	if DefaultFund(34, false, false, false) != FundII {
		t.Fatal("age 34 should default to Fund II")
	}
	if DefaultFund(52, false, false, false) != FundIII {
		t.Fatal("age 52 should default Fund III")
	}
	if DefaultFund(60, true, false, false) != FundIV {
		t.Fatal("retiree should be Fund IV")
	}
	if DefaultFund(30, false, true, false) != FundVI {
		t.Fatal("sharia opt-in should be Fund VI")
	}
}

func TestUnitization(t *testing.T) {
	r := NewRegistry()
	r.Register(Fund{ID: FundII, TenantID: "t1", Name: "Fund II", Currency: "NGN"})
	if err := r.PublishNAV(FundII, "2026-11-16", money.NGN(1000)); err != nil {
		t.Fatal(err)
	}
	u, err := r.Allocate("rsa-1", FundII, "2026-11-16", money.NGN(144000))
	if err != nil {
		t.Fatal(err)
	}
	if u != money.Unit(144*money.UnitScale) {
		t.Fatalf("expected 144 units, got %s", u)
	}
	// NAV rises 1%: value should follow.
	r.PublishNAV(FundII, "2026-11-17", money.NGN(1010))
	if v := r.Value("rsa-1", "2026-11-17"); v != money.NGN(145440) {
		t.Fatalf("value %s", v.Naira())
	}
}

var errFakeHold = errors.New("fake sink failure")

// persistOnErrorSwap replaces persist.OnError with a capture and returns
// a restore func (failures must surface, never be silently swallowed).
func persistOnErrorSwap(capture *error) func() {
	prev := persist.OnError
	persist.OnError = func(err error) { *capture = err }
	return func() { persist.OnError = prev }
}

// fakeHoldSink captures holdings snapshots (in-memory, like the fake
// persist.Sink fakes used elsewhere in the repo).
type fakeHoldSink struct {
	calls   []holdCall
	failErr error
}

type holdCall struct {
	asOf string
	rows []HoldingSnapshot
}

func (f *fakeHoldSink) SnapshotHoldings(asOf string, rows []HoldingSnapshot) error {
	cp := append([]HoldingSnapshot(nil), rows...)
	f.calls = append(f.calls, holdCall{asOf: asOf, rows: cp})
	return f.failErr
}

func TestPublishNAVSnapshotsHoldings(t *testing.T) {
	r := NewRegistry()
	sink := &fakeHoldSink{}
	r.AttachHoldingSink(sink)
	r.Register(Fund{ID: FundII, TenantID: "t1", Name: "Fund II", Currency: "NGN"})
	r.Register(Fund{ID: FundIII, TenantID: "t2", Name: "Fund III", Currency: "NGN"})
	if err := r.PublishNAV(FundII, "2026-11-16", money.NGN(1000)); err != nil {
		t.Fatal(err)
	}
	if len(sink.calls) != 0 {
		t.Fatalf("no holdings yet — snapshot must be skipped, got %d calls", len(sink.calls))
	}
	if _, err := r.Allocate("rsa-1", FundII, "2026-11-16", money.NGN(144000)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Allocate("rsa-1", FundIII, "2026-11-16", money.NGN(1000)); err == nil {
		t.Fatal("Allocate into t2 fund without NAV should fail")
	}
	// Second NAV publication snapshots the tenant's positions.
	if err := r.PublishNAV(FundII, "2026-11-17", money.NGN(1010)); err != nil {
		t.Fatal(err)
	}
	if len(sink.calls) != 1 {
		t.Fatalf("want 1 snapshot call, got %d", len(sink.calls))
	}
	call := sink.calls[0]
	if call.asOf != "2026-11-17" {
		t.Fatalf("as-of date = %q", call.asOf)
	}
	if len(call.rows) != 1 {
		t.Fatalf("want 1 tenant-scoped row (no cross-tenant leak), got %d", len(call.rows))
	}
	row := call.rows[0]
	if row.TenantID != "t1" || row.RsaID != "rsa-1" || row.FundID != FundII {
		t.Fatalf("row = %+v", row)
	}
	if row.Units != money.Unit(144*money.UnitScale) {
		t.Fatalf("units = %s", row.Units)
	}
}

func TestPublishNAVSnapshotFailureDoesNotBreakNAV(t *testing.T) {
	r := NewRegistry()
	sink := &fakeHoldSink{failErr: errFakeHold}
	r.AttachHoldingSink(sink)
	r.Register(Fund{ID: FundII, TenantID: "t1", Name: "Fund II", Currency: "NGN"})
	if err := r.PublishNAV(FundII, "2026-11-16", money.NGN(1000)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Allocate("rsa-1", FundII, "2026-11-16", money.NGN(144000)); err != nil {
		t.Fatal(err)
	}
	var reported error
	prev := persistOnErrorSwap(&reported)
	defer prev()
	// Best-effort: the NAV publication itself must succeed.
	if err := r.PublishNAV(FundII, "2026-11-17", money.NGN(1010)); err != nil {
		t.Fatalf("snapshot failure must not break NAV publication: %v", err)
	}
	if reported == nil {
		t.Fatal("snapshot failure must be reported via persist.OnError")
	}
	if p, err := r.Price(FundII, "2026-11-17"); err != nil || p != money.NGN(1010) {
		t.Fatalf("price not published: %v %v", p, err)
	}
}
