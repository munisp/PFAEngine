package ledger

// Wave 2 (money integrity): Postgres is the single ledger authority.
// The engine keeps its fast in-memory journal (the deterministic-replay
// reference semantics shared with ledger-core/, the Rust mirror) and
// write-throughs every posted entry to a Repo; Restore replays the
// durable journal back into memory on boot and on demand.
//
// Consistency model (write-through + replay refresh):
//   - Post/Reverse validate and append in memory exactly as before,
//     then write through to the Repo in the same critical section. A
//     persistence failure never breaks the hot path but is reported via
//     OnError (mirrors internal/persist.OnError).
//   - Any engine sees another engine's postings after a Repo read:
//     Restore(ctx, tenant) merges every durable entry it has not seen.
//     Services call Restore on boot and before balance/trial-balance
//     reads when a Repo is attached (read-through refresh).
//   - Entry IDs stay deterministic ("le-<seq>"). If the durable store
//     reports the ID already exists with different content
//     (ErrIDCollision — two engines minted the same seq), Post advances
//     the sequence and retries; the entry is never silently dropped.

import (
	"context"
	"errors"
	"strconv"
	"strings"
)

// Repo is the durable write-through contract for the ledger. The Postgres
// implementation is internal/store.LedgerRepo; tests use in-memory fakes.
// Implementations must be idempotent by (tenant_id, id): re-saving an
// entry with identical content is a no-op, and must return an error
// wrapping ErrIDCollision when the ID exists with different content.
type Repo interface {
	SaveEntry(ctx context.Context, tenantID string, e Entry) error
	LoadAll(ctx context.Context, tenantID string) ([]Entry, error)
}

// ErrIDCollision is returned by a Repo when an entry ID is already
// persisted with different content — two engines overlapped their local
// sequences. Post treats it as retriable (advance seq, try again).
var ErrIDCollision = errors.New("ledger: durable entry ID collision (cross-engine seq overlap)")

// OnError receives durable write-through failures. Post never fails the
// hot path on a persistence error, but failures must never be silent in
// production: main wires this to the structured logger (same convention
// as persist.OnError); tests replace it to assert on failures.
var OnError = func(error) {}

// maxIDRetries bounds the collision-retry loop in post.
const maxIDRetries = 64

// AttachRepo wires the durable write-through repository. Passing nil
// detaches it (in-memory fallback). The engine API is unchanged for all
// existing callers.
func (l *Ledger) AttachRepo(r Repo) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.repo = r
}

// Restore replays the durable journal into the in-memory projection.
// Entries already known (by ID) are skipped, so Restore is safe to call
// repeatedly — on boot and as a read-through refresh before balance
// reads. It returns the number of newly applied entries. Without an
// attached Repo it is a no-op (0, nil).
//
// Restore never overwrites local state: the merge is append-only and the
// local sequence is advanced past the highest restored "le-N" ID so
// subsequent Posts cannot collide with restored IDs.
func (l *Ledger) Restore(ctx context.Context, tenantID string) (int, error) {
	l.mu.Lock()
	r := l.repo
	l.mu.Unlock()
	if r == nil {
		return 0, nil
	}
	entries, err := r.LoadAll(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	have := make(map[string]bool, len(l.entries))
	maxSeq := l.seq
	for _, e := range l.entries {
		have[e.ID] = true
		if n, ok := entrySeq(e.ID); ok && n > maxSeq {
			maxSeq = n
		}
	}
	applied := 0
	for _, e := range entries {
		if have[e.ID] {
			continue
		}
		l.appendLocked(e) // keeps net-balance + reference projections current
		have[e.ID] = true
		applied++
		if n, ok := entrySeq(e.ID); ok && n > maxSeq {
			maxSeq = n
		}
	}
	l.seq = maxSeq
	return applied, nil
}

// entrySeq parses the numeric suffix of an engine-minted ID ("le-N").
func entrySeq(id string) (int, bool) {
	s, ok := strings.CutPrefix(id, "le-")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// persistLocked write-throughs one validated entry. On ID collision it
// mints a fresh ID and retries (the entry content is unchanged). Any
// other Repo failure is reported via OnError and the entry stays in
// memory — the hot path never breaks (NFR-10), the failure is logged.
// Callers hold l.mu.
func (l *Ledger) persistLocked(e *Entry) error {
	for attempt := 0; ; attempt++ {
		err := l.repo.SaveEntry(context.Background(), e.TenantID, *e)
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrIDCollision) && attempt < maxIDRetries {
			l.seq++
			e.ID = "le-" + strconv.Itoa(l.seq)
			continue
		}
		OnError(err)
		return err
	}
}
