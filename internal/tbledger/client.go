package tbledger

// Wave 16 Track A: the TigerBeetle client seam. The interface is the
// minimal surface the Engine needs (a subset of tigerbeetle-go v0.17.0
// tb.Client); NewFromEnv wires the real cgo client fail-closed, and
// FakeClient records calls for tests (TB result-code semantics
// included).

import (
	"encoding/binary"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	tb "github.com/tigerbeetle/tigerbeetle-go"
)

// Client is the minimal TigerBeetle surface the Engine consumes.
// tigerbeetle-go's tb.Client satisfies it (verified at compile time
// below); tests use FakeClient.
//
// Result-code contract (tigerbeetle-go v0.17.0 semantics): CreateAccounts /
// CreateTransfers return one result row PER EVENT, in submission order —
// AccountCreated / TransferCreated mark clean applies (with the cluster
// timestamp), AccountExists / TransferExists mark idempotent replays,
// and any other code is a rejection the Engine treats as an error.
type Client interface {
	CreateAccounts(accounts []tb.Account) ([]tb.CreateAccountResult, error)
	CreateTransfers(transfers []tb.Transfer) ([]tb.CreateTransferResult, error)
	LookupAccounts(accountIDs []tb.Uint128) ([]tb.Account, error)
	GetAccountTransfers(filter tb.AccountFilter) ([]tb.Transfer, error)
	Close()
}

// tb.Client (cgo) satisfies the Engine's Client interface.
var _ Client = (tb.Client)(nil)

// NewFromEnv builds a live TigerBeetle client from the environment,
// mirroring the vendors.FromEnv fail-closed pattern: when TB_ADDRESSES
// is unset it returns (nil, false) and the caller keeps the Postgres
// ledger hot path. A set-but-invalid configuration is a hard error —
// never silently half-configured.
//
//	TB_ADDRESSES  comma-separated cluster addresses ("3001", "10.0.0.1:3001,10.0.0.2:3001")
//	TB_CLUSTER_ID cluster id as a uint (default 0 — the single-node dev default)
func NewFromEnv() (Client, bool, error) {
	raw := strings.TrimSpace(os.Getenv("TB_ADDRESSES"))
	if raw == "" {
		return nil, false, nil
	}
	var addresses []string
	for _, a := range strings.Split(raw, ",") {
		if a = strings.TrimSpace(a); a != "" {
			addresses = append(addresses, a)
		}
	}
	if len(addresses) == 0 {
		return nil, false, fmt.Errorf("tbledger: TB_ADDRESSES set but empty")
	}
	var clusterID uint64
	if v := strings.TrimSpace(os.Getenv("TB_CLUSTER_ID")); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return nil, false, fmt.Errorf("tbledger: TB_CLUSTER_ID %q: %w", v, err)
		}
		clusterID = n
	}
	c, err := tb.NewClient(tb.ToUint128(clusterID), addresses)
	if err != nil {
		return nil, false, fmt.Errorf("tbledger: connect %v: %w", addresses, err)
	}
	return c, true, nil
}

// ---- recording fake ---------------------------------------------------------

// FakeClient is an in-memory Client that reproduces the v0.17.0
// result-code contract closely enough to test the Engine: one result row
// per event (AccountCreated / TransferCreated for clean applies), duplicate
// account ids answer AccountExists, duplicate transfer ids answer
// TransferExists (with identical content — a same-id/different-content
// resubmission answers TransferExistsWithDifferentAmount), lookups see
// applied balances, and GetAccountTransfers replays applied transfers
// in commit order. Every call is recorded for assertions.
type FakeClient struct {
	mu sync.Mutex

	Accounts  map[[16]byte]tb.Account
	Transfers map[[16]byte]tb.Transfer
	Order     [][16]byte // transfer ids in commit order

	// Err, when set, is returned by every mutating call (failure
	// injection for the never-fatal write-through tests).
	Err error

	// Recorded calls.
	CreateAccountsCalls  [][]tb.Account
	CreateTransfersCalls [][]tb.Transfer
	LookupCalls          [][]tb.Uint128
	FilterCalls          []tb.AccountFilter
	Closed               bool
}

func NewFakeClient() *FakeClient {
	return &FakeClient{
		Accounts:  map[[16]byte]tb.Account{},
		Transfers: map[[16]byte]tb.Transfer{},
	}
}

func (f *FakeClient) CreateAccounts(accounts []tb.Account) ([]tb.CreateAccountResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.CreateAccountsCalls = append(f.CreateAccountsCalls, append([]tb.Account{}, accounts...))
	if f.Err != nil {
		return nil, f.Err
	}
	var results []tb.CreateAccountResult
	for _, a := range accounts {
		key := a.ID.Bytes()
		if _, ok := f.Accounts[key]; ok {
			results = append(results, tb.CreateAccountResult{Status: tb.AccountExists})
			continue
		}
		f.Accounts[key] = a
		// v0.17.0: one result row per event, Created on clean apply.
		results = append(results, tb.CreateAccountResult{Status: tb.AccountCreated})
	}
	return results, nil
}

func (f *FakeClient) CreateTransfers(transfers []tb.Transfer) ([]tb.CreateTransferResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.CreateTransfersCalls = append(f.CreateTransfersCalls, append([]tb.Transfer{}, transfers...))
	if f.Err != nil {
		return nil, f.Err
	}
	// Linked-chain atomicity: validate every event first; any hard
	// failure (unknown account) fails the whole batch the way a linked
	// chain does. Duplicates (TransferExists) are idempotent no-ops.
	// v0.17.0: one result row per event, in submission order.
	results := make([]tb.CreateTransferResult, len(transfers))
	hardFail := false
	for i, t := range transfers {
		key := t.ID.Bytes()
		results[i].Status = tb.TransferCreated
		if prev, ok := f.Transfers[key]; ok {
			if prev.Amount != t.Amount {
				results[i].Status = tb.TransferExistsWithDifferentAmount
				hardFail = true
			} else {
				results[i].Status = tb.TransferExists
			}
			continue
		}
		if _, ok := f.Accounts[t.DebitAccountID.Bytes()]; !ok {
			results[i].Status = tb.TransferDebitAccountNotFound
			hardFail = true
			continue
		}
		if _, ok := f.Accounts[t.CreditAccountID.Bytes()]; !ok {
			results[i].Status = tb.TransferCreditAccountNotFound
			hardFail = true
			continue
		}
	}
	if hardFail {
		return results, nil
	}
	// Apply: new transfers move balances; duplicates do not re-apply.
	for _, t := range transfers {
		key := t.ID.Bytes()
		if _, dup := f.Transfers[key]; dup {
			continue
		}
		f.Transfers[key] = t
		f.Order = append(f.Order, key)
		dr := f.Accounts[t.DebitAccountID.Bytes()]
		dr.DebitsPosted = addU128(dr.DebitsPosted, t.Amount)
		f.Accounts[t.DebitAccountID.Bytes()] = dr
		cr := f.Accounts[t.CreditAccountID.Bytes()]
		cr.CreditsPosted = addU128(cr.CreditsPosted, t.Amount)
		f.Accounts[t.CreditAccountID.Bytes()] = cr
	}
	return results, nil
}

func (f *FakeClient) LookupAccounts(accountIDs []tb.Uint128) ([]tb.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.LookupCalls = append(f.LookupCalls, append([]tb.Uint128{}, accountIDs...))
	out := make([]tb.Account, 0, len(accountIDs))
	for _, id := range accountIDs {
		if a, ok := f.Accounts[id.Bytes()]; ok {
			out = append(out, a)
		}
	}
	return out, nil
}

func (f *FakeClient) GetAccountTransfers(filter tb.AccountFilter) ([]tb.Transfer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.FilterCalls = append(f.FilterCalls, filter)
	flags := filter.AccountFilterFlags()
	var out []tb.Transfer
	for _, key := range f.Order {
		t := f.Transfers[key]
		if t.DebitAccountID == filter.AccountID && flags.Debits {
			out = append(out, t)
		} else if t.CreditAccountID == filter.AccountID && flags.Credits {
			out = append(out, t)
		}
	}
	if flags.Reversed {
		sort.Slice(out, func(i, j int) bool { return out[i].Timestamp > out[j].Timestamp })
	}
	if filter.Limit > 0 && uint32(len(out)) > filter.Limit {
		out = out[:filter.Limit]
	}
	return out, nil
}

func (f *FakeClient) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Closed = true
}

// addU128 adds two u128 values (test double; domain amounts fit u64).
func addU128(a, b tb.Uint128) tb.Uint128 {
	alo, ahi := a.Uint64()
	blo, bhi := b.Uint64()
	lo := alo + blo
	hi := ahi + bhi
	if lo < alo { // carry
		hi++
	}
	var raw [16]byte
	binary.LittleEndian.PutUint64(raw[:8], lo)
	binary.LittleEndian.PutUint64(raw[8:], hi)
	return tb.BytesToUint128(raw)
}
