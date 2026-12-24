package mortgage

import "strconv"

// Boot rehydration (NFR-10): applications written through to
// store.InnovateRepo are loaded back into the in-memory engine on
// startup so the SUBMITTED → APPROVED → DISBURSED workflow survives
// restarts. Idempotent by (tenant, id).

// Load rehydrates one durable application. An already-known application
// is overwritten with the durable copy (status decided before the
// restart wins). The ID sequence is advanced past the restored ID so new
// applications never collide.
func (e *Engine) Load(a Application) {
	e.mu.Lock()
	defer e.mu.Unlock()
	bumpSeq(&e.seq, a.ID)
	cp := a
	e.apps[cp.TenantID+"|"+cp.ID] = &cp
}

// bumpSeq advances seq past the numeric suffix of id ("mtg-000012" → 12).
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
