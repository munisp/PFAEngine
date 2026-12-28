package recon

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/munisp/pfaengine/internal/persist"
)

// snapshotKind is the snapshot kind for reconciliation exceptions.
const snapshotKind = "recon.exception"

// AttachSink wires write-through snapshot persistence: every raised or
// resolved exception is saved, so the exception queue (and the suspense
// ageing it feeds) survives a restart instead of starting empty.
func (e *Engine) AttachSink(s persist.Sink) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sink = s
}

// saveLocked persists one exception; callers hold e.mu. Nil-safe.
func (e *Engine) saveLocked(ex *Exception) {
	if e.sink == nil || ex == nil {
		return
	}
	persist.Save(e.sink, snapshotKind, ex.TenantID, ex.ID, *ex)
}

// Restore rehydrates exceptions from boot snapshots (foreign kinds are
// ignored), rebuilds the per-employer suspense ageing for open ones and
// advances the ID sequence past every restored "exc-N".
func (e *Engine) Restore(snaps []persist.Snapshot) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range persist.OfKind(snaps, snapshotKind) {
		var ex Exception
		if err := json.Unmarshal(s.Payload, &ex); err != nil {
			return err
		}
		if ex.ID == "" {
			continue
		}
		if _, known := e.exceptions[ex.ID]; known {
			continue
		}
		cp := ex
		e.exceptions[ex.ID] = &cp
		if ex.ResolvedAt.IsZero() {
			if ex.Reason == ReasonUnmatchedReceipt && ex.Expected == 0 {
				e.suspense[ex.EmployerID] += ex.Received
			} else {
				e.suspense[ex.EmployerID] += ex.Expected - ex.Received
			}
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(ex.ID, "exc-")); err == nil && n > e.seq {
			e.seq = n
		}
	}
	return nil
}
