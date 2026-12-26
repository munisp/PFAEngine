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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
