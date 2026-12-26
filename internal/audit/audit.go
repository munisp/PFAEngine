// Package audit implements SC-02 / NFR-05 / FR-306: append-only
// hash-chained WORM event store with nightly chain verification and
// dual-control export.
//
// Durability model (Wave 6): the Store is an in-memory projection of the
// durable audit_event table (db/migrations/0001_init.sql). When a Repo is
// attached (AttachRepo) every Append writes through to Postgres — the repo
// assigns the durable seq and chain links under a tenant-scoped
// serialization, so the DB is authoritative — and Restore/RestoreAll
// fast-forward the projection to the durable chain on boot. Without a Repo
// the Store keeps its previous purely in-memory behaviour (dev/test mode).
//
// Chains are PER TENANT: H(n) = sha256(H(n-1) | record) links events of one
// tenant only, matching the audit_event tip query
// (WHERE tenant_id=$1 ORDER BY seq DESC). The flattened Events() slice is
// the append-ordered union of all tenant chains (unchanged API).
package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

var ErrChainBroken = errors.New("audit: hash chain verification failed")
var ErrDualControl = errors.New("audit: export requires two distinct staff approvers")

// Event is a WORM audit record. Hash chains: H(n) = sha256(H(n-1) | record).
type Event struct {
	Seq        uint64          `json:"seq"`
	TenantID   string          `json:"tenant_id"`
	Actor      string          `json:"actor"`
	Action     string          `json:"action"`
	EntityType string          `json:"entity_type"`
	EntityID   string          `json:"entity_id"`
	Before     json.RawMessage `json:"before,omitempty"`
	After      json.RawMessage `json:"after,omitempty"`
	ConsentRef string          `json:"consent_ref,omitempty"`
	KYCRef     string          `json:"kyc_ref,omitempty"`
	At         time.Time       `json:"at"`
	PrevHash   string          `json:"prev_hash"`
	Hash       string          `json:"hash"`
}

// Record is the input to Append. The json tags are additive (Go field
// names and Append semantics are unchanged) so POST /v1/audit/events
// bodies written in snake_case (entity_type, entity_id, before, after,
// consent_ref, kyc_ref) bind — previously only actor/action/tenant_id
// matched encoding/json's case-insensitive default. Note the audit
// service overwrites TenantID from the tenant header, so tenant_id in the
// body is accepted but never trusted.
type Record struct {
	TenantID   string `json:"tenant_id"`
	Actor      string `json:"actor"`
	Action     string `json:"action"`
	EntityType string `json:"entity_type"`
	EntityID   string `json:"entity_id"`
	Before     any    `json:"before,omitempty"`
	After      any    `json:"after,omitempty"`
	ConsentRef string `json:"consent_ref,omitempty"`
	KYCRef     string `json:"kyc_ref,omitempty"`
	// SigningContext is the Wave-13 (Track A) e-sign execution context
	// (PenCom/INSP/CIR/Surv/2026/927 audit-trail requirement: IP address,
	// timestamp, device id, OTP evidence). ADDITIVE and optional: it is
	// nil for every non-esign record and nil-safe at every consumer.
	// Append does not hash or persist it directly — the esign engine
	// mirrors the same context into After so the durable chain covers it
	// (ComputeHash canonicalizes After); this typed slot exists so
	// producers and inspectors share one canonical shape.
	SigningContext *SigningContext `json:"signing_context,omitempty"`
}

// SigningContext captures HOW an electronic signature was executed:
// the edge-verified client IP, the device fingerprint header, the user
// agent, the OTP delivery reference and the execution timestamp.
type SigningContext struct {
	IP        string    `json:"ip,omitempty"`
	DeviceID  string    `json:"device_id,omitempty"`
	UserAgent string    `json:"user_agent,omitempty"`
	OTPRef    string    `json:"otp_ref,omitempty"`
	At        time.Time `json:"at"`
}

// Store is the append-only chain projection. The zero value is not ready;
// use NewStore.
type Store struct {
	mu     sync.Mutex
	events []Event // flattened, append-ordered union of all tenant chains

	tips     map[string]string          // tenant -> current chain tip hash
	nextSeq  map[string]uint64          // tenant -> highest seq observed
	known    map[string]map[uint64]bool // tenant -> seqs already projected
	restored map[string]bool            // tenant -> fast-forwarded from Repo
	repo     Repo
	// readRepo is an OPTIONAL read-only repo pointed at a read replica
	// (AttachReadRepo; READ_DATABASE_URL in cmd/audit). Only read-only,
	// replication-lag-tolerant paths use it: VerifyDB, Export and the
	// reindex chain snapshot. Writes (Append) and the projection
	// fast-forward (Restore/refreshLocked) always use repo — the
	// projection must never read a lagging replica or the search
	// fallback would silently miss the newest events. Nil => read paths
	// fall back to repo (single-DSN deployments are unaffected).
	readRepo Repo
	indexer  Indexer // fail-soft search write-through (opensearch.go)
}

func NewStore() *Store {
	return &Store{
		tips:     map[string]string{},
		nextSeq:  map[string]uint64{},
		known:    map[string]map[uint64]bool{},
		restored: map[string]bool{},
	}
}

// ComputeHash derives H(n) for a record whose Seq is set: sha256 over the
// previous tip and the canonical record fields. After is canonicalized
// (JSON decode/re-encode, numbers preserved as literals) before hashing so
// the digest survives the audit_event JSONB round trip — jsonb normalizes
// key order and whitespace on write, so hashing the raw input bytes would
// break re-verification of rows loaded back from the durable store.
func ComputeHash(prev string, e *Event) string {
	h := sha256.New()
	h.Write([]byte(prev))
	h.Write([]byte(fmt.Sprintf("%d|%s|%s|%s|%s|%s|%s|%s",
		e.Seq, e.TenantID, e.Actor, e.Action, e.EntityType, e.EntityID,
		e.At.UTC().Format(time.RFC3339Nano), canonicalJSON(e.After))))
	return hex.EncodeToString(h.Sum(nil))
}

// computeHash is the unexported alias kept for internal call sites.
func computeHash(prev string, e *Event) string { return ComputeHash(prev, e) }

// canonicalJSON returns the deterministic Go-canonical encoding of raw
// ("" for empty). Decoding with UseNumber keeps integer literals exact
// (kobo amounts exceed float53) — the encoding is idempotent, so applying
// it at write time and again on rows read back from JSONB converges.
func canonicalJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return string(raw) // not JSON (defensive): hash as-is
	}
	b, err := json.Marshal(v)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// Append writes a record to the chain. No update or delete exists (WORM).
//
// With a Repo attached the durable store is authoritative: the tenant chain
// is fast-forwarded on first touch (boot recovery, see persist.go), then
// the Repo assigns the durable seq and chain links atomically under
// tenant-scoped serialization and the returned Event is projected into
// memory. A write-through failure is reported via OnError and the event is
// appended to the local chain anyway (degraded mode — mirrors the ledger's
// "never break the hot path" convention); the divergence is reconciled by
// the next boot Restore because the durable chain is authoritative.
func (s *Store) Append(r Record) Event {
	s.mu.Lock()
	defer s.mu.Unlock()

	e := Event{
		TenantID: r.TenantID, Actor: r.Actor, Action: r.Action,
		EntityType: r.EntityType, EntityID: r.EntityID,
		ConsentRef: r.ConsentRef, KYCRef: r.KYCRef,
		// timestamptz stores microseconds — truncate so the hashed instant
		// survives the durable round trip bit-for-bit.
		At: time.Now().UTC().Truncate(time.Microsecond),
	}
	if r.Before != nil {
		e.Before, _ = json.Marshal(r.Before)
	}
	if r.After != nil {
		e.After, _ = json.Marshal(r.After)
	}

	if s.repo != nil {
		// Read-through refresh around the write-through: merge events other
		// services committed since our last sync, then append, then merge
		// anything committed in between (an event can land with a LOWER seq
		// than ours — it held the tenant lock before us — so the second
		// refresh starts from the pre-append base and VerifyAt tolerates
		// out-of-order flattened projection entries).
		s.refreshLocked(bgCtx(), e.TenantID, s.nextSeq[e.TenantID])
		baseSeq := s.nextSeq[e.TenantID]
		if ev, err := s.repo.Append(bgCtx(), e); err == nil {
			s.appendLocked(ev)
			s.refreshLocked(bgCtx(), e.TenantID, baseSeq)
			s.indexLocked(ev)
			return ev
		} else {
			OnError(err) // degraded: fall through to the local chain
		}
	}

	e.Seq = s.nextSeq[e.TenantID] + 1
	e.PrevHash = s.tips[e.TenantID]
	e.Hash = computeHash(e.PrevHash, &e)
	s.appendLocked(e)
	s.indexLocked(e)
	return e
}

// appendLocked projects e into memory, advancing the tenant tip. The tip
// tracks the HIGHEST-seq event: read-through merges can deliver events
// older than the current tip (another service committed between our
// refreshes), which must not drag the tip backwards. Callers hold s.mu.
func (s *Store) appendLocked(e Event) {
	s.events = append(s.events, e)
	if e.Seq >= s.nextSeq[e.TenantID] {
		s.nextSeq[e.TenantID] = e.Seq
		s.tips[e.TenantID] = e.Hash
	}
	if s.known[e.TenantID] == nil {
		s.known[e.TenantID] = map[uint64]bool{}
	}
	s.known[e.TenantID][e.Seq] = true
}

// Verify recomputes every tenant chain (run nightly, SC-02).
func (s *Store) Verify() error {
	_, err := s.VerifyAt()
	return err
}

// VerifyAt recomputes every tenant chain like Verify but reports the index
// (into the flattened Events() slice) of the first corrupt entry (-1 when
// all chains are intact) so operators and the audit-verify job can point at
// the tamper evidence without a rescan. Each tenant chain is verified in
// durable seq order — read-through merges can leave the flattened
// projection append-ordered rather than seq-ordered when services share a
// tenant chain — starting from the empty root and following prev_hash
// links.
func (s *Store) VerifyAt() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	byTenant := map[string][]int{}
	for i := range s.events {
		byTenant[s.events[i].TenantID] = append(byTenant[s.events[i].TenantID], i)
	}
	// Deterministic first-failure reporting across tenants.
	tenants := make([]string, 0, len(byTenant))
	for t := range byTenant {
		tenants = append(tenants, t)
	}
	sort.Strings(tenants)
	for _, t := range tenants {
		idxs := byTenant[t]
		sort.Slice(idxs, func(a, b int) bool { return s.events[idxs[a]].Seq < s.events[idxs[b]].Seq })
		prev := ""
		for _, i := range idxs {
			e := &s.events[i]
			if e.PrevHash != prev || e.Hash != computeHash(prev, e) {
				return i, fmt.Errorf("%w at seq %d (tenant %s)", ErrChainBroken, e.Seq, e.TenantID)
			}
			prev = e.Hash
		}
	}
	return -1, nil
}

// Events returns the flattened chains (for inspection/replay).
func (s *Store) Events() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Event{}, s.events...)
}

// Export produces a PenCom inspection slice under dual control (§6.3 audit
// export). With a Repo attached the export is read from the durable chain
// (authoritative); otherwise from the in-memory projection. A durable read
// failure is returned — export never silently falls back to the projection.
// When a read replica is attached (AttachReadRepo) the durable read goes
// there: LAG CAVEAT — the export may trail the primary by the replication
// lag, which is acceptable for inspection reads but never for write paths.
func (s *Store) Export(tenantID string, approver1, approver2 string) ([]Event, error) {
	if approver1 == "" || approver2 == "" || approver1 == approver2 {
		return nil, ErrDualControl
	}
	s.mu.Lock()
	repo := s.readRepoOr()
	s.mu.Unlock()
	if repo != nil {
		return repo.LoadChain(bgCtx(), tenantID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Event
	for _, e := range s.events {
		if e.TenantID == tenantID {
			out = append(out, e)
		}
	}
	return out, nil
}
