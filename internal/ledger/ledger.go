// Package ledger implements FR-302 / FR-306: immutable double-entry
// postings, integer minor units, deterministic replay, trial balance.
// Event-sourced: postings are append-only; balances are projections.
// Rust hot-path mirror: ledger-core/ (same semantics).
package ledger

import (
	"errors"
	"fmt"
	"sort"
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
	repo     Repo
	recorder AccountRecorder  // nil = no-op (AttachAccountRecorder)
	bus      events.Publisher // nil = no-op (SetBus)
}

func New() *Ledger { return &Ledger{accounts: map[string]Account{}} }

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
	ps := make([]map[string]any, 0, len(e.Postings))
	for _, p := range e.Postings {
		ps = append(ps, map[string]any{
			"account_id": p.AccountID, "debit_kobo": int64(p.Debit), "credit_kobo": int64(p.Credit),
		})
	}
	bus.Publish(events.New(events.TopicLedgerPosted, e.TenantID, e.ID, "ledger", map[string]any{
		"entry_id": e.ID, "reference": e.Reference, "postings": ps,
		"posted_at": e.PostedAt, "reversal_of": e.ReversalOf,
	}))
	return e, nil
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
		_ = l.persistLocked(&e) // failure reported via OnError; hot path holds
	}
	l.entries = append(l.entries, e)
	return e, nil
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

// Balance computes the signed balance of an account (debit-normal positive).
func (l *Ledger) Balance(accountID string) money.Kobo {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.accounts[accountID]
	if !ok {
		return 0
	}
	var bal int64
	for _, e := range l.entries {
		for _, p := range e.Postings {
			if p.AccountID != accountID {
				continue
			}
			if a.Type.NormalDebit() {
				bal += int64(p.Debit) - int64(p.Credit)
			} else {
				bal += int64(p.Credit) - int64(p.Debit)
			}
		}
	}
	return money.Kobo(bal)
}

// TrialBalance returns all account balances; sum of debit-normal equals
// sum of credit-normal (zero-unexplained-difference rule, §4 ledger).
func (l *Ledger) TrialBalance() map[string]money.Kobo {
	l.mu.Lock()
	ids := make([]string, 0, len(l.accounts))
	for id := range l.accounts {
		ids = append(ids, id)
	}
	l.mu.Unlock()
	sort.Strings(ids)
	out := map[string]money.Kobo{}
	for _, id := range ids {
		out[id] = l.Balance(id)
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
