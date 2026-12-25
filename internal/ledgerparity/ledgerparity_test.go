package ledgerparity

import (
	"context"
	"errors"
	"testing"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/tbgate"
)

// stubTB is a scripted TBJournalSource.
type stubTB struct {
	lines []tbgate.Entry
	err   error
}

func (s stubTB) TBJournal(context.Context, string) ([]tbgate.Entry, error) {
	return s.lines, s.err
}

// stubPG is a scripted PGJournalSource.
type stubPG struct {
	lines []Line
	err   error
}

func (s stubPG) PGJournal(context.Context, string) ([]Line, error) {
	return s.lines, s.err
}

func pgLine(acct, ref string, debit, credit money.Kobo) Line {
	return Line{AccountID: acct, Ref: ref, Debit: debit, Credit: credit}
}

func tbEntry(acct string, debit, credit money.Kobo) tbgate.Entry {
	return tbgate.Entry{AccountID: acct, Debit: debit, Credit: credit}
}

// TestCompareMatch: identical ordered journals across two accounts pass
// with every account matched and no error.
func TestCompareMatch(t *testing.T) {
	pg := stubPG{lines: []Line{
		pgLine("rsa-1", "contrib:1", 1000, 0),
		pgLine("custody", "contrib:1", 0, 1000),
		pgLine("rsa-1", "contrib:2", 500, 0),
		pgLine("custody", "contrib:2", 0, 500),
	}}
	tb := stubTB{lines: []tbgate.Entry{
		tbEntry("rsa-1", 1000, 0),
		tbEntry("custody", 0, 1000),
		tbEntry("rsa-1", 500, 0),
		tbEntry("custody", 0, 500),
	}}
	rep, err := Compare(context.Background(), "t1", pg, tb)
	if err != nil {
		t.Fatalf("Compare: %v", err)
	}
	if rep.Mode != ModeTigerBeetle || rep.Status != StatusMatch {
		t.Fatalf("report = %+v", rep)
	}
	if rep.AccountsCompared != 2 || rep.Matched != 2 || len(rep.Divergences) != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

// TestCompareDivergence: an amount mismatch is detected with the correct
// account, replayed balances and the first differing journal reference;
// the error wraps tbgate.ErrParity so the job can escalate.
func TestCompareDivergence(t *testing.T) {
	pg := stubPG{lines: []Line{
		pgLine("rsa-1", "contrib:1", 1000, 0),
		pgLine("rsa-1", "contrib:2", 500, 0),
		pgLine("custody", "contrib:1", 0, 1000),
	}}
	tb := stubTB{lines: []tbgate.Entry{
		tbEntry("rsa-1", 1000, 0),
		tbEntry("rsa-1", 700, 0), // diverges at position 1
		tbEntry("custody", 0, 1000),
	}}
	rep, err := Compare(context.Background(), "t1", pg, tb)
	if !errors.Is(err, tbgate.ErrParity) {
		t.Fatalf("err = %v, want tbgate.ErrParity", err)
	}
	if rep.Status != StatusDiverged || rep.AccountsCompared != 2 || rep.Matched != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if len(rep.Divergences) != 1 {
		t.Fatalf("divergences = %+v", rep.Divergences)
	}
	d := rep.Divergences[0]
	if d.Account != "rsa-1" || d.PGBalance != 1500 || d.TBBalance != 1700 {
		t.Fatalf("divergence = %+v", d)
	}
	if d.FirstDiffRef != "contrib:2" {
		t.Fatalf("first_diff_ref = %q, want contrib:2", d.FirstDiffRef)
	}
}

// TestCompareOrdering: the same postings in a different replay order
// diverge — parity is ordered replay equality (tbgate.LedgerParity), not
// a bag comparison.
func TestCompareOrdering(t *testing.T) {
	pg := stubPG{lines: []Line{
		pgLine("rsa-1", "contrib:1", 1000, 0),
		pgLine("rsa-1", "contrib:2", 500, 0),
	}}
	tb := stubTB{lines: []tbgate.Entry{
		tbEntry("rsa-1", 500, 0), // swapped order
		tbEntry("rsa-1", 1000, 0),
	}}
	rep, err := Compare(context.Background(), "t1", pg, tb)
	if !errors.Is(err, tbgate.ErrParity) {
		t.Fatalf("err = %v, want tbgate.ErrParity (ordered replay)", err)
	}
	if rep.Divergences[0].FirstDiffRef != "contrib:1" {
		t.Fatalf("first_diff_ref = %q, want contrib:1 (first out-of-order position)", rep.Divergences[0].FirstDiffRef)
	}
}

// TestCompareLengthMismatch: a missing tail posting diverges and is
// attributed to the journal entry where the TB journal ran short.
func TestCompareLengthMismatch(t *testing.T) {
	pg := stubPG{lines: []Line{
		pgLine("rsa-1", "contrib:1", 1000, 0),
		pgLine("rsa-1", "contrib:2", 500, 0),
	}}
	tb := stubTB{lines: []tbgate.Entry{
		tbEntry("rsa-1", 1000, 0),
	}}
	_, err := Compare(context.Background(), "t1", pg, tb)
	if !errors.Is(err, tbgate.ErrParity) {
		t.Fatalf("err = %v, want tbgate.ErrParity", err)
	}
	// TB-only account (no PG lines) must also be compared and caught.
	tb2 := stubTB{lines: []tbgate.Entry{tbEntry("ghost", 1, 0)}}
	rep, err := Compare(context.Background(), "t1", stubPG{}, tb2)
	if !errors.Is(err, tbgate.ErrParity) {
		t.Fatalf("ghost account: err = %v", err)
	}
	if rep.Divergences[0].Account != "ghost" || rep.Divergences[0].PGBalance != 0 || rep.Divergences[0].TBBalance != 1 {
		t.Fatalf("ghost divergence = %+v", rep.Divergences[0])
	}
}

// TestCompareNotConfigured: a nil TB source is the deliberate skip — the
// report says postgres-only / not configured and NO error is returned.
func TestCompareNotConfigured(t *testing.T) {
	rep, err := Compare(context.Background(), "t1", stubPG{lines: []Line{pgLine("rsa-1", "r", 1, 0)}}, nil)
	if err != nil {
		t.Fatalf("nil TB source must never error: %v", err)
	}
	if rep.Mode != ModePostgresOnly || rep.Status != StatusNotConfigured {
		t.Fatalf("report = %+v", rep)
	}
	if rep.AccountsCompared != 0 || rep.Matched != 0 || len(rep.Divergences) != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

// TestCompareSourceErrors: fetch failures are plain (non-parity) errors —
// the job fails the run instead of escalating a data problem as a money
// discrepancy.
func TestCompareSourceErrors(t *testing.T) {
	boom := errors.New("db down")
	if _, err := Compare(context.Background(), "t1", stubPG{err: boom}, stubTB{}); err == nil || errors.Is(err, tbgate.ErrParity) {
		t.Fatalf("pg fetch err = %v", err)
	}
	if _, err := Compare(context.Background(), "t1", stubPG{}, stubTB{err: boom}); err == nil || errors.Is(err, tbgate.ErrParity) {
		t.Fatalf("tb fetch err = %v", err)
	}
	if _, err := Compare(context.Background(), "t1", nil, stubTB{}); err == nil {
		t.Fatal("nil pg source must error")
	}
}

// TestEngineSource: the live-engine adapter flattens the journal in
// order, tenant-scoped, carrying references.
func TestEngineSource(t *testing.T) {
	eng := ledger.New()
	for _, a := range []string{"rsa-1", "custody"} {
		if err := eng.OpenAccount(ledger.Account{ID: a, TenantID: "t1", Name: a, Type: ledger.Asset, Currency: "NGN"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := eng.Post("t1", "contribution", "contrib:1", []ledger.Posting{
		{AccountID: "rsa-1", Debit: 1000}, {AccountID: "custody", Credit: 1000},
	}); err != nil {
		t.Fatal(err)
	}
	// Another tenant's entry must not leak into t1's journal.
	if err := eng.OpenAccount(ledger.Account{ID: "other", TenantID: "t2", Name: "o", Type: ledger.Asset, Currency: "NGN"}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Post("t2", "x", "other:1", []ledger.Posting{
		{AccountID: "other", Debit: 5}, {AccountID: "other", Credit: 5},
	}); err != nil {
		t.Fatal(err)
	}
	lines, err := EngineSource(eng).PGJournal(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 {
		t.Fatalf("lines = %+v", lines)
	}
	if lines[0].Ref != "contrib:1" || lines[0].AccountID != "rsa-1" || lines[0].Debit != 1000 {
		t.Fatalf("line0 = %+v", lines[0])
	}
	if lines[1].AccountID != "custody" || lines[1].Credit != 1000 {
		t.Fatalf("line1 = %+v", lines[1])
	}
	// Nil engine → empty journal, no error.
	lines, err = EngineSource(nil).PGJournal(context.Background(), "t1")
	if err != nil || len(lines) != 0 {
		t.Fatalf("nil engine: lines=%v err=%v", lines, err)
	}
}

// TestRepoSourceNil: the durable-repo adapter is nil-safe (mirrors
// store.LedgerRepo's nil-receiver semantics).
func TestRepoSourceNil(t *testing.T) {
	lines, err := RepoSource(nil).PGJournal(context.Background(), "t1")
	if err != nil || len(lines) != 0 {
		t.Fatalf("nil repo: lines=%v err=%v", lines, err)
	}
}
