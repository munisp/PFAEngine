// Package tbexport implements the AC-05 "dual-control-export"
// capability: exporting the TigerBeetle adoption evidence bundle
// (gate evidence + live replay-parity report + journal-export replay
// payload per scripts/backup-tb.sh, with a sha256 manifest) REQUIRES two
// distinct staff actors — a requester creates a PENDING export request
// and a different approver authorizes production of the bundle (the
// maker-checker convention shared with ISPO waivers, migration merges
// and Mojaloop payouts: approver ≠ requester, 422 DUAL_CONTROL_VIOLATION
// at the route layer). Exporting regulator-grade evidence without dual
// control is exactly the tamper path AC-05 closes: one staff member can
// never unilaterally produce (or refresh) the evidence the adoption gate
// is judged on.
//
// The engine owns ONLY the request state machine (PENDING → EXPORTED)
// and its durability (snapshot write-through via internal/persist, like
// every other pending-state engine — claimsfast, regfile, ...). Bundle
// PRODUCTION (cluster/PG reads + file I/O) lives in the member-svc route
// layer: the route preflights the dual-control check, builds the bundle,
// then commits it atomically via Approve. A bundle-build failure leaves
// the request PENDING and retryable; a re-approval of an EXPORTED
// request is a hard conflict, so the audit chain always shows exactly
// who authorized which bytes (manifest sha256 recorded on the request).
package tbexport

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
)

// Status is the export-request lifecycle state.
type Status string

// Request lifecycle.
const (
	StatusPending  Status = "PENDING"
	StatusExported Status = "EXPORTED"
)

var (
	// ErrNotFound reports an unknown (tenant, id) pair.
	ErrNotFound = errors.New("tbexport: export request not found")
	// ErrDualControl reports approver == requester: the export requires
	// two DISTINCT staff identities (mapped to 422 DUAL_CONTROL_VIOLATION
	// at the route layer).
	ErrDualControl = errors.New("tbexport: approver must be a distinct staff identity from the requester (dual control)")
	// ErrNotPending reports an approve/complete attempt on an already
	// EXPORTED request (409 at the route layer).
	ErrNotPending = errors.New("tbexport: export request is not PENDING")
	// ErrReasonRequired rejects an empty reason — the export must state
	// why the evidence is being produced (audit requirement).
	ErrReasonRequired = errors.New("tbexport: reason required")
	// ErrIdentityRequired rejects blank requester/approver identities.
	ErrIdentityRequired = errors.New("tbexport: staff identity required")
)

// FileEntry is one bundle artifact with its integrity digest. BlobKey
// records the object-storage key the artifact was uploaded to
// (Wave 28: tb-exports/{tenant}/{requestID}/ in internal/blobstore);
// it is empty only when no blob store was wired (dev/test seam — the
// member-svc boot wiring is fail-closed, so production always has one).
type FileEntry struct {
	Name    string `json:"name"`
	SHA256  string `json:"sha256"`
	Bytes   int64  `json:"bytes"`
	BlobKey string `json:"blob_key,omitempty"`
}

// Bundle is the produced export: the artifact set plus the sha256 of the
// canonical manifest (the single digest the audit chain pins).
// BlobPrefix is the common object-storage key prefix of the uploaded
// artifacts (empty when no blob store was wired).
type Bundle struct {
	Dir            string      `json:"dir"`
	Files          []FileEntry `json:"files"`
	ManifestSHA256 string      `json:"manifest_sha256"`
	ProducedAt     time.Time   `json:"produced_at"`
	BlobPrefix     string      `json:"blob_prefix,omitempty"`
}

// Request is one dual-controlled evidence export.
type Request struct {
	ID          string     `json:"id"`
	TenantID    string     `json:"tenant_id"`
	Reason      string     `json:"reason"`
	Status      Status     `json:"status"`
	RequestedBy string     `json:"requested_by"`
	RequestedAt time.Time  `json:"requested_at"`
	ApprovedBy  string     `json:"approved_by,omitempty"`
	ApprovedAt  *time.Time `json:"approved_at,omitempty"`
	Bundle      *Bundle    `json:"bundle,omitempty"`
}

// Engine holds export requests (per tenant), durable via the snapshot
// framework.
type Engine struct {
	mu   sync.Mutex
	reqs map[string]*Request // tenant|id
	seq  int
	sink persist.Sink
}

// NewEngine returns an empty engine (in-memory until AttachSink).
func NewEngine() *Engine { return &Engine{reqs: map[string]*Request{}} }

func key(tenant, id string) string { return tenant + "|" + id }

// Request creates a PENDING export request for the tenant. Reason is
// mandatory (audited intent); the requester identity comes from verified
// claims at the route layer.
func (e *Engine) Request(tenant, actor, reason string, at time.Time) (Request, error) {
	if actor == "" {
		return Request{}, ErrIdentityRequired
	}
	if reason == "" {
		return Request{}, ErrReasonRequired
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seq++
	r := &Request{
		ID: fmt.Sprintf("tbx-%06d", e.seq), TenantID: tenant,
		Reason: reason, Status: StatusPending,
		RequestedBy: actor, RequestedAt: at,
	}
	e.reqs[key(tenant, r.ID)] = r
	persist.Save(e.sink, kindRequest, tenant, r.ID, r)
	return *r, nil
}

// Check validates that id is an approvable PENDING request for the
// tenant and that approver satisfies dual control — WITHOUT mutating
// anything. The route layer calls Check, builds the bundle, then commits
// via Approve (which re-validates under lock, so a concurrent second
// approval can never double-export).
func (e *Engine) Check(tenant, id, approver string) (Request, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return checkLocked(e.reqs, tenant, id, approver)
}

func checkLocked(reqs map[string]*Request, tenant, id, approver string) (Request, error) {
	r, ok := reqs[key(tenant, id)]
	if !ok {
		return Request{}, ErrNotFound
	}
	if r.Status != StatusPending {
		return Request{}, ErrNotPending
	}
	if approver == "" {
		return Request{}, ErrIdentityRequired
	}
	if approver == r.RequestedBy {
		return Request{}, ErrDualControl
	}
	return *r, nil
}

// Approve commits the export: re-validates dual control and the PENDING
// state under lock, records the approver and the produced bundle, and
// transitions the request to EXPORTED. The bundle is produced by the
// route layer BEFORE this call; a nil bundle is rejected (an approval
// without artifacts is not an export).
func (e *Engine) Approve(tenant, id, approver string, bundle *Bundle, at time.Time) (Request, error) {
	if bundle == nil || len(bundle.Files) == 0 || bundle.ManifestSHA256 == "" {
		return Request{}, errors.New("tbexport: bundle required for approval")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := checkLocked(e.reqs, tenant, id, approver); err != nil {
		return Request{}, err
	}
	r := e.reqs[key(tenant, id)]
	r.Status = StatusExported
	r.ApprovedBy = approver
	r.ApprovedAt = &at
	r.Bundle = bundle
	persist.Save(e.sink, kindRequest, tenant, r.ID, r)
	return *r, nil
}

// Get fetches one request.
func (e *Engine) Get(tenant, id string) (Request, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.reqs[key(tenant, id)]
	if !ok {
		return Request{}, false
	}
	return *r, true
}

// List returns the tenant's requests ordered by id.
func (e *Engine) List(tenant string) []Request {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Request
	for _, r := range e.reqs {
		if r.TenantID == tenant {
			out = append(out, *r)
		}
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1].ID > out[j].ID; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}
