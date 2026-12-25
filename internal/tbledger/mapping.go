// Package tbledger is the Wave 16 Track A TigerBeetle adapter: the TB
// client seam, the deterministic account mapping, and the Engine that
// mirrors the internal/ledger contract against a TigerBeetle cluster.
// TigerBeetle is the ledger HOT PATH; the Postgres journal stays the
// shadow/backup (dual-write switch: Wave 16 Track B; adoption gate:
// AC-05, internal/tbgate — see docs/TIGERBEETLE.md).
//
// TOOLCHAIN: tigerbeetle-go is pinned at v0.17.0 — v0.18.x requires a
// Go 1.26 toolchain. Build/test with GOTOOLCHAIN=local on Go 1.23.
package tbledger

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	tb "github.com/tigerbeetle/tigerbeetle-go"

	"github.com/munisp/pfaengine/internal/ledger"
)

// ---- TB identifier layout -------------------------------------------------
//
// TigerBeetle accounts and transfers are addressed by u128 ids. We never
// mint random ids: every id is DERIVED so a repost is idempotent and a
// restart loses nothing.
//
// Account id: first 16 bytes of
//
//	sha256("pfaengine/tb-account/v1|" + tenant_id + "|" + account_id)
//
// interpreted as the raw (little-endian) u128 bytes. If the digest ever
// lands on a value TigerBeetle forbids as an id (0 or 2^128-1), the
// seed is rehashed with a "|#n" retry suffix until valid — still
// deterministic.
//
// Collision model: ids are 128 bits of sha256 output. With ~10^6
// accounts per tenant the birthday-bound collision probability is
// ~10^-27 — negligible. A collision would additionally surface as a
// unique-key violation on tb_account_map (tenant_id, tb_id) at
// write-through time (migration 0036), never as silently merged money.
// The registry is also the REVERSE lookup (tb_id -> account_id) the
// AC-05 parity job uses to decode TB history.
//
// Transfer id: first 16 bytes of
//
//	sha256("pfaengine/tb-transfer/v1|" + tenant + "|" + reference + "|" +
//	       debit_account + "|" + credit_account + "|" + seq)
//
// where seq is the posting-pair index inside the journal entry. Because
// the id is a pure function of (ref, legs, seq), re-Post-ing the same
// reference reproduces the same transfer ids and TigerBeetle answers
// TransferExists instead of double-applying — see engine.go.

// TB ledger codes. NOTE the deliberate inversion of the Wave 16 brief
// sketch: the brief sketched ledger=account-type, code=currency, but
// TigerBeetle requires BOTH legs of a transfer (and the transfer
// itself) to share one ledger, and double-entry postings almost always
// cross account types (Asset cash -> Liability RSA). Currency is the
// only dimension postings never cross, so CURRENCY IS THE TB LEDGER:
//
//	1 = NGN (amounts in kobo)
//	2 = USD (amounts in cents)
//
// Amounts stay integer minor units end to end — TigerBeetle has no
// floats (DA-03).
const (
	LedgerNGN uint32 = 1
	LedgerUSD uint32 = 2
)

// TB account codes carry the chart-of-account type:
//
//	1 = ASSET, 2 = LIABILITY, 3 = EQUITY, 4 = INCOME, 5 = EXPENSE,
//	6 = SUSPENSE
//
// (Codes are u16 in TigerBeetle; both ledger and code must be non-zero.)
const (
	CodeAsset     uint16 = 1
	CodeLiability uint16 = 2
	CodeEquity    uint16 = 3
	CodeIncome    uint16 = 4
	CodeExpense   uint16 = 5
	CodeSuspense  uint16 = 6
)

// transferCode is the single TB transfer code for ordinary journal
// postings (non-zero is mandatory). Pending/2-phase transfers are a
// later wave; the code leaves room to grow.
const transferCode uint16 = 1

// LedgerForCurrency maps an ISO currency to its TB ledger code. Unknown
// currencies fail closed (0 is invalid in TigerBeetle).
func LedgerForCurrency(currency string) (uint32, error) {
	switch currency {
	case "NGN":
		return LedgerNGN, nil
	case "USD":
		return LedgerUSD, nil
	default:
		return 0, fmt.Errorf("tbledger: no TB ledger code for currency %q", currency)
	}
}

// CodeForAccountType maps a ledger.AccountType to its TB account code.
func CodeForAccountType(t ledger.AccountType) (uint16, error) {
	switch t {
	case ledger.Asset:
		return CodeAsset, nil
	case ledger.Liability:
		return CodeLiability, nil
	case ledger.Equity:
		return CodeEquity, nil
	case ledger.Income:
		return CodeIncome, nil
	case ledger.Expense:
		return CodeExpense, nil
	case ledger.Suspense:
		return CodeSuspense, nil
	default:
		return 0, fmt.Errorf("tbledger: no TB code for account type %q", t)
	}
}

// Mapping is one tenant's account <-> TigerBeetle identity binding. It
// is the row shape of tb_account_map (migration 0036); the store repo
// (internal/store.TBAccountMapRepo) persists it.
type Mapping struct {
	TenantID  string `json:"tenant_id"`
	AccountID string `json:"account_id"`
	// TBID is the lowercase hex of the 16 raw u128 bytes (the
	// tb.Uint128.Bytes() little-endian layout), 32 chars.
	TBID     string `json:"tb_id"`
	TBLedger int    `json:"tb_ledger"`
	Currency string `json:"currency"`
}

// deriveID hashes seed to a TB-valid u128 (never 0 or 2^128-1; retry
// suffix keeps the derivation deterministic even then).
func deriveID(seed string) tb.Uint128 {
	for n := 0; ; n++ {
		s := seed
		if n > 0 {
			s = fmt.Sprintf("%s|#%d", seed, n)
		}
		sum := sha256.Sum256([]byte(s))
		id := tb.BytesToUint128([16]byte(sum[:16]))
		if lo, hi := id.Uint64(); lo != 0 || hi != 0 {
			if lo != ^uint64(0) || hi != ^uint64(0) {
				return id
			}
		}
	}
}

// AccountID derives the TigerBeetle u128 account id for a tenant
// account. Pure function: same input, same id, forever.
func AccountID(tenantID, accountID string) tb.Uint128 {
	return deriveID("pfaengine/tb-account/v1|" + tenantID + "|" + accountID)
}

// TransferID derives the deterministic TB transfer id for one posting
// pair (seq-th pair) of a journal entry. See the package header for the
// idempotency scheme.
func TransferID(tenantID, reference, debitAccountID, creditAccountID string, seq int) tb.Uint128 {
	return deriveID(fmt.Sprintf("pfaengine/tb-transfer/v1|%s|%s|%s|%s|%d",
		tenantID, reference, debitAccountID, creditAccountID, seq))
}

// EntryUserData derives the entry-scoped user_data_128 stamped on every
// transfer of one journal entry (sha256 of tenant|reference), so the
// full entry is recoverable/queryable from the TB side.
func EntryUserData(tenantID, reference string) tb.Uint128 {
	return deriveID("pfaengine/tb-entry/v1|" + tenantID + "|" + reference)
}

// MappingFor derives the full account mapping for one account.
func MappingFor(tenantID string, a ledger.Account) (Mapping, error) {
	led, err := LedgerForCurrency(a.Currency)
	if err != nil {
		return Mapping{}, err
	}
	id := AccountID(tenantID, a.ID)
	return Mapping{
		TenantID:  tenantID,
		AccountID: a.ID,
		TBID:      hex.EncodeToString(bytesOf(id)),
		TBLedger:  int(led),
		Currency:  a.Currency,
	}, nil
}

// bytesOf returns the 16 raw (little-endian) bytes of a u128.
func bytesOf(id tb.Uint128) []byte {
	b := id.Bytes()
	return b[:]
}

// parseTBID reverses the hex tb_id form back into a tb.Uint128.
func parseTBID(hexID string) (tb.Uint128, error) {
	raw, err := hex.DecodeString(hexID)
	if err != nil || len(raw) != 16 {
		return tb.Uint128{}, fmt.Errorf("tbledger: invalid tb_id %q", hexID)
	}
	return tb.BytesToUint128([16]byte(raw)), nil
}

// uint64Of converts a TB u128 amount/balance to uint64. Balances beyond
// uint64 are out of domain (integer minor units, DA-03) and fail loud.
func uint64Of(v tb.Uint128) (uint64, error) {
	lo, hi := v.Uint64()
	if hi != 0 {
		return 0, fmt.Errorf("tbledger: u128 value overflows uint64 (hi=%d)", hi)
	}
	return lo, nil
}
