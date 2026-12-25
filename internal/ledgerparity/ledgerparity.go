// Package ledgerparity implements the continuous AC-05
// "ledger-replay-parity" capability: the Postgres journal (the incumbent
// ledger, write-through authority — internal/store.LedgerRepo) and the
// live TigerBeetle journal (Track A's tbledger, behind the
// TBJournalSource seam) must replay to identical ordered postings per
// account while TigerBeetle runs as a shadow ledger. The comparison core
// is tbgate.LedgerParity (ordered replay equality); this package adds
// journal acquisition, per-account grouping, balances and divergence
// attribution, plus the "not configured" skip mode so the check never
// errors merely because TigerBeetle is not live yet.
//
// Semantics contract (mirrors tbgate.LedgerParity):
//   - Comparison is PER ACCOUNT over the durable replay order: Postgres
//     (tenant_id, seq) from 0017; TigerBeetle supplies its lines in the
//     same posting order.
//   - Any length or per-position difference is a divergence; the whole
//     account set is still compared so one bad account never hides
//     another.
//   - A nil TBJournalSource means TigerBeetle is not configured: the
//     report is mode=postgres-only, status="not configured", and NO
//     error is returned — parity is only meaningful when TB is live.
package ledgerparity

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/tbgate"
)

// Report modes.
const (
	ModeTigerBeetle  = "tigerbeetle"
	ModePostgresOnly = "postgres-only"
)

// Report statuses.
const (
	StatusMatch         = "match"
	StatusDiverged      = "diverged"
	StatusNotConfigured = "not configured"
)

// Line is one ordered replay line of the Postgres journal: a single
// account posting plus the parent journal entry's reference, used to
// attribute the first divergence to a concrete journal entry.
type Line struct {
	AccountID string     `json:"account_id"`
	Debit     money.Kobo `json:"debit"`
	Credit    money.Kobo `json:"credit"`
	Ref       string     `json:"ref"`
}

func (l Line) entry() tbgate.Entry {
	return tbgate.Entry{AccountID: l.AccountID, Debit: l.Debit, Credit: l.Credit}
}

// PGJournalSource yields the tenant's Postgres journal as ordered replay
// lines (durable order (tenant_id, seq) per 0017). It is the parity
// job's read seam: store.LedgerRepo (durable, via RepoSource) or the
// in-memory write-through projection (via EngineSource) both satisfy it.
type PGJournalSource interface {
	PGJournal(ctx context.Context, tenantID string) ([]Line, error)
}

// TBJournalSource is the seam Track A's tbledger.Journal satisfies: the
// tenant's TigerBeetle journal as ordered replay lines in the same
// posting order as the Postgres journal. A nil source means TigerBeetle
// is not live (shadow ledger not running) — never an error.
type TBJournalSource interface {
	TBJournal(ctx context.Context, tenantID string) ([]tbgate.Entry, error)
}

// pgRepo is the minimal durable-journal read surface; *store.LedgerRepo
// satisfies it (LoadAll returns entries in durable replay order with
// postings ordered by (seq, account_id)).
type pgRepo interface {
	LoadAll(ctx context.Context, tenantID string) ([]ledger.Entry, error)
}

// repoSource adapts a *store.LedgerRepo to PGJournalSource.
type repoSource struct{ repo pgRepo }

// RepoSource wraps the durable Postgres ledger repository as a
// PGJournalSource. Nil-safe (mirroring store.LedgerRepo): a nil repo
// yields an empty journal, never an error.
func RepoSource(repo pgRepo) PGJournalSource { return repoSource{repo: repo} }

func (s repoSource) PGJournal(ctx context.Context, tenantID string) ([]Line, error) {
	if s.repo == nil {
		return nil, nil
	}
	entries, err := s.repo.LoadAll(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return LinesFromEntries(entries), nil
}

// entryLister is the in-memory engine read surface; *ledger.Ledger
// satisfies it. The engine journal is the write-through projection of
// Postgres (AttachRepo + boot Restore over LoadAll), so its order is the
// same durable replay order.
type entryLister interface {
	Entries() []ledger.Entry
}

type engineSource struct{ eng entryLister }

// EngineSource adapts the live *ledger.Ledger write-through projection
// as a PGJournalSource (tenant filter applied — the engine journal is
// process-wide). Nil-safe: a nil engine yields an empty journal.
func EngineSource(eng entryLister) PGJournalSource { return engineSource{eng: eng} }

func (s engineSource) PGJournal(_ context.Context, tenantID string) ([]Line, error) {
	if s.eng == nil {
		return nil, nil
	}
	var entries []ledger.Entry
	for _, e := range s.eng.Entries() {
		if e.TenantID == tenantID {
			entries = append(entries, e)
		}
	}
	return LinesFromEntries(entries), nil
}

// LinesFromEntries flattens journal entries into ordered replay lines:
// entry order preserved, postings per entry in stored order, each line
// carrying the parent entry's reference for divergence attribution.
func LinesFromEntries(entries []ledger.Entry) []Line {
	var out []Line
	for _, e := range entries {
		for _, p := range e.Postings {
			out = append(out, Line{
				AccountID: p.AccountID, Debit: p.Debit, Credit: p.Credit,
				Ref: e.Reference,
			})
		}
	}
	return out
}

// Divergence attributes one account's parity failure: the replayed
// balances (integer kobo, debit-normal: debits minus credits) and the
// Postgres journal reference of the first differing position.
type Divergence struct {
	Account      string `json:"account"`
	PGBalance    int64  `json:"pg_balance"`
	TBBalance    int64  `json:"tb_balance"`
	FirstDiffRef string `json:"first_diff_ref"`
}

// Report is the parity-run summary (the job's summary JSON payload).
type Report struct {
	Mode             string       `json:"mode"` // tigerbeetle | postgres-only
	Status           string       `json:"status"`
	AccountsCompared int          `json:"accounts_compared"`
	Matched          int          `json:"matched"`
	Divergences      []Divergence `json:"divergences"`
}

// Compare runs the parity check for one tenant. A nil tb source reports
// mode=postgres-only, status="not configured" and nil error (the skip is
// deliberate, never silent — the report says why). Otherwise every
// account present in either journal is compared via tbgate.LedgerParity;
// any divergence returns the full Report plus an error wrapping
// tbgate.ErrParity so the caller (the tb-parity job) can escalate.
// Source fetch failures return a non-parity error (callers fail the run
// rather than escalating a data problem as a money discrepancy).
func Compare(ctx context.Context, tenant string, pg PGJournalSource, tb TBJournalSource) (Report, error) {
	if tb == nil {
		return Report{
			Mode: ModePostgresOnly, Status: StatusNotConfigured,
			Divergences: []Divergence{},
		}, nil
	}
	if pg == nil {
		return Report{}, errors.New("ledgerparity: postgres journal source required")
	}
	pgLines, err := pg.PGJournal(ctx, tenant)
	if err != nil {
		return Report{}, fmt.Errorf("ledgerparity: postgres journal: %w", err)
	}
	tbLines, err := tb.TBJournal(ctx, tenant)
	if err != nil {
		return Report{}, fmt.Errorf("ledgerparity: tigerbeetle journal: %w", err)
	}

	pgByAcct := map[string][]Line{}
	for _, l := range pgLines {
		pgByAcct[l.AccountID] = append(pgByAcct[l.AccountID], l)
	}
	tbByAcct := map[string][]tbgate.Entry{}
	for _, e := range tbLines {
		tbByAcct[e.AccountID] = append(tbByAcct[e.AccountID], e)
	}
	accounts := map[string]bool{}
	for a := range pgByAcct {
		accounts[a] = true
	}
	for a := range tbByAcct {
		accounts[a] = true
	}
	sorted := make([]string, 0, len(accounts))
	for a := range accounts {
		sorted = append(sorted, a)
	}
	sort.Strings(sorted)

	rep := Report{
		Mode: ModeTigerBeetle, Status: StatusMatch,
		AccountsCompared: len(sorted), Divergences: []Divergence{},
	}
	for _, acct := range sorted {
		pgL, tbL := pgByAcct[acct], tbByAcct[acct]
		pgEntries := make([]tbgate.Entry, len(pgL))
		for i, l := range pgL {
			pgEntries[i] = l.entry()
		}
		if perr := tbgate.LedgerParity(pgEntries, tbL); perr != nil {
			rep.Divergences = append(rep.Divergences, Divergence{
				Account:      acct,
				PGBalance:    balance(pgL),
				TBBalance:    tbBalance(tbL),
				FirstDiffRef: firstDiffRef(pgL, tbL),
			})
			continue
		}
		rep.Matched++
	}
	if len(rep.Divergences) > 0 {
		rep.Status = StatusDiverged
		return rep, fmt.Errorf("%w: %d of %d account(s) diverged",
			tbgate.ErrParity, len(rep.Divergences), rep.AccountsCompared)
	}
	return rep, nil
}

// balance replays debit-minus-credit (integer kobo) over Postgres lines.
func balance(lines []Line) int64 {
	var b int64
	for _, l := range lines {
		b += int64(l.Debit) - int64(l.Credit)
	}
	return b
}

func tbBalance(entries []tbgate.Entry) int64 {
	var b int64
	for _, e := range entries {
		b += int64(e.Debit) - int64(e.Credit)
	}
	return b
}

// firstDiffRef attributes the first replay divergence to the Postgres
// journal entry reference at that position; length mismatches are
// attributed to the position where one journal ran out.
func firstDiffRef(pg []Line, tb []tbgate.Entry) string {
	n := len(pg)
	if len(tb) < n {
		n = len(tb)
	}
	for i := 0; i < n; i++ {
		if pg[i].entry() != tb[i] {
			return refAt(pg[i], i)
		}
	}
	switch {
	case len(pg) > n:
		return refAt(pg[n], n) + " (tigerbeetle journal short)"
	case len(tb) > n:
		return fmt.Sprintf("position %d (tigerbeetle journal has extra entries)", n)
	}
	return ""
}

func refAt(l Line, pos int) string {
	if l.Ref != "" {
		return l.Ref
	}
	return fmt.Sprintf("position %d", pos)
}
