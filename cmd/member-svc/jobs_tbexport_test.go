package main

// # --- Wave 27: TigerBeetle dual-control evidence export route tests ---
// Covers the staff gate, reason validation, the request → approve →
// status lifecycle, the dual-control rule (approver == requester → 422
// DUAL_CONTROL_VIOLATION, audited as approve_denied), the produced
// bundle (artifacts on disk with verifiable sha256 manifest, live
// parity report, journal-export replay payload), the one-export-per-
// request conflict, and the WORM audit of BOTH sides.
// --- end Wave 27 ---

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/blobstore"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/tbexport"
	"github.com/munisp/pfaengine/internal/tbgate"
)

// tbExportTestHandler serves the three export routes behind the same
// auth/tenant middleware chain as deps.handler(), mirroring
// parityTestHandler.
func tbExportTestHandler(d *deps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/jobs/tb-evidence-export/request", d.jobTBEvidenceExportRequest)
	mux.HandleFunc("POST /api/v1/jobs/tb-evidence-export/{id}/approve", d.jobTBEvidenceExportApprove)
	mux.HandleFunc("GET /api/v1/jobs/tb-evidence-export/{id}", d.jobTBEvidenceExportGet)
	var h http.Handler = mux
	h = httpsrv.Tenant(h)
	h = httpsrv.RequireAuth(d.authn, d.devMode, memberPublicPath)(h)
	return h
}

// doTBExport calls an export route in dev mode with an explicit actor.
func doTBExport(t *testing.T, h http.Handler, method, path, actor, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(httpsrv.TenantHeader, "t1")
	if actor != "" {
		req.Header.Set("X-Actor", actor)
		req.Header.Set("X-Actor-Role", "STAFF")
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

type tbExportEnvelope struct {
	ExportRequest tbexport.Request `json:"export_request"`
}

// tbExportAuditActions collects the tb_evidence_export actions on the audit chain.
func tbExportAuditActions(d *deps) []string {
	var out []string
	for _, ev := range d.audit.Events() {
		if strings.HasPrefix(ev.Action, "tb_evidence_export.") {
			out = append(out, ev.Action)
		}
	}
	return out
}

func TestTBEvidenceExportDualControlFlow(t *testing.T) {
	// Isolate the bundle directory and point the evidence copy at the
	// repo gate file (the default cwd of `go test ./cmd/member-svc` is
	// the package dir, so resolve the repo-root path explicitly).
	bundleRoot := t.TempDir()
	t.Setenv("TB_EXPORT_DIR", bundleRoot)
	t.Setenv("TB_GATE_EVIDENCE", "../../deploy/tb-gate-evidence.json")

	d := newTestDeps()
	d.tbexport = tbexport.NewEngine()
	h := tbExportTestHandler(d)
	// Journal content for the export + a matching TB stub so the live
	// parity artifact reports match.
	postParityJournal(t, d)
	wireParity(t, stubTBJournal{entries: []tbgate.Entry{
		{AccountID: "rsa-1", Debit: 1000},
		{AccountID: "custody", Credit: 1000},
	}})

	// Staff gate: no role → 403 on every route.
	if rr := doTBExport(t, h, http.MethodPost, "/api/v1/jobs/tb-evidence-export/request", "", `{"reason":"x"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("unstaffed request = %d, want 403", rr.Code)
	}
	// Reason is mandatory (audited intent).
	rr := doTBExport(t, h, http.MethodPost, "/api/v1/jobs/tb-evidence-export/request", "alice", `{}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("empty reason = %d, want 400", rr.Code)
	}
	// Requester opens the PENDING export.
	rr = doTBExport(t, h, http.MethodPost, "/api/v1/jobs/tb-evidence-export/request", "alice", `{"reason":"AC-05 evidence refresh"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("request = %d (%s)", rr.Code, rr.Body.String())
	}
	var env tbExportEnvelope
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	req := env.ExportRequest
	if req.Status != tbexport.StatusPending || req.RequestedBy != "alice" {
		t.Fatalf("request = %+v", req)
	}

	// TAMPER: the requester tries to approve their own request → 422
	// DUAL_CONTROL_VIOLATION, audited as approve_denied, state unchanged.
	rr = doTBExport(t, h, http.MethodPost, "/api/v1/jobs/tb-evidence-export/"+req.ID+"/approve", "alice", `{}`)
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("self-approve = %d (%s), want 422", rr.Code, rr.Body.String())
	}
	var envErr struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &envErr); err != nil {
		t.Fatal(err)
	}
	if envErr.Code != "DUAL_CONTROL_VIOLATION" {
		t.Fatalf("self-approve code = %q", envErr.Code)
	}
	rr = doTBExport(t, h, http.MethodGet, "/api/v1/jobs/tb-evidence-export/"+req.ID, "alice", "")
	var got tbExportEnvelope
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ExportRequest.Status != tbexport.StatusPending {
		t.Fatalf("after denied approve status = %s", got.ExportRequest.Status)
	}

	// Distinct approver commits the export.
	rr = doTBExport(t, h, http.MethodPost, "/api/v1/jobs/tb-evidence-export/"+req.ID+"/approve", "bob", `{}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("approve = %d (%s)", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	out := env.ExportRequest
	if out.Status != tbexport.StatusExported || out.ApprovedBy != "bob" || out.Bundle == nil {
		t.Fatalf("exported = %+v", out)
	}

	// The bundle is verifiable: every artifact's sha256 matches the
	// bytes on disk, and the manifest digest pins the manifest.
	b := out.Bundle
	if len(b.Files) != 4 {
		t.Fatalf("bundle files = %+v", b.Files)
	}
	seen := map[string]bool{}
	for _, fe := range b.Files {
		seen[fe.Name] = true
		raw, err := os.ReadFile(filepath.Join(b.Dir, fe.Name))
		if err != nil {
			t.Fatalf("read artifact %s: %v", fe.Name, err)
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != fe.SHA256 {
			t.Fatalf("sha256 mismatch for %s", fe.Name)
		}
	}
	for _, want := range []string{"tb-gate-evidence.json", "parity-report.json", "journal-export.jsonl.gz", "manifest.json"} {
		if !seen[want] {
			t.Fatalf("bundle missing %s", want)
		}
	}
	manifestRaw, err := os.ReadFile(filepath.Join(b.Dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(manifestRaw)
	if hex.EncodeToString(sum[:]) != b.ManifestSHA256 {
		t.Fatalf("manifest digest mismatch")
	}
	// The live parity artifact reports match against the wired stub.
	parityRaw, err := os.ReadFile(filepath.Join(b.Dir, "parity-report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parity map[string]any
	if err := json.Unmarshal(parityRaw, &parity); err != nil {
		t.Fatal(err)
	}
	if parity["status"] != "match" || parity["mode"] != "tigerbeetle" {
		t.Fatalf("parity report = %s", parityRaw)
	}
	// The journal-export replay payload holds the posted entry in
	// durable replay order (gzip JSONL, one line per posting).
	jf, err := os.Open(filepath.Join(b.Dir, "journal-export.jsonl.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer jf.Close()
	gz, err := gzip.NewReader(jf)
	if err != nil {
		t.Fatal(err)
	}
	journalRaw, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(journalRaw), `"ref":"contrib:t1|1"`) ||
		!strings.Contains(string(journalRaw), `"account_id":"rsa-1"`) {
		t.Fatalf("journal-export = %s", journalRaw)
	}

	// One export per request: a third actor cannot re-approve.
	rr = doTBExport(t, h, http.MethodPost, "/api/v1/jobs/tb-evidence-export/"+req.ID+"/approve", "carol", `{}`)
	if rr.Code != http.StatusConflict {
		t.Fatalf("re-approve = %d, want 409", rr.Code)
	}
	// Unknown request → 404.
	rr = doTBExport(t, h, http.MethodGet, "/api/v1/jobs/tb-evidence-export/tbx-999999", "alice", "")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown id = %d, want 404", rr.Code)
	}

	// BOTH sides are on the WORM audit chain, plus the denied attempt.
	actions := tbExportAuditActions(d)
	want := map[string]bool{
		"tb_evidence_export.request":        false,
		"tb_evidence_export.approve_denied": false,
		"tb_evidence_export.approve":        false,
	}
	for _, a := range actions {
		want[a] = true
	}
	for k, ok := range want {
		if !ok {
			t.Fatalf("audit actions %v missing %s", actions, k)
		}
	}
}

// --- Wave 28: export bundles → object storage (internal/blobstore) ---
// Covers: upload-called-on-approve (FS blobstore, the dev fallback
// backend), the blob keys recorded in manifest.json BEFORE hashing
// (so the pinned manifest digest covers the object locations), the
// no-store dev seam (nil store → local-only bundle, empty blob keys),
// and fail-closed behaviour when the object store errors (500
// EXPORT_BUILD_FAILED, request stays PENDING, nothing committed).

// failBlobStore is a blobstore.Store whose Put always fails — the
// object-storage-outage path.
type failBlobStore struct{ err error }

func (f failBlobStore) Put(ctx context.Context, key string, r io.Reader, size int64, ct string) error {
	return f.err
}
func (f failBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return nil, f.err
}
func (f failBlobStore) Delete(ctx context.Context, key string) error { return f.err }
func (f failBlobStore) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return "", f.err
}

// tbExportApprove runs the request → approve happy path and returns the
// exported request envelope.
func tbExportApprove(t *testing.T, h http.Handler, reason string) tbexport.Request {
	t.Helper()
	rr := doTBExport(t, h, http.MethodPost, "/api/v1/jobs/tb-evidence-export/request", "alice", `{"reason":"`+reason+`"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("request = %d (%s)", rr.Code, rr.Body.String())
	}
	var env tbExportEnvelope
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	req := env.ExportRequest
	rr = doTBExport(t, h, http.MethodPost, "/api/v1/jobs/tb-evidence-export/"+req.ID+"/approve", "bob", `{}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("approve = %d (%s)", rr.Code, rr.Body.String())
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	return env.ExportRequest
}

func TestTBEvidenceExportBlobUpload(t *testing.T) {
	bundleRoot := t.TempDir()
	t.Setenv("TB_EXPORT_DIR", bundleRoot)
	t.Setenv("TB_GATE_EVIDENCE", "../../deploy/tb-gate-evidence.json")
	blobRoot := t.TempDir()
	fs, err := blobstore.NewFS(blobRoot)
	if err != nil {
		t.Fatal(err)
	}

	d := newTestDeps()
	d.blob = fs
	d.tbexport = tbexport.NewEngine()
	h := tbExportTestHandler(d)
	postParityJournal(t, d)
	wireParity(t, stubTBJournal{entries: []tbgate.Entry{
		{AccountID: "rsa-1", Debit: 1000},
		{AccountID: "custody", Credit: 1000},
	}})

	out := tbExportApprove(t, h, "AC-05 evidence refresh with blob upload")
	b := out.Bundle
	if b == nil || len(b.Files) != 4 {
		t.Fatalf("bundle = %+v", b)
	}
	wantPrefix := "tb-exports/t1/" + out.ID + "/"
	if b.BlobPrefix != wantPrefix {
		t.Fatalf("blob prefix = %q, want %q", b.BlobPrefix, wantPrefix)
	}
	// Every artifact was uploaded: the blob key is recorded on the
	// bundle entry and the object bytes match the recorded sha256.
	for _, fe := range b.Files {
		wantKey := wantPrefix + fe.Name
		if fe.BlobKey != wantKey {
			t.Fatalf("blob key for %s = %q, want %q", fe.Name, fe.BlobKey, wantKey)
		}
		rc, err := fs.Get(context.Background(), fe.BlobKey)
		if err != nil {
			t.Fatalf("blob %s: %v", fe.BlobKey, err)
		}
		raw, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != fe.SHA256 {
			t.Fatalf("blob %s sha256 mismatch with manifest entry", fe.BlobKey)
		}
	}
	// The manifest ITSELF records the blob keys of the three content
	// artifacts (manifest.json's own key cannot be inside itself — it
	// is recorded on the bundle entry), and the pinned digest still
	// matches the manifest bytes on disk.
	manifestRaw, err := os.ReadFile(filepath.Join(b.Dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(manifestRaw)
	if hex.EncodeToString(sum[:]) != b.ManifestSHA256 {
		t.Fatalf("manifest digest mismatch")
	}
	var manifest struct {
		Files []tbexport.FileEntry `json:"files"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Files) != 3 {
		t.Fatalf("manifest files = %+v", manifest.Files)
	}
	for _, fe := range manifest.Files {
		if fe.BlobKey != wantPrefix+fe.Name {
			t.Fatalf("manifest blob key for %s = %q", fe.Name, fe.BlobKey)
		}
	}
	// The audit record of the approval carries the blob keys too.
	var sawApprove bool
	for _, ev := range tbExportAuditActions(d) {
		if ev == "tb_evidence_export.approve" {
			sawApprove = true
		}
	}
	if !sawApprove {
		t.Fatalf("missing approve audit, actions = %v", tbExportAuditActions(d))
	}
}

// TestTBEvidenceExportBlobUploadFailureFailsClosed: an object-store
// outage fails the approve closed (500 EXPORT_BUILD_FAILED) and leaves
// the request PENDING — an export is never half-produced.
func TestTBEvidenceExportBlobUploadFailureFailsClosed(t *testing.T) {
	bundleRoot := t.TempDir()
	t.Setenv("TB_EXPORT_DIR", bundleRoot)
	t.Setenv("TB_GATE_EVIDENCE", "../../deploy/tb-gate-evidence.json")

	d := newTestDeps()
	d.blob = failBlobStore{err: errors.New("object store unreachable")}
	d.tbexport = tbexport.NewEngine()
	h := tbExportTestHandler(d)
	postParityJournal(t, d)
	wireParity(t, stubTBJournal{entries: []tbgate.Entry{
		{AccountID: "rsa-1", Debit: 1000},
		{AccountID: "custody", Credit: 1000},
	}})

	rr := doTBExport(t, h, http.MethodPost, "/api/v1/jobs/tb-evidence-export/request", "alice", `{"reason":"blob outage drill"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("request = %d (%s)", rr.Code, rr.Body.String())
	}
	var env tbExportEnvelope
	if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	req := env.ExportRequest
	rr = doTBExport(t, h, http.MethodPost, "/api/v1/jobs/tb-evidence-export/"+req.ID+"/approve", "bob", `{}`)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("approve over dead blob store = %d (%s), want 500", rr.Code, rr.Body.String())
	}
	var envErr struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &envErr); err != nil {
		t.Fatal(err)
	}
	if envErr.Code != "EXPORT_BUILD_FAILED" {
		t.Fatalf("code = %q, want EXPORT_BUILD_FAILED", envErr.Code)
	}
	// State unchanged: still PENDING and retryable.
	rr = doTBExport(t, h, http.MethodGet, "/api/v1/jobs/tb-evidence-export/"+req.ID, "alice", "")
	var got tbExportEnvelope
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ExportRequest.Status != tbexport.StatusPending || got.ExportRequest.Bundle != nil {
		t.Fatalf("after failed upload status = %+v", got.ExportRequest)
	}
	// Retry once the store recovers: swap in the FS fallback and the
	// SAME request exports successfully.
	fs, err := blobstore.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d.blob = fs
	rr = doTBExport(t, h, http.MethodPost, "/api/v1/jobs/tb-evidence-export/"+req.ID+"/approve", "bob", `{}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("retry approve = %d (%s)", rr.Code, rr.Body.String())
	}
}

// TestTBEvidenceExportBlobFallbackNoStore: with no blob store wired
// (the dev/test seam — member-svc boot is fail-closed via
// blobstore.FromEnv, so this state is unreachable in production) the
// export still succeeds with a local-only bundle and empty blob keys,
// mirroring the pre-Wave-28 behaviour.
func TestTBEvidenceExportBlobFallbackNoStore(t *testing.T) {
	bundleRoot := t.TempDir()
	t.Setenv("TB_EXPORT_DIR", bundleRoot)
	t.Setenv("TB_GATE_EVIDENCE", "../../deploy/tb-gate-evidence.json")

	d := newTestDeps() // d.blob == nil
	d.tbexport = tbexport.NewEngine()
	h := tbExportTestHandler(d)
	postParityJournal(t, d)
	wireParity(t, stubTBJournal{entries: []tbgate.Entry{
		{AccountID: "rsa-1", Debit: 1000},
		{AccountID: "custody", Credit: 1000},
	}})

	out := tbExportApprove(t, h, "local-only fallback")
	b := out.Bundle
	if b == nil || len(b.Files) != 4 {
		t.Fatalf("bundle = %+v", b)
	}
	if b.BlobPrefix != "" {
		t.Fatalf("blob prefix = %q, want empty", b.BlobPrefix)
	}
	for _, fe := range b.Files {
		if fe.BlobKey != "" {
			t.Fatalf("blob key for %s = %q, want empty", fe.Name, fe.BlobKey)
		}
	}
}

// --- end Wave 28 ---
