package fcy

// persist.go — write-through snapshot persistence for the FCY engine
// (NFR-10 durability). Accounts and returns survive restarts: every
// mutation saves a snapshot; on boot the owning service loads all tenant
// snapshots and hands them to Restore. Kinds are namespaced under "fcy."
// and foreign kinds are ignored.

import (
	"encoding/json"

	"github.com/munisp/pfaengine/internal/persist"
)

// Snapshot kinds owned by this engine.
const (
	kindAccount = "fcy.account"
	kindReturn  = "fcy.return"
)

// accountState is the persisted form of one member account (the in-memory
// map key is derived from TenantID/MemberID on restore).
type accountState struct {
	TenantID string  `json:"tenant_id"`
	MemberID string  `json:"member_id"`
	Account  Account `json:"account"`
}

// AttachSink wires write-through snapshot persistence (nil disables it,
// pure in-memory mode).
func (e *Engine) AttachSink(s persist.Sink) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sink = s
}

// Restore rehydrates accounts and returns from snapshots, ignoring foreign
// kinds. It performs no side-effects and does not re-persist; an entity ID
// or ref collision is overwritten by the snapshot (Postgres is
// authoritative).
func (e *Engine) Restore(snaps []persist.Snapshot) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, sn := range persist.OfKind(snaps, kindAccount) {
		var st accountState
		if err := json.Unmarshal(sn.Payload, &st); err != nil {
			return err
		}
		a := st.Account
		e.accounts[key(st.TenantID, st.MemberID)] = &a
	}
	for _, sn := range persist.OfKind(snaps, kindReturn) {
		var ret Return
		if err := json.Unmarshal(sn.Payload, &ret); err != nil {
			return err
		}
		e.returns[key(ret.TenantID, ret.Ref)] = &ret
	}
	return nil
}
