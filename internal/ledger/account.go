package ledger

// Wave 5 (0017_ledger_hardening.sql): the chart of accounts is now
// durable (ledger_account). The engine's account registry stays in-memory
// for the hot path; an optional AccountRecorder write-through mirrors
// every successful OpenAccount into Postgres so the registry survives
// restarts and is listable by other services. This is strictly additive:
// no existing engine API changed, and the recorder is nil-safe (unset =
// in-memory only, exactly the Wave 2 behaviour).

import (
	"context"
	"sort"
)

// AccountRecorder persists account registry rows. The Postgres
// implementation is store.LedgerAccountRepo; tests use in-memory fakes.
// Implementations must be idempotent by (tenant_id, account_id):
// re-recording an account refreshes its metadata, never errors on
// duplicates.
type AccountRecorder interface {
	UpsertAccount(ctx context.Context, tenantID string, a Account) error
}

// AttachAccountRecorder wires the durable account registry write-through.
// Passing nil detaches it. Recorder failures never fail OpenAccount —
// they are reported via OnError, mirroring the journal write-through
// policy (the hot path holds, failures are logged).
func (l *Ledger) AttachAccountRecorder(r AccountRecorder) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recorder = r
}

// Accounts returns the account registry, sorted by ID (deterministic for
// API responses and tests). Additive Wave 5 accessor; the accounts map
// itself is never exposed.
func (l *Ledger) Accounts() []Account {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Account, 0, len(l.accounts))
	for _, a := range l.accounts {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// recordLocked write-throughs one opened account. Failures are reported
// via OnError and never break OpenAccount (same policy as persistLocked
// for journal entries). Callers hold l.mu.
func (l *Ledger) recordLocked(a Account) {
	if err := l.recorder.UpsertAccount(context.Background(), a.TenantID, a); err != nil {
		OnError(err)
	}
}
