package succession

import "strconv"

// Boot rehydration (NFR-10): nomination version rows written through to
// store.InnovateRepo are loaded back into the in-memory vault on startup
// (the death-claim path reads Current/History). Idempotent by nomination
// ID — rows arrive ordered by (member, version).

// Load rehydrates one durable nomination version. Duplicate IDs are
// skipped (WORM history never changes), and the ID sequence is advanced
// past the restored ID so new nominations never collide.
func (e *Engine) Load(n Nomination) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ex := range e.nominations {
		if ex.ID == n.ID {
			return
		}
	}
	bumpSeq(&e.seq, n.ID)
	e.nominations = append(e.nominations, n)
}

// bumpSeq advances seq past the numeric suffix of id ("nom-000012" → 12).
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
