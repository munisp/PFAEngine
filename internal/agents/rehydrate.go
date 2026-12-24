package agents

import "strconv"

// Boot rehydration (NFR-10): agents, enrolments and the WORM commission
// ledger written through to store.InnovateRepo are loaded back into the
// in-memory engine on startup — without it, accredited agents vanish
// after a restart (Enrol/PayCommission consult the in-memory map).
// Idempotent by (tenant, id).

// LoadAgent rehydrates one accredited agent. An already-known agent is
// overwritten with the durable copy (suspension state at shutdown wins).
// The shared ID sequence is advanced past the restored ID so new
// agents/enrolments/commissions never collide.
func (e *Engine) LoadAgent(a Agent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	bumpSeq(&e.seq, a.ID)
	cp := a
	e.agents[cp.TenantID+"|"+cp.ID] = &cp
}

// LoadEnrolment rehydrates one agent-originated enrolment. Duplicate
// IDs are skipped (enrolments are append-only).
func (e *Engine) LoadEnrolment(en Enrolment) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ex := range e.enrolments {
		if ex.ID == en.ID {
			return
		}
	}
	bumpSeq(&e.seq, en.ID)
	e.enrolments = append(e.enrolments, en)
}

// LoadCommission rehydrates one WORM commission entry. Duplicate IDs
// are skipped (the ledger is append-only).
func (e *Engine) LoadCommission(c Commission) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ex := range e.commissions {
		if ex.ID == c.ID {
			return
		}
	}
	bumpSeq(&e.seq, c.ID)
	e.commissions = append(e.commissions, c)
}

// LoadActivity rehydrates one KPI activity-log entry (G7). Duplicate IDs
// are skipped (the log is append-only).
func (e *Engine) LoadActivity(a Activity) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ex := range e.activities {
		if ex.ID == a.ID {
			return
		}
	}
	bumpSeq(&e.seq, a.ID)
	e.activities = append(e.activities, a)
}

// LoadKPIAssessment rehydrates one KPI assessment (G7). The assessment's
// bonus commission row is restored separately via LoadCommission — the
// WORM ledger stays the single source of truth for money.
func (e *Engine) LoadKPIAssessment(a KPIAssessment) {
	e.mu.Lock()
	defer e.mu.Unlock()
	bumpSeq(&e.seq, a.ID)
	cp := a
	e.assessments[cp.TenantID+"|"+cp.AgentID+"|"+cp.Period] = &cp
}

// bumpSeq advances seq past the numeric suffix of id ("agt-000012" → 12).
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
