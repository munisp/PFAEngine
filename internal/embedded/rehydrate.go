package embedded

import "strconv"

// Boot rehydration (NFR-10): API keys and webhook subscriptions written
// through to store.InnovateRepo are loaded back into the in-memory
// engine on startup — without it, issued keys stop authorizing after a
// restart (Authorize consults the in-memory hash map only). Idempotent
// by (tenant, id).

// LoadKey rehydrates one durable key (hash only — plaintext tokens are
// never stored). An already-known key is overwritten so pre-restart
// revocations win. The shared ID sequence is advanced past the restored
// ID so new keys/webhooks never collide.
func (e *Engine) LoadKey(k Key) {
	e.mu.Lock()
	defer e.mu.Unlock()
	bumpSeq(&e.seq, k.ID)
	cp := k
	e.keys[cp.TenantID+"|"+cp.ID] = &cp
}

// LoadWebhook rehydrates one durable subscription (including its
// signing secret — Dispatch signs deliveries with it).
func (e *Engine) LoadWebhook(w Webhook) {
	e.mu.Lock()
	defer e.mu.Unlock()
	bumpSeq(&e.seq, w.ID)
	cp := w
	e.webhooks[cp.TenantID+"|"+cp.ID] = &cp
}

// bumpSeq advances seq past the numeric suffix of id ("key-000012" → 12).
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
