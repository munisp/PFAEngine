package escalation

import "strconv"

// Boot rehydration (NFR-10): rules written through to
// store.InnovateRepo are loaded back into the in-memory engine on
// startup so the annual Tick step-ups survive restarts. Idempotent by
// (tenant, member).

// LoadRule rehydrates one durable rule. An already-known rule is
// overwritten with the durable copy (current_bps/opt-out state at
// shutdown wins). The ID sequence is advanced past the restored ID so
// new enrolments never collide. Events are not rehydrated — they are
// audit-only and rebuild from this boot onward.
func (e *Engine) LoadRule(ru Rule) {
	e.mu.Lock()
	defer e.mu.Unlock()
	bumpSeq(&e.seq, ru.ID)
	cp := ru
	e.rules[cp.TenantID+"|"+cp.MemberID] = &cp
}

// bumpSeq advances seq past the numeric suffix of id ("esc-000012" → 12).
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
