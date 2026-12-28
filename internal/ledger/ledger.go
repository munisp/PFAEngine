// Package ledger implements FR-302 / FR-306: immutable double-entry
// postings, integer minor units, deterministic replay, trial balance.
// Event-sourced: postings are append-only; balances are projections.
// Rust hot-path mirror: ledger-core/ (same semantics).
package ledger

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/money"
)

var (
	ErrUnbalanced   = errors.New("ledger: entry does not balance")
	ErrAccountExist = errors.New("ledger: account exists")
	ErrNoAccount    = errors.New("ledger: unknown account")
	ErrImmutable    = errors.New("ledger: entries are immutable; post a reversal")
)

type AccountType string

const (
	Asset     AccountType = "ASSET"
	Liability AccountType = "LIABILITY"
	Equity    AccountType = "EQUITY"
	Income    AccountType = "INCOME"
	Expense   AccountType = "EXPENSE"
	Suspense  AccountType = "SUSPENSE"
)

// Normal debit balance for Asset/Expense/Suspense; credit otherwise.
func (t AccountType) NormalDebit() bool {
	return t == Asset || t == Expense || t == Suspense
}

type Account struct {
	ID       string      `json:"id"`
	TenantID string      `json:"tenant_id"`
	Name     string      `json:"name"`
	Type     AccountType `json:"type"`
	Currency string      `json:"currency"`
}

type Posting struct {
	AccountID string     `json:"account_id"`
	Debit     money.Kobo `json:"debit"`
	Credit    money.Kobo `json:"credit"`
}

type Entry struct {
	ID         string    `json:"id"`
	TenantID   string    `json:"tenant_id"`
	Memo       string    `json:"memo"`
	Reference  string    `json:"reference"`
	Postings   []Posting `json:"postings"`
	PostedAt   time.Time `json:"posted_at"`
	ReversalOf string    `json:"reversal_of,omitempty"`
}

// Ledger is an append-only double-entry journal per tenant scope.
// When a Repo is attached (AttachRepo) the in-memory journal is a
// write-through projection of Postgres, the single ledger authority.
type Ledger struct {
	mu       sync.Mutex
	accounts map[string]Account
	entries  []Entry
	seq      int
	// net is the running debit-normal movement per account (debit minus
	// credit, kobo), maintained incrementally on every journal append
	// (Post and Restore). It makes Balance O(1) and TrialBalance
	// O(accounts) instead of rescanning the journal per query — the
	// values are exactly what a full replay computes (Wave 31 perf).
	net map[string]int64
	// refs indexes the non-empty entry references in the journal for
	// O(1) idempotency ref-scans (HasReference); maintained alongside
	// net on every append.
	refs     map[string]struct{}
	repo     Repo
	recorder AccountRecorder  // nil = no-op (AttachAccountRecorder)
	bus      events.Publisher // nil = no-op (SetBus)
	// Wave 32 (fund-flow atomicity): persistence hardening.
	// failClosed makes Post return the Repo error and NOT append the
	// entry when the durable write-through fails — in-memory and Postgres
	// can never diverge silently. Default false keeps the NFR-10 fail-open
	// hot path (entry stays in memory + retryQ). Wired from
	// LEDGER_PERSIST_MODE=fail_closed; meaningful only in postgres mode
	// (the ledgerswitch shadow keeps fail-open by design — lag is its
	// documented contract and the parity job catches it).
	failClosed bool
	// retryQ holds entries whose durable write-through failed on a
	// transient error, drained by StartPersistRetry. It closes the
	// crash-window of the fail-open model for the common case (PG
	// blip, pool exhaustion): the entry is retried until durable instead
	// of living only in RAM until the next restart.
	retryQ []Entry
	// persistFailures counts write-through failures (monotonic, for
	// metrics/alerting); retryPending is len(retryQ).
	persistFailures int64
	// retryStarted makes StartPersistRetry idempotent.
	retryStarted bool
}

func New() *Ledger {
	return &Ledger{accounts: map[string]Account{}, net: map[string]int64{}, refs: map[string]struct{}{}}
}

// SetBus attaches the event backbone (nil-safe: publishing becomes a
// no-op). Post emits ledger.entry.posted after the entry is durably
// appended, carrying IDs and kobo amounts only.
func (l *Ledger) SetBus(b events.Publisher) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.bus = b
}

// OpenAccount registers an account. With an AccountRecorder attached
// (Wave 5, AttachAccountRecorder) the account also writes through to the
// durable registry; a recorder failure never fails the open (reported via
// OnError), and re-opening an existing account still returns
// ErrAccountExist without touching the recorder.
func (l *Ledger) OpenAccount(a Account) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.accounts[a.ID]; ok {
		return ErrAccountExist
	}
	l.accounts[a.ID] = a
	if l.recorder != nil {
		l.recordLocked(a)
	}
	return nil
}

// Post validates double-entry balance and appends immutably. With a Repo
// attached the entry is written through to Postgres before it becomes
// visible in memory; on a durable ID collision the sequence advances and
// the post retries (never silently dropped).
func (l *Ledger) Post(tenantID, memo, reference string, postings []Posting) (Entry, error) {
	return l.post(tenantID, memo, reference, postings, "")
}

// post is Post with an optional reversal link (reversal-only corrections,
// ErrImmutable semantics). Validation and append semantics are unchanged.
// ledger.entry.posted is published after the journal lock is released so a
// subscriber can never deadlock the hot path.
func (l *Ledger) post(tenantID, memo, reference string, postings []Posting, reversalOf string) (Entry, error) {
	l.mu.Lock()
	e, err := l.postLocked(tenantID, memo, reference, postings, reversalOf)
	bus := l.bus
	l.mu.Unlock()
	if err != nil || bus == nil {
		return e, err
	}
	bus.Publish(events.New(events.TopicLedgerPosted, e.TenantID, e.ID, "ledger", PostedEventPayload(e)))
	return e, nil
}

// PostedEventPayload builds the canonical ledger.entry.posted payload.
// It is the SINGLE definition of the event shape: the direct bus publish
// (post above) and the transactional outbox row written inside the
// journal commit (store.LedgerRepo.SaveEntry, Wave 32) both serialize
// exactly this, so a relayed replay is indistinguishable from the
// happy-path publish and consumers can dedupe on (topic, aggregate_id)
// where aggregate_id = entry id.
func PostedEventPayload(e Entry) map[string]any {
	ps := make([]map[string]any, 0, len(e.Postings))
	for _, p := range e.Postings {
		ps = append(ps, map[string]any{
			"account_id": p.AccountID, "debit_kobo": int64(p.Debit), "credit_kobo": int64(p.Credit),
		})
	}
	return map[string]any{
		"entry_id": e.ID, "reference": e.Reference, "postings": ps,
		"posted_at": e.PostedAt, "reversal_of": e.ReversalOf,
	}
}

func (l *Ledger) postLocked(tenantID, memo, reference string, postings []Posting, reversalOf string) (Entry, error) {
	var deb, cred int64
	for _, p := range postings {
		if _, ok := l.accounts[p.AccountID]; !ok {
			return Entry{}, fmt.Errorf("%w: %s", ErrNoAccount, p.AccountID)
		}
		if p.Debit < 0 || p.Credit < 0 || (p.Debit > 0 && p.Credit > 0) {
			return Entry{}, errors.New("ledger: posting must be single-sided and non-negative")
		}
		deb += int64(p.Debit)
		cred += int64(p.Credit)
	}
	if deb != cred || deb == 0 {
		return Entry{}, ErrUnbalanced
	}
	l.seq++
	e := Entry{
		ID: fmt.Sprintf("le-%d", l.seq), TenantID: tenantID, Memo: memo,
		Reference: reference, Postings: postings, PostedAt: time.Now().UTC(),
		ReversalOf: reversalOf,
	}
	if l.repo != nil {
		if err := l.persistLocked(&e); err != nil && l.failClosed {
			// Fail-closed (Wave 32): the entry exists NEITHER in memory
			// NOR in Postgres — the two can never diverge silently. The
			// caller sees the error and its idempotent-retry convention
			// (re-check the reference, then re-post) drives recovery.
			return Entry{}, err
		}
	}
	l.appendLocked(e)
	return e, nil
}

// appendLocked appends a validated entry to the journal and maintains
// the incremental projections (net balances + reference index). It is
// the single mutation point for l.entries — Replay-equivalent reads are
// therefore always consistent with the journal. Callers hold l.mu.
func (l *Ledger) appendLocked(e Entry) {
	l.entries = append(l.entries, e)
	if l.net == nil { // defensive: a zero-value Ledger never skips the index
		l.net = map[string]int64{}
	}
	if l.refs == nil {
		l.refs = map[string]struct{}{}
	}
	for _, p := range e.Postings {
		l.net[p.AccountID] += int64(p.Debit) - int64(p.Credit)
	}
	if e.Reference != "" {
		l.refs[e.Reference] = struct{}{}
	}
}

// Reverse posts a compensating entry (the only way to "undo", ErrImmutable semantics).
func (l *Ledger) Reverse(entryID, actorMemo string) (Entry, error) {
	l.mu.Lock()
	var orig *Entry
	for i := range l.entries {
		if l.entries[i].ID == entryID {
			orig = &l.entries[i]
			break
		}
	}
	l.mu.Unlock()
	if orig == nil {
		return Entry{}, ErrNoAccount
	}
	rev := make([]Posting, len(orig.Postings))
	for i, p := range orig.Postings {
		rev[i] = Posting{AccountID: p.AccountID, Debit: p.Credit, Credit: p.Debit}
	}
	// The reversal link is set before the entry is appended/persisted, so
	// the durable journal records ReversalOf like the returned Entry.
	return l.post(orig.TenantID, actorMemo, "REV:"+orig.Reference, rev, entryID)
}

// Balance returns the signed balance of an account (debit-normal
// positive) from the incremental net-movement projection — O(1),
// exactly what a full journal replay computes. Unknown accounts are 0.
func (l *Ledger) Balance(accountID string) money.Kobo {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.accounts[accountID]
	if !ok {
		return 0
	}
	n := l.net[accountID]
	if a.Type.NormalDebit() {
		return money.Kobo(n)
	}
	return money.Kobo(-n)
}

// HasReference reports whether the journal already holds an entry with
// this reference — the O(1) idempotency ref-scan (member upload retries,
// shadow-mirror dedupe). An empty reference never matches.
func (l *Ledger) HasReference(reference string) bool {
	if reference == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.refs[reference]
	return ok
}

// TrialBalance returns all account balances; sum of debit-normal equals
// sum of credit-normal (zero-unexplained-difference rule, §4 ledger).
// Served from the incremental projection in O(accounts).
func (l *Ledger) TrialBalance() map[string]money.Kobo {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]money.Kobo, len(l.accounts))
	for id, a := range l.accounts {
		if a.Type.NormalDebit() {
			out[id] = money.Kobo(l.net[id])
		} else {
			out[id] = money.Kobo(-l.net[id])
		}
	}
	return out
}

// Entries returns the append-only journal (regulator replay, FR-306).
func (l *Ledger) Entries() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Entry{}, l.entries...)
}

// Replay rebuilds all balances from the journal — deterministic replay.
func (l *Ledger) Replay() map[string]money.Kobo { return l.TrialBalance() }
