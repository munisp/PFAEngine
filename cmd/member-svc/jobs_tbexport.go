package main

// # --- Wave 27: TigerBeetle dual-control evidence export (AC-05) ---
// Staff routes for the AC-05 "dual-control-export" capability (engine:
// internal/tbexport; durability: snapshot write-through via the shared
// snapRepo, restored at boot like every pending-state engine).
//
// Exporting the TigerBeetle adoption evidence — the gate evidence file,
// the live ledger-replay-parity report and the journal-export replay
// payload per scripts/backup-tb.sh, sealed with a sha256 manifest —
// requires TWO DISTINCT staff actors: the requester opens a PENDING
// export request, a different approver authorizes production (approver
// == requester → 422 DUAL_CONTROL_VIOLATION, mirroring the ISPO-waiver /
// migration-merge / Mojaloop-payout maker-checker rule). Both sides are
// written to the WORM audit chain (tb_evidence_export.request /
// tb_evidence_export.approve), and denied dual-control attempts are
// audited too (tb_evidence_export.approve_denied) — the tamper path this
// capability closes is one staff member unilaterally producing the very
// evidence the adoption gate is judged on.
//
// Surface:
//	POST /api/v1/jobs/tb-evidence-export/request        (staff) → 201 {export_request}
//	POST /api/v1/jobs/tb-evidence-export/{id}/approve   (staff, approver ≠ requester) → 200 {export_request}
//	GET  /api/v1/jobs/tb-evidence-export/{id}           (staff) → 200 {export_request}
//
// Bundle artifacts (TB_EXPORT_DIR/<tenant>/<id>/):
//	tb-gate-evidence.json   copy of the AC-05 gate evidence the service
//	                        boots from (TB_GATE_EVIDENCE or
//	                        deploy/tb-gate-evidence.json);
//	parity-report.json      live ledgerparity.Compare run (the tb-parity
//	                        job pattern) — a divergence is recorded
//	                        HONESTLY in the report, never hidden;
//	journal-export.jsonl.gz the journal replay payload in durable
//	                        replay order (one JSON line per posting),
//	                        the same artifact scripts/backup-tb.sh
//	                        produces for off-box restore;
//	manifest.json           {request, actors, files[]+sha256+blob_key} —
//	                        the manifest's own sha256 is pinned on the
//	                        request and in the audit record.
//
// Wave 28: every artifact is additionally uploaded to the wired object
// store (internal/blobstore — OpenDAL storage-svc / S3 / FS fallback,
// boot fail-closed on partial config or BLOB_REQUIRED) under
// tb-exports/<tenant>/<id>/<name>; the blob keys are recorded in
// manifest.json BEFORE it is hashed, so the pinned manifest digest
// covers both the bytes and their durable object-storage locations. The
// local TB_EXPORT_DIR copy stays as a cache. A nil blob store (test
// seam only — boot is fail-closed) skips the upload; an upload failure
// fails the approve like any other bundle-build failure.
// A bundle-build failure (evidence file unreadable, journal fetch
// error, fs error, blob upload error) fails the approve call with 500
// EXPORT_BUILD_FAILED and leaves the request PENDING — an export is
// never half-produced.

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/blobstore"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledgerparity"
	"github.com/munisp/pfaengine/internal/tbexport"
)

var errTBExportUnconfigured = errors.New("tbexport engine not configured")

// tbExportEngine returns the wired engine or fails the request closed.
func (d *deps) tbExportEngine(w http.ResponseWriter) *tbexport.Engine {
	if d.tbexport == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "TB_EXPORT_UNCONFIGURED", errTBExportUnconfigured)
		return nil
	}
	return d.tbexport
}

// tbExportAudit mirrors one staff action into the WORM audit chain
// (best-effort; the route effect is the engine transition).
func (d *deps) tbExportAudit(tenant, actor, action, entityID string, after any) {
	d.audit.Append(audit.Record{
		TenantID: tenant, Actor: actor, Action: action,
		EntityType: "tb_evidence_export", EntityID: entityID, After: after,
	})
}

// tbExportWriteError maps engine errors onto HTTP statuses.
func tbExportWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, tbexport.ErrNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, tbexport.ErrDualControl):
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "DUAL_CONTROL_VIOLATION", err)
	case errors.Is(err, tbexport.ErrNotPending):
		httpsrv.WriteError(w, http.StatusConflict, "CONFLICT", err)
	case errors.Is(err, tbexport.ErrReasonRequired), errors.Is(err, tbexport.ErrIdentityRequired):
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
	default:
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "TB_EXPORT_REJECTED", err)
	}
}

// jobTBEvidenceExportRequest handles POST
// /api/v1/jobs/tb-evidence-export/request — create a PENDING export
// request {reason} (201). The requester identity comes from the verified
// claims via actorOf (X-Actor honoured only via the AUTH_DEV_MODE dev
// bridge), so dual control compares authenticated staff identities.
func (d *deps) jobTBEvidenceExportRequest(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.tbExportEngine(w)
	if eng == nil {
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	actor := actorOf(r)
	req, err := eng.Request(tenant, actor, in.Reason, time.Now().UTC())
	if err != nil {
		tbExportWriteError(w, err)
		return
	}
	d.tbExportAudit(tenant, actor, "tb_evidence_export.request", req.ID, req)
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"export_request": req})
}

// jobTBEvidenceExportApprove handles POST
// /api/v1/jobs/tb-evidence-export/{id}/approve — the dual-control gate:
// the approver must be a distinct staff identity from the requester
// (422 DUAL_CONTROL_VIOLATION otherwise, audited as approve_denied). On
// success the bundle is produced (gate evidence copy + live parity
// report + journal-export + sha256 manifest) and the request transitions
// to EXPORTED.
func (d *deps) jobTBEvidenceExportApprove(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.tbExportEngine(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	id := r.PathValue("id")
	actor := actorOf(r)
	// Preflight (no mutation): the dual-control decision is checked and
	// audited BEFORE any artifact is produced.
	req, err := eng.Check(tenant, id, actor)
	if err != nil {
		if errors.Is(err, tbexport.ErrDualControl) {
			d.tbExportAudit(tenant, actor, "tb_evidence_export.approve_denied", id,
				map[string]any{"reason": err.Error(), "requested_by": req.RequestedBy})
		}
		tbExportWriteError(w, err)
		return
	}
	bundle, err := d.buildTBExportBundle(r, req, actor)
	if err != nil {
		httpsrv.WriteError(w, http.StatusInternalServerError, "EXPORT_BUILD_FAILED", err)
		return
	}
	out, err := eng.Approve(tenant, id, actor, bundle, bundle.ProducedAt)
	if err != nil {
		tbExportWriteError(w, err)
		return
	}
	d.tbExportAudit(tenant, actor, "tb_evidence_export.approve", id, map[string]any{
		"requested_by":    out.RequestedBy,
		"approved_by":     out.ApprovedBy,
		"manifest_sha256": bundle.ManifestSHA256,
		"bundle_dir":      bundle.Dir,
		"files":           bundle.Files,
	})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"export_request": out})
}

// jobTBEvidenceExportGet handles GET
// /api/v1/jobs/tb-evidence-export/{id} — status of one export request.
func (d *deps) jobTBEvidenceExportGet(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.tbExportEngine(w)
	if eng == nil {
		return
	}
	req, ok := eng.Get(httpsrv.TenantOf(r), r.PathValue("id"))
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", tbexport.ErrNotFound)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"export_request": req})
}

// buildTBExportBundle produces the four artifacts and their sha256
// manifest. Read-only with respect to the cluster/ledger: a build
// failure changes no request state.
func (d *deps) buildTBExportBundle(r *http.Request, req tbexport.Request, approver string) (*tbexport.Bundle, error) {
	dir := filepath.Join(
		httpsrv.Getenv("TB_EXPORT_DIR", "var/tb-exports"), req.TenantID, req.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("bundle dir: %w", err)
	}
	produced := time.Now().UTC()

	// Artifact 1: the gate evidence this deployment is judged on.
	evidencePath := httpsrv.Getenv("TB_GATE_EVIDENCE", "deploy/tb-gate-evidence.json")
	evidence, err := os.ReadFile(evidencePath)
	if err != nil {
		return nil, fmt.Errorf("gate evidence %s: %w", evidencePath, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tb-gate-evidence.json"), evidence, 0o644); err != nil {
		return nil, err
	}

	// Artifact 2: live replay-parity report (the tb-parity job pattern:
	// tbgate.LedgerParity per account over both journals). A divergence
	// is recorded in the report, never hidden and never silently passed.
	pg, tb := tbParitySources()
	if pg == nil {
		pg = ledgerparity.EngineSource(d.ledger)
	}
	rep, parityErr := ledgerparity.Compare(r.Context(), req.TenantID, pg, tb)
	parityDoc := map[string]any{
		"ran_at":            produced,
		"mode":              rep.Mode,
		"status":            rep.Status,
		"accounts_compared": rep.AccountsCompared,
		"matched":           rep.Matched,
		"divergences":       rep.Divergences,
	}
	if parityErr != nil {
		parityDoc["error"] = parityErr.Error()
	}
	parityJSON, err := json.MarshalIndent(parityDoc, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "parity-report.json"), parityJSON, 0o644); err != nil {
		return nil, err
	}

	// Artifact 3: journal-export replay payload (scripts/backup-tb.sh
	// artifact): the tenant's journal in durable replay order, one JSON
	// line per posting, gzipped.
	lines, err := pg.PGJournal(r.Context(), req.TenantID)
	if err != nil {
		return nil, fmt.Errorf("journal-export: %w", err)
	}
	jf, err := os.Create(filepath.Join(dir, "journal-export.jsonl.gz"))
	if err != nil {
		return nil, err
	}
	gz := gzip.NewWriter(jf)
	enc := json.NewEncoder(gz)
	for i, l := range lines {
		if err := enc.Encode(map[string]any{
			"seq": i + 1, "ref": l.Ref, "account_id": l.AccountID,
			"debit_kobo": l.Debit, "credit_kobo": l.Credit,
		}); err != nil {
			gz.Close()
			jf.Close()
			return nil, fmt.Errorf("journal-export encode: %w", err)
		}
	}
	if err := gz.Close(); err != nil {
		jf.Close()
		return nil, err
	}
	if err := jf.Close(); err != nil {
		return nil, err
	}

	// sha256 every artifact, upload each to the object store (Wave 28:
	// the blob key is part of the manifest, so uploads happen BEFORE the
	// manifest is written and hashed), then write + hash the manifest.
	names := []string{"tb-gate-evidence.json", "parity-report.json", "journal-export.jsonl.gz"}
	var files []tbexport.FileEntry
	for _, name := range names {
		fe, err := hashFile(dir, name)
		if err != nil {
			return nil, err
		}
		if d.blob != nil {
			key, err := d.uploadTBExportArtifact(r.Context(), dir, req.TenantID, req.ID, fe)
			if err != nil {
				return nil, fmt.Errorf("blob upload: %w", err)
			}
			fe.BlobKey = key
		}
		files = append(files, fe)
	}
	manifest := map[string]any{
		"request_id":   req.ID,
		"tenant_id":    req.TenantID,
		"reason":       req.Reason,
		"requested_by": req.RequestedBy,
		"approved_by":  approver,
		"produced_at":  produced,
		"files":        files,
	}
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifestJSON, 0o644); err != nil {
		return nil, err
	}
	mfe, err := hashFile(dir, "manifest.json")
	if err != nil {
		return nil, err
	}
	if d.blob != nil {
		key, err := d.uploadTBExportArtifact(r.Context(), dir, req.TenantID, req.ID, mfe)
		if err != nil {
			return nil, fmt.Errorf("blob upload: %w", err)
		}
		mfe.BlobKey = key
	}
	files = append(files, mfe)
	sum := sha256.Sum256(manifestJSON)
	bundle := &tbexport.Bundle{
		Dir: dir, Files: files,
		ManifestSHA256: hex.EncodeToString(sum[:]),
		ProducedAt:     produced,
	}
	if d.blob != nil {
		bundle.BlobPrefix = "tb-exports/" + req.TenantID + "/" + req.ID + "/"
	}
	return bundle, nil
}

// uploadTBExportArtifact streams one bundle artifact into the wired
// object store under tb-exports/<tenant>/<id>/<name> and returns the
// canonical blob key recorded in the manifest. The local copy under
// TB_EXPORT_DIR stays as a cache. Content type follows the artifact
// (JSON vs gzip); a Put failure aborts the bundle build (the request
// stays PENDING — an export is never half-produced).
func (d *deps) uploadTBExportArtifact(ctx context.Context, dir, tenant, id string, fe tbexport.FileEntry) (string, error) {
	key, err := blobstore.Key(tenant, id, fe.Name)
	if err != nil {
		return "", err
	}
	key = "tb-exports/" + key
	f, err := os.Open(filepath.Join(dir, fe.Name))
	if err != nil {
		return "", err
	}
	defer f.Close()
	contentType := "application/json"
	if strings.HasSuffix(fe.Name, ".gz") {
		contentType = "application/gzip"
	}
	if err := d.blob.Put(ctx, key, f, fe.Bytes, contentType); err != nil {
		return "", err
	}
	return key, nil
}

// hashFile streams one artifact into sha256 (manifest convention shared
// with scripts/backup-tb.sh's sha256 sidecars).
func hashFile(dir, name string) (tbexport.FileEntry, error) {
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return tbexport.FileEntry{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return tbexport.FileEntry{}, err
	}
	return tbexport.FileEntry{Name: name, SHA256: hex.EncodeToString(h.Sum(nil)), Bytes: n}, nil
}

// --- end Wave 27: TigerBeetle dual-control evidence export (AC-05) ---
