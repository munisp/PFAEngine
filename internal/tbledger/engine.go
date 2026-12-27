package tbledger

// Wave 16 Track A: the TigerBeetle-backed ledger Engine. It implements
// the same effective contract as internal/ledger's engine (OpenAccount,
// Post, Balance, account registry) against a TigerBeetle cluster, plus
// the Journal parity feed the AC-05 gate consumes. The Postgres journal
// stays the shadow/backup (dual-write switch: Wave 16 Track B).
//
// Idempotency scheme (must stay in sync with mapping.go):
//   - accounts:  deterministic u128 from sha256(tenant|account_id);
//     CreateAccounts is exists-ok (AccountCreated/AccountExists = success —
//     tigerbeetle-go v0.17.0 returns one result row per event).
//   - transfers: deterministic u128 from sha256(tenant|ref|debit|
//     credit|seq) per posting pair, so re-Post-ing a reference
//     reproduces identical transfer ids and TigerBeetle answers
//     TransferExists instead of double-applying. The full batch is one
//     LINKED chain (flags.linked on every event but the last), so a
//     journal entry commits atomically or not at all; a resubmission
//     where every event answers TransferExists is reported as
//     ErrDuplicateRef with zero state change. The entry reference is
//     also stamped into user_data_128 (sha256(tenant|ref)) and the pair
//     index into user_data_64 for TB-side forensics.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	tb "github.com/tigerbeetle/tigerbeetle-go"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/tbgate"
)

var (
	// ErrNoClient is returned by every Engine method when the adapter was
	// constructed without a cluster (New(nil) / NewFromEnv fail-closed).
	ErrNoClient = errors.New("tbledger: no TigerBeetle client (fail-closed)")
	// ErrDuplicateRef reports a re-Post of an already-applied reference:
	// every transfer in the chain answered TransferExists, so nothing
	// double-applied. Callers may treat it as already-committed.
	ErrDuplicateRef = errors.New("tbledger: reference already posted (idempotent replay)")
	// ErrNoAccount mirrors ledger.ErrNoAccount semantics for the TB path.
	ErrNoAccount = errors.New("tbledger: unknown account")
	// ErrUnbalanced mirrors ledger.ErrUnbalanced.
	ErrUnbalanced = errors.New("tbledger: entry does not balance")
)

// OnError receives non-fatal write-through failures (mapping registry
// persistence). Mirrors persist.OnError / ledger.OnError: failures are
// never silent in production — main wires this to the logger.
var OnError = func(error) {}

// MaxBatchTransfers bounds one CreateTransfers request: 8189 events is
// the most that fit one TigerBeetle request message against v0.17.0 —
// the same wire limit as AccountFilter.Limit (live-found: 8192+ is
// rejected with TooMuchData). A journal entry whose debit→credit pairing
// would exceed it is rejected client-side with a clear error instead of
// burning a cluster round-trip on an unprocessable request.
const MaxBatchTransfers = 8189

// MappingStore persists account mappings (internal/store.TBAccountMapRepo).
// Nil-safe: a nil MappingStore disables the registry write-through and
// reverse lookups that need the registry.
type MappingStore interface {
	UpsertMapping(ctx context.Context, tenantID string, m Mapping) error
	MappingByTBID(ctx context.Context, tenantID, tbID string) (Mapping, error)
}

// Engine is the TigerBeetle-backed ledger engine. The hot path is the
// cluster; the mapping registry is a best-effort write-through whose
// failure never breaks a post. The in-memory entries log mirrors
// internal/ledger's projection semantics (the journal of everything this
// engine has posted, in posting order) and feeds Entries/TBJournal;
// after a restart it is rebuilt only for new posts (boot-time
// cluster-replay restore is future work — the parity job compares the
// live dual-write window).
type Engine struct {
	mu       sync.Mutex
	client   Client
	registry MappingStore // nil = no write-through
	accounts map[string]ledger.Account
	entries  []ledger.Entry
	seq      int
}

// New returns an Engine over client c. A nil client is legal (the
// fail-closed boot path): every method then returns ErrNoClient.
func New(c Client) *Engine {
	return &Engine{client: c, accounts: map[string]ledger.Account{}}
}

// AttachRegistry wires the tb_account_map write-through (nil detaches).
func (e *Engine) AttachRegistry(r MappingStore) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.registry = r
}

// OpenAccount creates the account in TigerBeetle. IDEMPOTENT: the
// deterministic id means a re-open answers AccountExists, which is
// success (TigerBeetle create semantics) — unlike internal/ledger's
// engine this returns nil on re-open. The mapping registry write-through
// is best-effort (OnError, never fatal).
func (e *Engine) OpenAccount(ctx context.Context, a ledger.Account) error {
	e.mu.Lock()
	client, registry := e.client, e.registry
	e.mu.Unlock()
	if client == nil {
		return ErrNoClient
	}
	if _, err := CodeForAccountType(a.Type); err != nil {
		return err
	}
	m, err := MappingFor(a.TenantID, a)
	if err != nil {
		return err
	}
	id := AccountID(a.TenantID, a.ID)
	code, _ := CodeForAccountType(a.Type)
	results, err := client.CreateAccounts([]tb.Account{{
		ID:     id,
		Ledger: uint32(m.TBLedger),
		Code:   code,
	}})
	if err != nil {
		return fmt.Errorf("tbledger: create account %s: %w", a.ID, err)
	}
	for _, r := range results {
		// tigerbeetle-go v0.17.0 returns one result row per event:
		// AccountCreated = applied, AccountExists = idempotent re-open.
		if r.Status != tb.AccountCreated && r.Status != tb.AccountExists {
			return fmt.Errorf("tbledger: create account %s: %s", a.ID, r.Status)
		}
	}
	e.mu.Lock()
	e.accounts[a.ID] = a
	e.mu.Unlock()
	if registry != nil {
		if err := registry.UpsertMapping(ctx, a.TenantID, m); err != nil {
			OnError(err) // never fatal: the mapping is re-derivable
		}
	}
	return nil
}

// Post validates double-entry balance and commits ONE linked transfer
// chain to TigerBeetle: one transfer per posting pair (debits matched to
// credits in order), flags.linked on every event but the last so the
// journal entry is atomic. The returned Entry mirrors internal/ledger's
// shape ("tbe-<seq>" ids keep the TB journal namespace distinct).
//
// Re-posting the same reference with the same postings returns
// ErrDuplicateRef and applies nothing twice (deterministic transfer
// ids -> TransferExists). Same reference with DIFFERENT postings is a
// hard error (id collision with different content).
func (e *Engine) Post(ctx context.Context, tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error) {
	e.mu.Lock()
	client := e.client
	e.mu.Unlock()
	if client == nil {
		return ledger.Entry{}, ErrNoClient
	}
	transfers, err := e.buildTransfers(tenantID, reference, postings)
	if err != nil {
		return ledger.Entry{}, err
	}
	if len(transfers) > MaxBatchTransfers {
		// The linked chain must commit as ONE request to stay atomic, so
		// it cannot be chunked across requests — reject loudly and tell
		// the caller to split the journal entry.
		return ledger.Entry{}, fmt.Errorf("tbledger: ref %s: %d transfer legs exceed the %d-event request limit (v0.17.0 wire bound); split the journal entry",
			reference, len(transfers), MaxBatchTransfers)
	}
	results, err := client.CreateTransfers(transfers)
	if err != nil {
		return ledger.Entry{}, fmt.Errorf("tbledger: create transfers ref %s: %w", reference, err)
	}
	exists := 0
	for _, r := range results {
		switch r.Status {
		case tb.TransferCreated:
			// tigerbeetle-go v0.17.0 returns one result row per event;
			// TransferCreated = applied.
		case tb.TransferExists:
			exists++
		default:
			return ledger.Entry{}, fmt.Errorf("tbledger: post ref %s: transfer rejected: %s", reference, r.Status)
		}
	}
	if len(results) > 0 && exists == len(results) {
		return ledger.Entry{}, fmt.Errorf("ref %s: %w", reference, ErrDuplicateRef)
	}
	if exists != 0 {
		// Partial replay: the linked chain guarantees atomicity, so a
		// mix of created/exists can only arise from same-id content
		// drift — never acceptable.
		return ledger.Entry{}, fmt.Errorf("tbledger: ref %s: partial idempotent replay (%d of %d transfers existed)", reference, exists, len(transfers))
	}
	e.mu.Lock()
	e.seq++
	entry := ledger.Entry{
		ID: fmt.Sprintf("tbe-%d", e.seq), TenantID: tenantID, Memo: memo,
		Reference: reference, Postings: append([]ledger.Posting{}, postings...),
		PostedAt: time.Now().UTC(),
	}
	e.entries = append(e.entries, entry)
	e.mu.Unlock()
	return entry, nil
}

// buildTransfers validates the entry and pairs debits to credits into a
// linked TB transfer chain.
func (e *Engine) buildTransfers(tenantID, reference string, postings []ledger.Posting) ([]tb.Transfer, error) {
	var deb, cred int64
	var debits, credits []ledger.Posting
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range postings {
		a, ok := e.accounts[p.AccountID]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrNoAccount, p.AccountID)
		}
		if p.Debit < 0 || p.Credit < 0 || (p.Debit > 0 && p.Credit > 0) {
			return nil, errors.New("tbledger: posting must be single-sided and non-negative")
		}
		// Every pair shares the currency ledger of its accounts; TB
		// requires both legs and the transfer on one ledger, so a mixed
		// currency pair is rejected here rather than by the cluster.
		if _, err := LedgerForCurrency(a.Currency); err != nil {
			return nil, err
		}
		deb += int64(p.Debit)
		cred += int64(p.Credit)
		switch {
		case p.Debit > 0:
			debits = append(debits, p)
		case p.Credit > 0:
			credits = append(credits, p)
		}
	}
	if deb != cred || deb == 0 {
		return nil, ErrUnbalanced
	}
	entryData := EntryUserData(tenantID, reference)
	var transfers []tb.Transfer
	di, ci := 0, 0
	drem, crem := int64(debits[di].Debit), int64(credits[ci].Credit)
	seq := 0
	for di < len(debits) && ci < len(credits) {
		amt := min(drem, crem)
		dAcct, cAcct := e.accounts[debits[di].AccountID], e.accounts[credits[ci].AccountID]
		dLed, _ := LedgerForCurrency(dAcct.Currency)
		cLed, _ := LedgerForCurrency(cAcct.Currency)
		if dLed != cLed {
			return nil, fmt.Errorf("tbledger: cross-currency pair %s(%s)->%s(%s) needs an FX bridge entry",
				dAcct.ID, dAcct.Currency, cAcct.ID, cAcct.Currency)
		}
		transfers = append(transfers, tb.Transfer{
			ID:              TransferID(tenantID, reference, dAcct.ID, cAcct.ID, seq),
			DebitAccountID:  AccountID(tenantID, dAcct.ID),
			CreditAccountID: AccountID(tenantID, cAcct.ID),
			Amount:          tb.ToUint128(uint64(amt)),
			Ledger:          dLed,
			Code:            transferCode,
			UserData128:     entryData,
			UserData64:      uint64(seq),
			Flags:           tb.TransferFlags{Linked: true}.ToUint16(),
		})
		seq++
		drem -= amt
		crem -= amt
		if drem == 0 {
			di++
			if di < len(debits) {
				drem = int64(debits[di].Debit)
			}
		}
		if crem == 0 {
			ci++
			if ci < len(credits) {
				crem = int64(credits[ci].Credit)
			}
		}
	}
	// Last event closes the linked chain (linked=false commits the batch).
	transfers[len(transfers)-1].Flags = 0
	return transfers, nil
}

// Balance reads the signed balance (debit-normal positive, matching
// internal/ledger semantics) straight from the cluster.
func (e *Engine) Balance(ctx context.Context, accountID string) (money.Kobo, error) {
	e.mu.Lock()
	client := e.client
	a, ok := e.accounts[accountID]
	e.mu.Unlock()
	if client == nil {
		return 0, ErrNoClient
	}
	if !ok {
		return 0, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}
	accts, err := client.LookupAccounts([]tb.Uint128{AccountID(a.TenantID, accountID)})
	if err != nil {
		return 0, fmt.Errorf("tbledger: lookup %s: %w", accountID, err)
	}
	if len(accts) == 0 {
		return 0, fmt.Errorf("%w: %s (missing in cluster)", ErrNoAccount, accountID)
	}
	dr, err := uint64Of(accts[0].DebitsPosted)
	if err != nil {
		return 0, err
	}
	cr, err := uint64Of(accts[0].CreditsPosted)
	if err != nil {
		return 0, err
	}
	if a.Type.NormalDebit() {
		return money.Kobo(int64(dr) - int64(cr)), nil
	}
	return money.Kobo(int64(cr) - int64(dr)), nil
}

// Accounts returns the account registry, sorted by ID (same accessor
// contract as internal/ledger).
func (e *Engine) Accounts() []ledger.Account {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]ledger.Account, 0, len(e.accounts))
	for _, a := range e.accounts {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Entries returns the engine journal in posting order (same accessor
// contract as internal/ledger.Entries — regulator replay, FR-306).
func (e *Engine) Entries() []ledger.Entry {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]ledger.Entry{}, e.entries...)
}

// TBJournal is Track B's parity seam (ledgerparity.TBJournalSource):
// the tenant's journal as ordered replay lines in the SAME per-account
// posting order as the Postgres journal — one line per original posting,
// not per raw TB transfer — so tbgate.LedgerParity compares like for
// like. (A 1 debit : N credits entry is one PG posting line per account
// but N TB transfers; the parity feed flattens from the engine journal,
// not from raw transfer history. Use Journal for the cluster-native,
// account-scoped feed.)
func (e *Engine) TBJournal(_ context.Context, tenantID string) ([]tbgate.Entry, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.client == nil {
		return nil, ErrNoClient
	}
	var out []tbgate.Entry
	for _, ent := range e.entries {
		if ent.TenantID != tenantID {
			continue
		}
		for _, p := range ent.Postings {
			out = append(out, tbgate.Entry{AccountID: p.AccountID, Debit: p.Debit, Credit: p.Credit})
		}
	}
	return out, nil
}

// Journal is the AC-05 parity feed: the account's applied transfers,
// oldest first, folded into tbgate.Entry lines (one line per transfer
// leg touching the account) so tbgate.LedgerParity can replay-compare
// the TB cluster against the Postgres journal.
func (e *Engine) Journal(ctx context.Context, tenantID, accountID string) ([]tbgate.Entry, error) {
	e.mu.Lock()
	client := e.client
	e.mu.Unlock()
	if client == nil {
		return nil, ErrNoClient
	}
	transfers, err := client.GetAccountTransfers(tb.AccountFilter{
		AccountID: AccountID(tenantID, accountID),
		// 8189 is the most transfers that fit one reply message; 8192+
		// is rejected with TooMuchData (live-found against 0.17.0).
		Limit: MaxBatchTransfers,
		Flags: tb.AccountFilterFlags{Debits: true, Credits: true}.ToUint32(),
	})
	if err != nil {
		return nil, fmt.Errorf("tbledger: history %s: %w", accountID, err)
	}
	id := AccountID(tenantID, accountID)
	out := make([]tbgate.Entry, 0, len(transfers))
	for _, t := range transfers {
		amt, err := uint64Of(t.Amount)
		if err != nil {
			return nil, err
		}
		switch t.DebitAccountID {
		case id:
			out = append(out, tbgate.Entry{AccountID: accountID, Debit: money.Kobo(amt)})
		default:
			out = append(out, tbgate.Entry{AccountID: accountID, Credit: money.Kobo(amt)})
		}
	}
	return out, nil
}
