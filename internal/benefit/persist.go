package benefit

import (
	"encoding/json"
	"strconv"

	"github.com/munisp/pfaengine/internal/persist"
)

// kindClaim is the snapshot kind owned by this service (NFR-10
// durability). The payload is the full Claim, including the ledger
// references (LedgerEntryID / SettleEntryID) — the deterministic ledger
// reference PAYOUT:{claimID} keeps resolving after a restart because the
// claim ID is restored verbatim and the ledger journal itself is durable
// (internal/ledger Repo write-through + Restore).
const kindClaim = "benefit.claim"

// AttachSink wires write-through snapshot persistence (nil disables it,
// pure in-memory mode). Every state transition after attach upserts the
// claim; boot rehydration is Restore.
func (s *Service) AttachSink(sink persist.Sink) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sink = sink
}

// Restore rehydrates claims from snapshots, ignoring foreign kinds. It
// performs no side-effects (no events, no ledger postings, no
// re-persist) and is idempotent: claims upsert by ID. The claim ID
// sequence is advanced past every restored "clm-N" ID so post-restore
// submissions never collide with restored IDs.
func (s *Service) Restore(snaps []persist.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sn := range persist.OfKind(snaps, kindClaim) {
		var c Claim
		if err := json.Unmarshal(sn.Payload, &c); err != nil {
			return err
		}
		bumpSeq(&s.seq, c.ID)
		cp := c
		s.claims[cp.ID] = &cp
	}
	return nil
}

// bumpSeq advances seq past the numeric suffix of id ("clm-12" → 12) so
// freshly generated claim IDs never collide with restored ones.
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
