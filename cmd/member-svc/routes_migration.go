package main

// # --- Wave 13 Track E: migration + benefits SLA ---
//
// routes_migration.go — Wave 13 (Track E): staff routes for the M&A
// book-migration suite (C2; PenCom recapitalization driving PFA
// consolidation) and the 48-hour benefits-SLA report (C4).
//
// Migration suite (internal/migration, db/migrations/0030_migration.sql):
//
//	POST /api/v1/migration/batches                — open a book-migration
//	        batch {source_system, label?, notes?} (creator = the staff
//	        actor; dual control: someone ELSE must apply it).
//	GET  /api/v1/migration/batches                — list the tenant's
//	        batches.
//	GET  /api/v1/migration/batches/{id}           — batch + staged rows.
//	POST /api/v1/migration/batches/{id}/rows      — stage a bulk block of
//	        {source_ref, member_id, rsa_pin?}; all-or-nothing validation
//	        (any invalid row → 422, NOTHING staged), idempotent replay of
//	        a source_ref counts as a duplicate, never a re-stage.
//	POST /api/v1/migration/batches/{id}/apply     — apply the batch
//	        (dual control: applier != creator → 403 otherwise); every
//	        staged row flips to APPLIED with the timestamp and the batch
//	        closes APPLIED.
//	GET  /api/v1/migration/map?source_ref=        — dual-running lookup:
//	        resolve a source-system ref to the platform member/RSA
//	        (APPLIED mappings only) so both systems reconcile during the
//	        transition.
//	POST /api/v1/migration/merges                 — propose an RSA
//	        duplicate merge {primary_rsa, duplicate_rsa}; one ACTIVE
//	        merge per duplicate RSA (409 otherwise).
//	GET  /api/v1/migration/merges                 — list merge decisions.
//	POST /api/v1/migration/merges/{id}/approve    — dual-controlled
//	        approve (approver != proposer → 403 otherwise).
//	POST /api/v1/migration/merges/{id}/reject     — dual-controlled
//	        reject.
//	POST /api/v1/migration/merges/{id}/execute    — Wave 14 (Track A):
//	        execute the merge FOR REAL through the wired seams, in
//	        ledger-first order: (1) post the duplicate->primary balance
//	        move under the deterministic idempotent ref
//	        RSAMERGE:{tenant}:{id} (Dr member-rsa:{duplicate} /
//	        Cr member-rsa:{primary} for the full duplicate balance),
//	        (2) member.Registry.MergeRSA retires the duplicate
//	        (same-person guard, association moves, terminal MERGED),
//	        (3) stamp EXECUTED. Fail-closed: unwired seams → 503
//	        MERGE_ENGINE_UNWIRED and the merge stays APPROVED; a seam
//	        failure → 422 MERGE_EXECUTION_FAILED, merge stays APPROVED,
//	        retry never double-posts (ref idempotency). Re-executing an
//	        EXECUTED merge replays the recorded record (200).
//
// Benefits SLA (C4):
//
//	GET /api/v1/reports/benefits-sla?period=YYYY-MM — read-computed over
//	        the tenant's benefit-claim snapshots (kind "benefit.claim",
//	        written by cmd/benefit): claims decided in the period, how
//	        many cleared the 48h window (boundary exactly 48h = WITHIN),
//	        pct, avg/p95 hours, breaches, and the decided→paid leg where
//	        paid_at is recorded (internal/benefit/sla.go). Window from
//	        BENEFIT_SLA_HOURS (default 48).
//
// Auth: staff only (requireStaff on the verified claims).

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/benefit"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/member"
	"github.com/munisp/pfaengine/internal/migration"
)

// migEngine returns the migration engine, lazily creating an in-memory
// fallback for tests that build deps without the Wave-13 wiring
// (mirrors dpEngine). The fallback wires the Wave-14 execution seams
// from the same deps (member registry + ledger) so route tests exercise
// the real execute path; a nil member registry or ledger detaches that
// seam and execute fails closed (503 MERGE_ENGINE_UNWIRED).
func (d *deps) migEngine() *migration.Engine {
	if d.mig != nil {
		return d.mig
	}
	d.migMu.Lock()
	defer d.migMu.Unlock()
	if d.migFallback == nil {
		d.migFallback = migration.NewEngine()
		if d.migRepo != nil {
			d.migFallback.AttachRepo(d.migRepo)
		}
		d.migFallback.SetExecutionSeams(d.migMemberMerger(), d.migLedgerMover())
	}
	return d.migFallback
}

// migMemberMerger is the Wave-14 MemberMerger seam: the member registry
// satisfies migration.MemberMerger directly (MergeRSA). Nil-safe: a nil
// registry detaches the seam (execute fails closed).
func (d *deps) migMemberMerger() migration.MemberMerger {
	if d.members == nil {
		return nil
	}
	return d.members
}

// migLedgerMover is the Wave-14 LedgerMover seam (nil-safe like
// migMemberMerger).
func (d *deps) migLedgerMover() migration.LedgerMover {
	if d.ledger == nil {
		return nil
	}
	return rsaMergeLedgerMover{d: d}
}

// rsaMergeLedgerMover posts the Wave-14 RSA-merge balance move to the
// WORM ledger: Dr member-rsa:{duplicate} / Cr member-rsa:{primary} for
// the full duplicate balance under the deterministic ref
// RSAMERGE:{tenant}:{mergeID}. The ledger journal is the idempotency
// store — a replayed ref returns without re-posting (never a double
// move). Accounts are pre-opened idempotently (ErrAccountExist ignored)
// so migrated books whose ledger accounts were never opened still move.
// A zero/negative duplicate balance posts nothing (the ref still
// becomes the merge's durable ledger_ref).
type rsaMergeLedgerMover struct{ d *deps }

func (m rsaMergeLedgerMover) MoveBalance(tenant, primary, duplicate, ref string) (string, error) {
	l := m.d.ledger
	if l == nil {
		return "", errors.New("member-svc: ledger unavailable for RSA merge move")
	}
	// Wave 16 Track B: ref-scan idempotency and balance reads stay on the
	// concrete engine (the shadow in dual mode); the money move itself
	// routes through the active backend (fail-closed primary-first).
	backend := m.d.moneyLedger()
	if ledgerReferences(l, "RSAMERGE:")[ref] {
		return ref, nil // idempotent replay — never double-post
	}
	from, to := rsaAccount(duplicate), rsaAccount(primary)
	for _, a := range []ledger.Account{
		{ID: from, TenantID: tenant, Name: "RSA " + duplicate + " (merge duplicate)", Type: ledger.Liability, Currency: "NGN"},
		{ID: to, TenantID: tenant, Name: "RSA " + primary, Type: ledger.Liability, Currency: "NGN"},
	} {
		if err := backend.OpenAccount(a); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
			return "", fmt.Errorf("open %s: %w", a.ID, err)
		}
	}
	bal := l.Balance(from)
	if bal <= 0 {
		return ref, nil // zero-balance duplicate: nothing to move
	}
	if _, err := backend.Post(tenant,
		"RSA merge: move duplicate "+duplicate+" balance to primary "+primary,
		ref, []ledger.Posting{
			{AccountID: from, Debit: bal},
			{AccountID: to, Credit: bal},
		}); err != nil {
		return "", fmt.Errorf("post %s: %w", ref, err)
	}
	return ref, nil
}

// migError maps migration-suite errors onto the canonical envelope.
func migError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, migration.ErrNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, migration.ErrDualControl):
		httpsrv.WriteError(w, http.StatusForbidden, "DUAL_CONTROL", err)
	case errors.Is(err, migration.ErrActiveMergeExists):
		httpsrv.WriteError(w, http.StatusConflict, "ACTIVE_MERGE_EXISTS", err)
	case errors.Is(err, migration.ErrBadState):
		httpsrv.WriteError(w, http.StatusConflict, "BAD_STATE", err)
	default:
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
	}
}

// migrationCreateBatch handles POST /api/v1/migration/batches (staff).
func (d *deps) migrationCreateBatch(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		SourceSystem string `json:"source_system"`
		Label        string `json:"label"`
		Notes        string `json:"notes"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	b, err := d.migEngine().CreateBatch(httpsrv.TenantOf(r), in.SourceSystem, in.Label, actorOf(r), in.Notes)
	if err != nil {
		migError(w, err)
		return
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{TenantID: b.TenantID, Actor: actorOf(r),
			Action: "migration.batch.created", EntityType: "migration_batch", EntityID: b.ID,
			After: map[string]any{"source_system": b.SourceSystem, "label": b.Label}})
	}
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"batch": b})
}

// migrationListBatches handles GET /api/v1/migration/batches (staff).
func (d *deps) migrationListBatches(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"batches": d.migEngine().ListBatches(httpsrv.TenantOf(r)),
	})
}

// migrationGetBatch handles GET /api/v1/migration/batches/{id} (staff) —
// the batch plus its staged rows.
func (d *deps) migrationGetBatch(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	b, ok := d.migEngine().GetBatch(tenant, r.PathValue("id"))
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("migration batch not found"))
		return
	}
	rows, err := d.migEngine().ListRows(tenant, b.ID)
	if err != nil {
		migError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"batch": b, "rows": rows})
}

// migrationAddRows handles POST /api/v1/migration/batches/{id}/rows
// (staff) — bulk stage with all-or-nothing validation.
func (d *deps) migrationAddRows(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		Rows []migration.MapRow `json:"rows"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	res, err := d.migEngine().AddRows(httpsrv.TenantOf(r), r.PathValue("id"), in.Rows)
	if err != nil {
		migError(w, err)
		return
	}
	if len(res.Rejected) > 0 {
		// All-or-nothing: nothing was staged; fix and replay.
		httpsrv.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":    "ROWS_REJECTED",
			"message":  "submission rejected: no rows were staged",
			"rejected": res.Rejected,
		})
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"added": res.Added, "duplicates": res.Duplicates,
	})
}

// migrationApplyBatch handles POST /api/v1/migration/batches/{id}/apply
// (staff; dual control: the applier must differ from the creator).
func (d *deps) migrationApplyBatch(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	res, err := d.migEngine().ApplyBatch(tenant, r.PathValue("id"), actorOf(r))
	if err != nil {
		migError(w, err)
		return
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{TenantID: tenant, Actor: actorOf(r),
			Action: "migration.batch.applied", EntityType: "migration_batch", EntityID: r.PathValue("id"),
			After: map[string]any{"applied": res.Applied}})
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"applied": res.Applied})
}

// migrationMapLookup handles GET /api/v1/migration/map?source_ref=
// (staff) — the dual-running source→platform reconciliation lookup.
func (d *deps) migrationMapLookup(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	ref := strings.TrimSpace(r.URL.Query().Get("source_ref"))
	if ref == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("source_ref query parameter is required"))
		return
	}
	m, ok := d.migEngine().MappingLookup(httpsrv.TenantOf(r), ref)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("no applied mapping for source_ref"))
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"mapping": m})
}

// migrationProposeMerge handles POST /api/v1/migration/merges (staff).
func (d *deps) migrationProposeMerge(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		PrimaryRSA   string `json:"primary_rsa"`
		DuplicateRSA string `json:"duplicate_rsa"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	m, err := d.migEngine().ProposeMerge(httpsrv.TenantOf(r), in.PrimaryRSA, in.DuplicateRSA, actorOf(r))
	if err != nil {
		migError(w, err)
		return
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{TenantID: m.TenantID, Actor: actorOf(r),
			Action: "migration.merge.proposed", EntityType: "rsa_merge", EntityID: m.ID,
			After: map[string]any{"primary_rsa": m.PrimaryRSA, "duplicate_rsa": m.DuplicateRSA}})
	}
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"merge": m})
}

// migrationListMerges handles GET /api/v1/migration/merges (staff).
func (d *deps) migrationListMerges(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"merges": d.migEngine().ListMerges(httpsrv.TenantOf(r)),
	})
}

// migrationApproveMerge handles POST /api/v1/migration/merges/{id}/approve
// (staff; dual control: approver != proposer).
func (d *deps) migrationApproveMerge(w http.ResponseWriter, r *http.Request) {
	d.migrationDecideMerge(w, r, true)
}

// migrationRejectMerge handles POST /api/v1/migration/merges/{id}/reject
// (staff; dual control: rejector != proposer).
func (d *deps) migrationRejectMerge(w http.ResponseWriter, r *http.Request) {
	d.migrationDecideMerge(w, r, false)
}

func (d *deps) migrationDecideMerge(w http.ResponseWriter, r *http.Request, approve bool) {
	if !requireStaff(w, r) {
		return
	}
	tenant, actor, id := httpsrv.TenantOf(r), actorOf(r), r.PathValue("id")
	var m *migration.Merge
	var err error
	var action string
	if approve {
		m, err = d.migEngine().ApproveMerge(tenant, id, actor)
		action = "migration.merge.approved"
	} else {
		m, err = d.migEngine().RejectMerge(tenant, id, actor)
		action = "migration.merge.rejected"
	}
	if err != nil {
		migError(w, err)
		return
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{TenantID: tenant, Actor: actor,
			Action: action, EntityType: "rsa_merge", EntityID: id,
			After: map[string]any{"status": string(m.Status)}})
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"merge": m})
}

// migrationExecuteMerge handles POST /api/v1/migration/merges/{id}/execute
// (staff): Wave 14 — drives the REAL merge through the wired seams
// (ledger balance move first, then the member-engine RSA merge; see the
// file header) and stamps EXECUTED. Fail-closed: unwired seams → 503
// MERGE_ENGINE_UNWIRED; a seam failure → 422 MERGE_EXECUTION_FAILED; in
// both cases the merge stays APPROVED and retries safely (idempotent
// ledger ref + idempotent member merge). Re-executing an EXECUTED merge
// replays the recorded record (200, no double posting).
func (d *deps) migrationExecuteMerge(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant, id := httpsrv.TenantOf(r), r.PathValue("id")
	m, ins, err := d.migEngine().ExecuteMerge(tenant, id)
	if err != nil {
		switch {
		case errors.Is(err, migration.ErrMergeEngineUnwired):
			httpsrv.WriteError(w, http.StatusServiceUnavailable, "MERGE_ENGINE_UNWIRED", err)
		case errors.Is(err, migration.ErrNotFound), errors.Is(err, migration.ErrBadState):
			migError(w, err)
		default:
			httpsrv.WriteError(w, http.StatusUnprocessableEntity, "MERGE_EXECUTION_FAILED", err)
		}
		return
	}
	if d.audit != nil {
		d.audit.Append(audit.Record{TenantID: tenant, Actor: actorOf(r),
			Action: "migration.merge.executed", EntityType: "rsa_merge", EntityID: id,
			After: map[string]any{"ledger_ref": ins.Ref,
				"primary_rsa": ins.PrimaryRSA, "duplicate_rsa": ins.DuplicateRSA}})
	}
	// Wave 14 additive execution detail: the move is posted and the
	// member-engine merge is done by the time EXECUTED is returned.
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"merge": m, "instruction": ins,
		"execution": map[string]any{
			"ledger_ref":           ins.Ref,
			"balance_move":         "POSTED_LEDGER_FIRST",
			"member_engine":        string(member.StatusMerged),
			"idempotent_replay_on": "RSAMERGE ref + MERGED duplicate",
		},
	})
}

// benefitsSLAReport handles GET /api/v1/reports/benefits-sla?period=
// (staff) — read-computed over the tenant's benefit-claim snapshots
// (kind "benefit.claim", written by cmd/benefit; the snapshot store is
// the claims' durable source of truth).
func (d *deps) benefitsSLAReport(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	period := strings.TrimSpace(r.URL.Query().Get("period"))
	if period == "" {
		period = time.Now().UTC().Format("2006-01")
	}
	var claims []benefit.Claim
	if d.snapRepo != nil {
		snaps, err := d.snapRepo.LoadSnapshots(r.Context(), tenant)
		if err != nil {
			httpsrv.WriteError(w, http.StatusBadGateway, "SNAPSHOT_LOAD_FAILED", err)
			return
		}
		claims, err = benefit.ClaimsFromSnapshots(snaps)
		if err != nil {
			httpsrv.WriteError(w, http.StatusUnprocessableEntity, "SNAPSHOT_DECODE_FAILED", err)
			return
		}
	}
	rep, err := benefit.ComputeSLAReport(claims, period, benefit.SLAWindow())
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_PERIOD", err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, rep)
}

// # --- end Wave 13 Track E ---
