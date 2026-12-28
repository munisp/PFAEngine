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
	"time"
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
// other Repo failure is reported via OnError; in the default fail-open
// model (NFR-10) the entry is additionally queued for background retry
// (see StartPersistRetry) so a transient outage cannot strand it in RAM,
// and the hot path never breaks. In fail-closed mode the caller decides.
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
		l.persistFailures++
		if !l.failClosed {
			l.enqueueRetryLocked(*e)
		}
		OnError(err)
		return err
	}
}

// maxPersistQueue bounds the retry backlog. 10k entries is hours of
// postings at any realistic single-service rate; overflowing it means
// Postgres has been down for a catastrophic window and every dropped
// entry is screamed through OnError (wired to the structured logger with
// CRITICAL severity in main).
const maxPersistQueue = 10000

// enqueueRetryLocked appends a failed entry to the retry queue. On
// overflow the entry still lives in the in-memory journal (fail-open
// semantics) but durability now depends on a restart-time decision, so
// the overflow is reported as a distinct, louder error. Callers hold l.mu.
func (l *Ledger) enqueueRetryLocked(e Entry) {
	if len(l.retryQ) >= maxPersistQueue {
		OnError(errors.New("ledger: persist retry queue full (" + strconv.Itoa(maxPersistQueue) +
			") — entry " + e.ID + " ref " + e.Reference + " is memory-only until restart; RESTORE CANNOT RECOVER IT"))
		return
	}
	l.retryQ = append(l.retryQ, e)
}

// SetPersistFailClosed switches the durable write-through failure mode.
// true: Post returns the Repo error and does not append the entry
// (memory and Postgres stay in lockstep; the caller retries idempotently
// by reference). false (default): NFR-10 fail-open — the entry is
// appended in memory and retried in the background. Wire from
// LEDGER_PERSIST_MODE=fail_closed in services where this engine is the
// PRIMARY store (LEDGER_BACKEND=postgres). Never set it on the
// ledgerswitch shadow: there fail-open lag is the design contract and
// the parity job (internal/ledgerparity) is the safety net.
func (l *Ledger) SetPersistFailClosed(v bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failClosed = v
}

// PersistQueueDepth reports entries awaiting durable retry; PersistFailures
// is the monotonic write-through failure counter. Both are scrape-ready
// health signals (alert when either is > 0 for more than one flush tick).
func (l *Ledger) PersistQueueDepth() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.retryQ)
}

// PersistFailures returns the cumulative count of write-through failures.
func (l *Ledger) PersistFailures() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.persistFailures
}

// StartPersistRetry launches the background durability flusher: every
// interval it retries each queued entry until Postgres acknowledges it.
// Success removes the entry from the queue; a genuine ErrIDCollision on
// retry (another engine persisted different content under this ID) cannot
// be reminted — the in-memory journal already carries the entry under
// this ID — so the entry leaves the queue and the divergence is reported
// via OnError for the parity/reconciliation tooling. Transient errors
// stay queued forever (bounded by maxPersistQueue): the flush never
// silently drops money. Idempotent: a second call is a no-op. The loop
// stops with ctx; entries still queued at shutdown keep the pre-existing
// fail-open restart semantics (Restore replays only what is durable).
func (l *Ledger) StartPersistRetry(ctx context.Context, interval time.Duration) {
	l.mu.Lock()
	if l.retryStarted {
		l.mu.Unlock()
		return
	}
	l.retryStarted = true
	l.mu.Unlock()
	if interval <= 0 {
		interval = 2 * time.Second
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				l.flushRetry()
			}
		}
	}()
}

// flushRetry attempts one durable write per queued entry. SaveEntry is
// idempotent by content, so re-saving an entry that actually committed
// (the ambiguous failure case: error returned after a successful commit)
// is a clean no-op — exactly the property that makes retried recovery safe.
func (l *Ledger) flushRetry() {
	l.mu.Lock()
	r := l.repo
	snapshot := append([]Entry(nil), l.retryQ...)
	l.mu.Unlock()
	if r == nil || len(snapshot) == 0 {
		return
	}
	failed := make(map[string]bool, len(snapshot))
	for _, e := range snapshot {
		err := r.SaveEntry(context.Background(), e.TenantID, e)
		switch {
		case err == nil:
			// durable now — drop from the queue below
		case errors.Is(err, ErrIDCollision):
			// Cannot remint: the in-memory journal already carries this
			// entry under this ID. Drop from the queue and escalate — the
			// parity/reconciliation tooling owns the divergence from here.
			OnError(errors.New("ledger: retry hit durable ID collision with different content (id=" + e.ID +
				" ref=" + e.Reference + ") — in-memory and Postgres disagree; reconcile via ledgerparity"))
		default:
			failed[e.ID] = true // transient: keep retrying next tick
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// Rebuild the queue: keep entries that failed this flush, plus any
	// entries that arrived while the flush ran (their IDs are not in the
	// snapshot, so they pass through untouched). Entry IDs are unique per
	// journal, so the ID-keyed filter cannot drop the wrong entry.
	snapIDs := make(map[string]bool, len(snapshot))
	for _, s := range snapshot {
		snapIDs[s.ID] = true
	}
	kept := l.retryQ[:0]
	for _, e := range l.retryQ {
		if failed[e.ID] || !snapIDs[e.ID] {
			kept = append(kept, e) // still failing, or arrived during the flush
		}
	}
	l.retryQ = kept
}
