package retiree

import (
	"encoding/json"
	"strconv"

	"github.com/munisp/pfaengine/internal/persist"
)

// Snapshot kinds owned by this engine (NFR-10 durability). Retiree rows
// carry the liveness/suspension state the payroll gate and the scheduler's
// retiree-campaign job depend on; payroll runs persist so period totals
// survive restarts for reconciliation.
const (
	kindRetiree    = "retiree.retiree"
	kindPayrollRun = "retiree.payroll_run"
)

// AttachSink wires write-through snapshot persistence (nil disables it,
// pure in-memory mode). Every mutation after attach upserts the affected
// retiree/run; boot rehydration is Restore.
func (r *Register) AttachSink(s persist.Sink) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sink = s
}

// Restore rehydrates retirees and payroll runs from snapshots, ignoring
// foreign kinds. It performs no side-effects (no events, no re-persist)
// and is idempotent: retirees upsert by RSA ID, runs dedupe by ID. The
// payroll ID sequence is advanced past every restored "pay-N" ID so
// post-restore runs never collide with restored ones.
func (r *Register) Restore(snaps []persist.Snapshot) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, sn := range persist.OfKind(snaps, kindRetiree) {
		var rt Retiree
		if err := json.Unmarshal(sn.Payload, &rt); err != nil {
			return err
		}
		cp := rt
		r.retirees[cp.RSAID] = &cp
	}
	seen := make(map[string]bool, len(r.runs))
	for _, run := range r.runs {
		seen[run.ID] = true
	}
	for _, sn := range persist.OfKind(snaps, kindPayrollRun) {
		var run PayrollRun
		if err := json.Unmarshal(sn.Payload, &run); err != nil {
			return err
		}
		if seen[run.ID] {
			continue
		}
		seen[run.ID] = true
		bumpSeq(&r.seq, run.ID)
		r.runs = append(r.runs, run)
	}
	return nil
}

// bumpSeq advances seq past the numeric suffix of id ("pay-12" → 12) so
// freshly generated payroll-run IDs never collide with restored ones.
func bumpSeq(seq *int, id string) {
	i := len(id)
	for i > 0 && id[i-1] >= '0' && id[i-1] <= '9' {
		i--
	}
	if i == len(id) {
		return
	}
	if n, err := strconv.Atoi(id[i:]); err == nil && n > *seq {
		*seq = n
	}
}
