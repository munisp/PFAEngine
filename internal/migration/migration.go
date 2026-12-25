// Package migration implements the Wave 13 (Track E) M&A book-migration
// suite: staff-run batches that import a block of RSAs from an acquired
// book (PenCom recapitalization, deadline 30 Jun 2027, is driving PFA
// consolidation), the dual-running mapping from source-system reference
// to platform member/RSA, and dual-controlled RSA duplicate merges.
//
// The suite reuses the Wave-10 legacy ingestion idempotency philosophy
// (internal/legacy: tenant|source_ref anchor, all-or-nothing validation)
// but is deliberately a distinct package with its own durable tables
// (db/migrations/0030_migration.sql): the legacy ingester feeds the
// consolidated-view READ model, while this suite drives the actual book
// cutover and reconciliation.
//
// MERGE DESIGN — Wave 14 (Track A) closed the mapping-level follow-up:
// executing an APPROVED merge now drives the REAL merge, not just the
// decision record. ExecuteMerge orchestrates two injected seams in a
// strict order:
//
//  1. LedgerMover.MoveBalance posts the duplicate->primary balance move
//     FIRST (money safe) under the deterministic, idempotent reference
//     RSAMERGE:{tenant}:{id}. A retry after a crash never double-posts:
//     the ledger journal is the idempotency store for the reference.
//  2. MemberMerger.MergeRSA then retires the duplicate RSA inside the
//     member engine (same-person guard, association moves, terminal
//     MERGED status — see internal/member merge.go).
//
// EXECUTED therefore means "engine merge done AND ledger move posted"
// (the deeper terminal state, stamped with LedgerRef). Fail-closed: an
// unwired seam pair makes execute return ErrMergeEngineUnwired and the
// merge stays APPROVED — never a half-state. A seam failure likewise
// leaves the merge APPROVED and safely re-executable (ledger-first
// ordering + idempotent reference + idempotent member merge). Executing
// an already-EXECUTED merge replays the recorded record/instruction.
package migration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotFound = errors.New("migration: not found")
	ErrBadState = errors.New("migration: invalid state for this operation")
	// ErrDualControl enforces maker-checker on batch apply and merge
	// approve: the second actor must differ from the first.
	ErrDualControl = errors.New("migration: dual control violation — the second actor must differ from the first")
	// ErrActiveMergeExists mirrors the rsa_merge_active_duplicate partial
	// unique index: one active merge per duplicate RSA per tenant.
	ErrActiveMergeExists = errors.New("migration: an active merge already exists for the duplicate RSA")
	// ErrMergeEngineUnwired rejects ExecuteMerge when the Wave-14
	// execution seams (MemberMerger + LedgerMover) were never wired
	// (SetExecutionSeams). Fail-closed: the merge stays APPROVED.
	ErrMergeEngineUnwired = errors.New("migration: merge execution seams unwired (member engine + ledger)")
)

// MemberMerger is the Wave-14 seam into the member engine
// (member.Registry.MergeRSA): it retires the duplicate RSA of the SAME
// contributor into the primary — association moves, terminal MERGED
// status. Implementations must be idempotent (re-merging an
// already-merged duplicate is a no-op success) so a retried execution
// never half-applies.
type MemberMerger interface {
	MergeRSA(tenant, primary, duplicate string) error
}

// LedgerMover is the Wave-14 seam into the ledger: it moves the full
// duplicate-RSA balance to the primary RSA's account (Dr duplicate /
// Cr primary) under the deterministic reference ref
// (RSAMERGE:{tenant}:{mergeID}). Implementations must be idempotent on
// ref — a replayed call returns the already-posted reference without
// double posting. Account naming, balance reading and account opening
// live behind this seam (the service adapter knows the chart of
// accounts); this package only orchestrates the ordering.
type LedgerMover interface {
	MoveBalance(tenant, primary, duplicate, ref string) (postedRef string, err error)
}

// Batch lifecycle states (CHECK-constrained in 0030).
type BatchStatus string

const (
	BatchOpen       BatchStatus = "OPEN"
	BatchValidating BatchStatus = "VALIDATING"
	BatchApplied    BatchStatus = "APPLIED"
	BatchClosed     BatchStatus = "CLOSED"
)

// Row lifecycle states.
type RowStatus string

const (
	RowPending RowStatus = "PENDING"
	RowApplied RowStatus = "APPLIED"
	RowSkipped RowStatus = "SKIPPED"
	RowErr     RowStatus = "ERROR"
)

// Merge lifecycle states.
type MergeStatus string

const (
	MergeProposed MergeStatus = "PROPOSED"
	MergeApproved MergeStatus = "APPROVED"
	MergeExecuted MergeStatus = "EXECUTED"
	MergeRejected MergeStatus = "REJECTED"
)

// Batch is one book-migration batch (migration_batch).
type Batch struct {
	TenantID     string      `json:"tenant_id"`
	ID           string      `json:"id"`
	SourceSystem string      `json:"source_system"`
	Label        string      `json:"label,omitempty"`
	Status       BatchStatus `json:"status"`
	RowsTotal    int         `json:"rows_total"`
	RowsApplied  int         `json:"rows_applied"`
	CreatedBy    string      `json:"created_by"`
	CreatedAt    time.Time   `json:"created_at"`
	AppliedBy    string      `json:"applied_by,omitempty"`
	AppliedAt    *time.Time  `json:"applied_at,omitempty"`
	Notes        string      `json:"notes,omitempty"`
}

// MapRow is one imported source-system reference inside a batch
// (migration_map). RSAPIN is empty until the platform RSA PIN is
// assigned (nullable column).
type MapRow struct {
	TenantID  string     `json:"tenant_id"`
	BatchID   string     `json:"batch_id"`
	SourceRef string     `json:"source_ref"`
	MemberID  string     `json:"member_id"`
	RSAPIN    string     `json:"rsa_pin,omitempty"`
	Status    RowStatus  `json:"row_status"`
	Error     string     `json:"error,omitempty"`
	AppliedAt *time.Time `json:"applied_at,omitempty"`
}

// Validate checks one row's fields without touching state (mirrors the
// Wave-10 legacy ingestion validation philosophy).
func (r MapRow) Validate() error {
	if strings.TrimSpace(r.SourceRef) == "" {
		return errors.New("source_ref is required")
	}
	if strings.TrimSpace(r.MemberID) == "" {
		return errors.New("member_id is required")
	}
	return nil
}

// RowError pinpoints one rejected row in a bulk add (1-based position in
// the submitted slice).
type RowError struct {
	Row       int    `json:"row"`
	SourceRef string `json:"source_ref,omitempty"`
	Err       string `json:"error"`
}

// Merge is the authoritative, dual-controlled RSA duplicate-merge
// decision record (rsa_merge). Wave 14: ExecuteMerge drives the real
// merge through the injected seams (ledger move first, then the
// member-engine merge) and stamps EXECUTED only when both completed —
// LedgerRef is the idempotent ledger reference of the posted move.
type Merge struct {
	TenantID     string      `json:"tenant_id"`
	ID           string      `json:"id"`
	PrimaryRSA   string      `json:"primary_rsa"`
	DuplicateRSA string      `json:"duplicate_rsa"`
	Status       MergeStatus `json:"status"`
	ProposedBy   string      `json:"proposed_by"`
	ProposedAt   time.Time   `json:"proposed_at"`
	ApprovedBy   string      `json:"approved_by,omitempty"`
	ApprovedAt   *time.Time  `json:"approved_at,omitempty"`
	ExecutedAt   *time.Time  `json:"executed_at,omitempty"`
	LedgerRef    string      `json:"ledger_ref,omitempty"`
}

// LedgerInstruction is the posting instruction an executed merge emits.
// Wave 14: the execute path posts the move synchronously through the
// LedgerMover seam BEFORE stamping EXECUTED, so the instruction is a
// durable record of a posting that already happened (its Ref is the
// ledger idempotency key), retained for reconciliation and any batch
// re-derivation.
type LedgerInstruction struct {
	Ref          string    `json:"ref"` // RSAMERGE:{tenant}:{id} — deterministic idempotency key
	TenantID     string    `json:"tenant_id"`
	MergeID      string    `json:"merge_id"`
	PrimaryRSA   string    `json:"primary_rsa"`
	DuplicateRSA string    `json:"duplicate_rsa"`
	Memo         string    `json:"memo"`
	IssuedAt     time.Time `json:"issued_at"`
}

// AddRowsResult summarizes one bulk row add: rows newly staged, rows
// skipped as idempotent replays (same source_ref already staged), and —
// for a rejected submission — the per-row errors (all-or-nothing:
// Rejected non-empty means NOTHING was staged).
type AddRowsResult struct {
	Added      int        `json:"added"`
	Duplicates int        `json:"duplicates"`
	Rejected   []RowError `json:"rejected,omitempty"`
}

// ApplyResult summarizes one batch apply.
type ApplyResult struct {
	Applied int        `json:"applied"`
	Skipped int        `json:"skipped"` // rows previously staged then superseded (status SKIPPED)
	Errors  []RowError `json:"errors,omitempty"`
}

// Engine is the in-memory core of the migration suite with best-effort
// write-through persistence (AttachRepo / Restore). Safe for concurrent
// use.
type Engine struct {
	mu           sync.Mutex
	batches      map[string]map[string]*Batch             // tenant -> id -> batch
	rows         map[string]map[string]map[string]*MapRow // tenant -> batch -> source_ref -> row
	merges       map[string]map[string]*Merge             // tenant -> id -> merge
	instructions []LedgerInstruction
	batchSeq     map[string]int
	mergeSeq     map[string]int
	restored     map[string]bool
	repo         Repo
	// Wave 14 (Track A): merge execution seams. nil = unwired;
	// ExecuteMerge then fails closed with ErrMergeEngineUnwired.
	memberMerger MemberMerger
	ledgerMover  LedgerMover
}

// NewEngine returns an empty migration engine (in-memory until
// AttachRepo/SetRepo wires the durable write-through).
func NewEngine() *Engine {
	return &Engine{
		batches:  map[string]map[string]*Batch{},
		rows:     map[string]map[string]map[string]*MapRow{},
		merges:   map[string]map[string]*Merge{},
		batchSeq: map[string]int{},
		mergeSeq: map[string]int{},
		restored: map[string]bool{},
	}
}

// SetExecutionSeams wires the Wave-14 merge execution seams (member
// engine + ledger mover). Either may be nil to detach; ExecuteMerge
// fails closed with ErrMergeEngineUnwired until BOTH are wired.
func (e *Engine) SetExecutionSeams(mm MemberMerger, lm LedgerMover) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.memberMerger = mm
	e.ledgerMover = lm
}

// CreateBatch opens a book-migration batch for a source system
// (e.g. "TRUSTFUND-LEGACY"). Ids are engine-assigned per tenant (mig-N).
func (e *Engine) CreateBatch(tenant, sourceSystem, label, createdBy, notes string) (*Batch, error) {
	if strings.TrimSpace(sourceSystem) == "" {
		return nil, errors.New("migration: source_system is required")
	}
	if strings.TrimSpace(createdBy) == "" {
		return nil, errors.New("migration: created_by is required")
	}
	e.mu.Lock()
	e.batchSeq[tenant]++
	b := &Batch{
		TenantID: tenant, ID: fmt.Sprintf("mig-%d", e.batchSeq[tenant]),
		SourceSystem: strings.TrimSpace(sourceSystem), Label: strings.TrimSpace(label),
		Status: BatchOpen, CreatedBy: strings.TrimSpace(createdBy),
		CreatedAt: time.Now().UTC(), Notes: strings.TrimSpace(notes),
	}
	if e.batches[tenant] == nil {
		e.batches[tenant] = map[string]*Batch{}
	}
	e.batches[tenant][b.ID] = b
	snap := *b
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveBatch(context.Background(), snap) })
	return b, nil
}

// GetBatch returns one batch by id.
func (e *Engine) GetBatch(tenant, id string) (*Batch, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	b, ok := e.batches[tenant][id]
	if !ok {
		return nil, false
	}
	cp := *b
	return &cp, true
}

// ListBatches returns the tenant's batches in id order.
func (e *Engine) ListBatches(tenant string) []Batch {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Batch, 0, len(e.batches[tenant]))
	for _, b := range e.batches[tenant] {
		out = append(out, *b)
	}
	sortBatches(out)
	return out
}

// AddRows stages a bulk block of source-system references against an
// OPEN batch. All-or-nothing validation: any invalid row rejects the
// whole submission (Rejected non-empty, nothing staged). A replayed
// source_ref (already staged in the batch, any status) is an idempotent
// duplicate — skipped, never re-staged.
func (e *Engine) AddRows(tenant, batchID string, rows []MapRow) (AddRowsResult, error) {
	var res AddRowsResult
	if len(rows) == 0 {
		return res, errors.New("migration: rows is required (non-empty submission)")
	}
	for i, r := range rows {
		if err := r.Validate(); err != nil {
			res.Rejected = append(res.Rejected, RowError{Row: i + 1, SourceRef: r.SourceRef, Err: err.Error()})
		}
	}
	if len(res.Rejected) > 0 {
		return res, nil
	}
	e.mu.Lock()
	b, ok := e.batches[tenant][batchID]
	if !ok {
		e.mu.Unlock()
		return res, ErrNotFound
	}
	if b.Status != BatchOpen {
		e.mu.Unlock()
		return res, fmt.Errorf("%w: batch %s is %s", ErrBadState, batchID, b.Status)
	}
	if e.rows[tenant] == nil {
		e.rows[tenant] = map[string]map[string]*MapRow{}
	}
	if e.rows[tenant][batchID] == nil {
		e.rows[tenant][batchID] = map[string]*MapRow{}
	}
	staged := e.rows[tenant][batchID]
	seen := map[string]bool{}
	var saved []*MapRow
	for _, r := range rows {
		ref := strings.TrimSpace(r.SourceRef)
		if seen[ref] {
			res.Rejected = append(res.Rejected, RowError{SourceRef: ref, Err: "duplicate source_ref within submission"})
			continue
		}
		seen[ref] = true
		if _, dup := staged[ref]; dup {
			res.Duplicates++
			continue
		}
		row := &MapRow{
			TenantID: tenant, BatchID: batchID, SourceRef: ref,
			MemberID: strings.TrimSpace(r.MemberID), RSAPIN: strings.TrimSpace(r.RSAPIN),
			Status: RowPending,
		}
		staged[ref] = row
		b.RowsTotal++
		saved = append(saved, row)
		res.Added++
	}
	// A submission carrying in-submission duplicate refs is rejected
	// all-or-nothing (rows staged above are rolled back).
	if len(res.Rejected) > 0 {
		for _, row := range saved {
			delete(staged, row.SourceRef)
			b.RowsTotal--
		}
		res.Added = 0
		res.Duplicates = 0
		e.mu.Unlock()
		return res, nil
	}
	batchSnap := *b
	rowSnaps := make([]MapRow, 0, len(saved))
	for _, row := range saved {
		rowSnaps = append(rowSnaps, *row)
	}
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error {
		for _, rs := range rowSnaps {
			if err := r.SaveRow(context.Background(), rs); err != nil {
				return err
			}
		}
		return r.SaveBatch(context.Background(), batchSnap)
	})
	return res, nil
}

// ListRows returns a batch's rows ordered by source_ref.
func (e *Engine) ListRows(tenant, batchID string) ([]MapRow, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.batches[tenant][batchID]; !ok {
		return nil, ErrNotFound
	}
	staged := e.rows[tenant][batchID]
	out := make([]MapRow, 0, len(staged))
	for _, r := range staged {
		out = append(out, *r)
	}
	sortRows(out)
	return out, nil
}

// ApplyBatch applies an OPEN batch: every staged row is validated once
// more (defence in depth — rows staged before a rule change still must
// pass) and flipped to APPLIED with the applied_at stamp; the batch is
// stamped APPLIED with the applier identity. Dual control: the applier
// must differ from the batch creator (ErrDualControl). If any row fails
// validation the batch is left OPEN, the offending rows are marked
// ERROR with the reason, and the apply reports them (nothing else is
// applied — the batch can be fixed by re-staging corrected rows in a
// new batch, matching the Wave-10 fix-and-replay philosophy).
func (e *Engine) ApplyBatch(tenant, batchID, applier string) (ApplyResult, error) {
	var res ApplyResult
	if strings.TrimSpace(applier) == "" {
		return res, errors.New("migration: applier is required")
	}
	e.mu.Lock()
	b, ok := e.batches[tenant][batchID]
	if !ok {
		e.mu.Unlock()
		return res, ErrNotFound
	}
	if b.Status != BatchOpen {
		e.mu.Unlock()
		return res, fmt.Errorf("%w: batch %s is %s", ErrBadState, batchID, b.Status)
	}
	if applier == b.CreatedBy {
		e.mu.Unlock()
		return res, ErrDualControl
	}
	staged := e.rows[tenant][batchID]
	now := time.Now().UTC()
	var errRows []*MapRow
	for _, r := range staged {
		if r.Status == RowApplied {
			res.Skipped++
			continue
		}
		if err := r.Validate(); err != nil {
			r.Status = RowErr
			r.Error = err.Error()
			errRows = append(errRows, r)
			res.Errors = append(res.Errors, RowError{SourceRef: r.SourceRef, Err: err.Error()})
		}
	}
	if len(res.Errors) > 0 {
		rowSnaps := make([]MapRow, 0, len(errRows))
		for _, r := range errRows {
			rowSnaps = append(rowSnaps, *r)
		}
		e.mu.Unlock()
		e.writeThrough(func(r Repo) error {
			for _, rs := range rowSnaps {
				if err := r.SaveRow(context.Background(), rs); err != nil {
					return err
				}
			}
			return nil
		})
		return res, fmt.Errorf("%w: %d row(s) failed validation — batch left OPEN", ErrBadState, len(res.Errors))
	}
	for _, r := range staged {
		if r.Status == RowApplied {
			continue
		}
		r.Status = RowApplied
		r.AppliedAt = &now
		res.Applied++
	}
	b.Status = BatchApplied
	b.RowsApplied = res.Applied
	b.AppliedBy = applier
	b.AppliedAt = &now
	batchSnap := *b
	rowSnaps := make([]MapRow, 0, len(staged))
	for _, r := range staged {
		rowSnaps = append(rowSnaps, *r)
	}
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error {
		for _, rs := range rowSnaps {
			if err := r.SaveRow(context.Background(), rs); err != nil {
				return err
			}
		}
		return r.SaveBatch(context.Background(), batchSnap)
	})
	return res, nil
}

// MappingLookup resolves a source-system reference to the platform
// member/RSA across the tenant's APPLIED mappings (dual-running
// reconciliation: both systems resolve the same ref during the
// transition). Rows not yet applied are not visible here.
func (e *Engine) MappingLookup(tenant, sourceRef string) (MapRow, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ref := strings.TrimSpace(sourceRef)
	var best *MapRow
	for _, staged := range e.rows[tenant] {
		if r, ok := staged[ref]; ok && r.Status == RowApplied {
			if best == nil || (r.AppliedAt != nil && best.AppliedAt != nil && r.AppliedAt.After(*best.AppliedAt)) {
				best = r
			}
		}
	}
	if best == nil {
		return MapRow{}, false
	}
	return *best, true
}

// ProposeMerge opens a dual-controlled merge decision for a duplicate
// RSA pair. At most one ACTIVE merge (PROPOSED/APPROVED) per duplicate
// RSA per tenant — the DB enforces it with the rsa_merge_active_duplicate
// partial unique index; the engine checks it here first.
func (e *Engine) ProposeMerge(tenant, primaryRSA, duplicateRSA, proposer string) (*Merge, error) {
	primaryRSA, duplicateRSA = strings.TrimSpace(primaryRSA), strings.TrimSpace(duplicateRSA)
	if primaryRSA == "" || duplicateRSA == "" {
		return nil, errors.New("migration: primary_rsa and duplicate_rsa are required")
	}
	if primaryRSA == duplicateRSA {
		return nil, errors.New("migration: primary_rsa and duplicate_rsa must differ")
	}
	if strings.TrimSpace(proposer) == "" {
		return nil, errors.New("migration: proposed_by is required")
	}
	e.mu.Lock()
	for _, m := range e.merges[tenant] {
		if m.DuplicateRSA == duplicateRSA && (m.Status == MergeProposed || m.Status == MergeApproved) {
			e.mu.Unlock()
			return nil, fmt.Errorf("%w: %s (merge %s)", ErrActiveMergeExists, duplicateRSA, m.ID)
		}
	}
	e.mergeSeq[tenant]++
	m := &Merge{
		TenantID: tenant, ID: fmt.Sprintf("mrg-%d", e.mergeSeq[tenant]),
		PrimaryRSA: primaryRSA, DuplicateRSA: duplicateRSA,
		Status: MergeProposed, ProposedBy: strings.TrimSpace(proposer),
		ProposedAt: time.Now().UTC(),
	}
	if e.merges[tenant] == nil {
		e.merges[tenant] = map[string]*Merge{}
	}
	e.merges[tenant][m.ID] = m
	snap := *m
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveMerge(context.Background(), snap) })
	return m, nil
}

// ApproveMerge approves a PROPOSED merge. Dual control: the approver
// must differ from the proposer (ErrDualControl).
func (e *Engine) ApproveMerge(tenant, id, approver string) (*Merge, error) {
	return e.decideMerge(tenant, id, approver, true)
}

// RejectMerge rejects a PROPOSED or APPROVED merge. The rejector must
// differ from the proposer — a proposer withdraws by having a peer
// reject; the decision record is always dual-controlled.
func (e *Engine) RejectMerge(tenant, id, rejector string) (*Merge, error) {
	return e.decideMerge(tenant, id, rejector, false)
}

func (e *Engine) decideMerge(tenant, id, actor string, approve bool) (*Merge, error) {
	if strings.TrimSpace(actor) == "" {
		return nil, errors.New("migration: actor is required")
	}
	e.mu.Lock()
	m, ok := e.merges[tenant][id]
	if !ok {
		e.mu.Unlock()
		return nil, ErrNotFound
	}
	if approve && m.Status != MergeProposed {
		e.mu.Unlock()
		return nil, fmt.Errorf("%w: merge %s is %s", ErrBadState, id, m.Status)
	}
	if !approve && m.Status != MergeProposed && m.Status != MergeApproved {
		e.mu.Unlock()
		return nil, fmt.Errorf("%w: merge %s is %s", ErrBadState, id, m.Status)
	}
	if actor == m.ProposedBy {
		e.mu.Unlock()
		return nil, ErrDualControl
	}
	now := time.Now().UTC()
	if approve {
		m.Status = MergeApproved
		m.ApprovedBy = actor
		m.ApprovedAt = &now
	} else {
		m.Status = MergeRejected
	}
	snap := *m
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveMerge(context.Background(), snap) })
	cp := snap
	return &cp, nil
}

// ExecuteMerge executes an APPROVED merge — Wave 14: for real, through
// the injected seams, in ledger-first order (see the package doc):
//
//  1. LedgerMover.MoveBalance posts the duplicate->primary balance move
//     under the deterministic, idempotent reference
//     RSAMERGE:{tenant}:{id} (money safe first);
//  2. MemberMerger.MergeRSA retires the duplicate RSA in the member
//     engine;
//  3. only then is the decision stamped EXECUTED with LedgerRef and the
//     instruction recorded.
//
// Fail-closed: unwired seams return ErrMergeEngineUnwired and any seam
// failure returns its error — in both cases the merge stays APPROVED
// (never a half-state) and is safely re-executable: the ledger
// reference is idempotent (no double posting) and the member merge is
// an idempotent replay. Executing an already-EXECUTED merge returns the
// recorded record/instruction unchanged (idempotent replay, no seam
// calls). Seam calls run OUTSIDE the engine lock; the final stamp
// re-checks the state under the lock so a concurrent executor degrades
// to the same idempotent replay.
func (e *Engine) ExecuteMerge(tenant, id string) (*Merge, LedgerInstruction, error) {
	ref := "RSAMERGE:" + tenant + ":" + id
	replay := func() (*Merge, LedgerInstruction, bool) {
		for _, ins := range e.instructions {
			if ins.Ref == ref {
				m := e.merges[tenant][id]
				snap := *m
				return &snap, ins, true
			}
		}
		return nil, LedgerInstruction{}, false
	}
	e.mu.Lock()
	m, ok := e.merges[tenant][id]
	if !ok {
		e.mu.Unlock()
		return nil, LedgerInstruction{}, ErrNotFound
	}
	if m.Status == MergeExecuted && m.LedgerRef == ref {
		// Idempotent replay: read back the recorded instruction.
		if mm, ins, yes := replay(); yes {
			e.mu.Unlock()
			return mm, ins, nil
		}
	}
	if m.Status != MergeApproved {
		e.mu.Unlock()
		return nil, LedgerInstruction{}, fmt.Errorf("%w: merge %s is %s (want APPROVED)", ErrBadState, id, m.Status)
	}
	mm, lm := e.memberMerger, e.ledgerMover
	primary, duplicate := m.PrimaryRSA, m.DuplicateRSA
	e.mu.Unlock()
	if mm == nil || lm == nil {
		return nil, LedgerInstruction{}, ErrMergeEngineUnwired
	}
	// (1) Ledger first — money safe. Idempotent on ref: a retried
	// execution after a crash never double-posts.
	if _, err := lm.MoveBalance(tenant, primary, duplicate, ref); err != nil {
		return nil, LedgerInstruction{}, fmt.Errorf("migration: merge %s ledger move: %w", id, err)
	}
	// (2) Member-engine merge (idempotent replay on an already-merged
	// duplicate). A failure here leaves the merge APPROVED; re-executing
	// replays the ledger reference above without double posting.
	if err := mm.MergeRSA(tenant, primary, duplicate); err != nil {
		return nil, LedgerInstruction{}, fmt.Errorf("migration: merge %s member engine: %w", id, err)
	}
	// (3) Stamp the terminal EXECUTED state. A concurrent executor that
	// already stamped degrades to the idempotent replay.
	e.mu.Lock()
	m = e.merges[tenant][id]
	if m == nil {
		e.mu.Unlock()
		return nil, LedgerInstruction{}, ErrNotFound
	}
	if m.Status == MergeExecuted && m.LedgerRef == ref {
		if mm2, ins, yes := replay(); yes {
			e.mu.Unlock()
			return mm2, ins, nil
		}
	}
	if m.Status != MergeApproved {
		e.mu.Unlock()
		return nil, LedgerInstruction{}, fmt.Errorf("%w: merge %s is %s (want APPROVED)", ErrBadState, id, m.Status)
	}
	now := time.Now().UTC()
	m.Status = MergeExecuted
	m.ExecutedAt = &now
	m.LedgerRef = ref
	ins := LedgerInstruction{
		Ref: ref, TenantID: tenant, MergeID: id,
		PrimaryRSA: m.PrimaryRSA, DuplicateRSA: m.DuplicateRSA,
		Memo:     "RSA merge " + id + ": moved balance from duplicate RSA " + m.DuplicateRSA + " to primary RSA " + m.PrimaryRSA + " and merged the member-engine RSAs (dual-controlled decision record)",
		IssuedAt: now,
	}
	e.instructions = append(e.instructions, ins)
	snap := *m
	e.mu.Unlock()
	e.writeThrough(func(r Repo) error { return r.SaveMerge(context.Background(), snap) })
	cp := snap
	return &cp, ins, nil
}

// GetMerge returns one merge decision by id.
func (e *Engine) GetMerge(tenant, id string) (*Merge, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m, ok := e.merges[tenant][id]
	if !ok {
		return nil, false
	}
	cp := *m
	return &cp, true
}

// ListMerges returns the tenant's merge decisions in id order.
func (e *Engine) ListMerges(tenant string) []Merge {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Merge, 0, len(e.merges[tenant]))
	for _, m := range e.merges[tenant] {
		out = append(out, *m)
	}
	sortMerges(out)
	return out
}

// ListInstructions returns the ledger posting instructions emitted by
// executed merges (job-layer intake).
func (e *Engine) ListInstructions(tenant string) []LedgerInstruction {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []LedgerInstruction
	for _, ins := range e.instructions {
		if ins.TenantID == tenant {
			out = append(out, ins)
		}
	}
	return out
}
