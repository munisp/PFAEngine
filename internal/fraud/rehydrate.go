package fraud

import "strconv"

// Boot rehydration (NFR-10): cases written through to
// store.InnovateRepo are loaded back into the in-memory queue on startup
// so the investigator queue survives restarts. Idempotent by case ID.

// LoadCase rehydrates one durable case. An already-known case is
// overwritten with the durable copy (the durable status reflects
// resolutions made before the restart). The case sequence is advanced
// past the restored ID so newly opened cases never collide. Scoring
// history is intentionally not rehydrated — it is not persisted and
// rebuilds naturally with new transactions.
func (e *Engine) LoadCase(c Case) {
	e.mu.Lock()
	defer e.mu.Unlock()
	bumpSeq(&e.caseSeq, c.ID)
	cp := c
	e.cases[cp.ID] = &cp
}

// bumpSeq advances seq past the numeric suffix of id ("fc-000012" → 12).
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
