package micropension

// repo.go — Wave 20 Track A (NFR-10): durable PPP account registry
// contract.
//
// The PPP accounts were in-memory only (member-svc held them in a plain
// map): a restart evaporated balances, the Sep-2025 seasoning clocks,
// the per-account contingent-split override, the formal-remittance
// conversion clock and the one-way CPS-conversion flag. This file
// defines the durable store contract (mirroring
// contribution.InstantRepo): member-svc writes through on every account
// mutation and rehydrates per tenant at boot via RestoreAccounts
// (DB-wins per person). The Postgres implementation is
// internal/store.MicroRepo (db/migrations/0041_micropension.sql).

import "context"

// AccountRow is one durable micropension_account row: the PPP account
// keyed by tenant + person. The contingent-withdrawal register is NOT
// carried here — it stays authoritative in micropension_withdrawal
// (0027) and restores separately (Account.RestoreWithdrawals).
type AccountRow struct {
	TenantID string  `json:"tenant_id"`
	PersonID string  `json:"person_id"`
	Account  Account `json:"account"`
}

// MicroRepo is the durable store contract for PPP accounts
// (db/migrations/0041_micropension.sql; the Postgres implementation is
// internal/store.MicroRepo). All methods are ctx-first; a nil concrete
// repo is a safe no-op (platform nil-safe repo convention).
type MicroRepo interface {
	// SaveAccount upserts one account row keyed (tenant, person). The
	// CPS conversion is terminal at the DB level: the upsert only
	// advances a row still unconverted, so a stale write-through racing
	// the conversion can never resurrect a converted account.
	SaveAccount(ctx context.Context, row AccountRow) error
	// LoadAccounts lists a tenant's account rows for boot restore.
	LoadAccounts(ctx context.Context, tenantID string) ([]AccountRow, error)
}

// RestoreAccounts rehydrates durable PPP account rows into the in-memory
// account map at boot with DB-wins-per-person semantics (mirroring
// contribution.InstantStore.Restore): a row the durable store holds
// replaces the in-memory account under the same person — balances,
// seasoning clocks, the split override and the CPS conversion flag all
// restore (a converted account restores converted and keeps rejecting
// contributions with ErrConverted; a stale in-memory pre-conversion copy
// never resurrects) — while in-memory accounts the durable store does
// not know are kept untouched (they were never persisted, e.g.
// write-through degraded mode).
//
// The contingent-withdrawal register is not part of the account row: a
// replaced account keeps its existing in-memory register, and the
// separate withdrawal restore (Account.RestoreWithdrawals via the
// durable micropension_withdrawal rows) overlays the authoritative
// register afterwards. Callers run RestoreAccounts BEFORE the withdrawal
// restore.
func RestoreAccounts(accounts map[string]*Account, rows []AccountRow) {
	for _, row := range rows {
		if row.PersonID == "" {
			continue
		}
		acct := row.Account
		acct.Withdrawals = nil
		if existing, ok := accounts[row.PersonID]; ok {
			// Preserve the in-memory register until the durable
			// withdrawal rows overlay it (degraded write-through must
			// not silently drop open payouts).
			acct.Withdrawals = existing.Withdrawals
		}
		cp := acct
		accounts[row.PersonID] = &cp
	}
}
