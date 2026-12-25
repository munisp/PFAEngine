package main

// Wave 13 Track G tests: the rendered PDF PCC evidence pack
// (GET /v1/employers/{id}/pcc/applications/{appId}/pack.pdf) — staff
// gating, content-type, %PDF magic and non-trivial size, and a
// multi-page render for long packs. In-memory engine with stub seams,
// mirroring pcc_test.go.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func pccPDFReq(t *testing.T, h http.Handler, path, actor string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("X-Tenant-ID", "acme")
	if actor != "" {
		req.Header.Set("X-Actor", actor)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPCCPackPDFRoute(t *testing.T) {
	h := pccTestServer(t)
	seedEmployer("emp-1", "acme")

	// Open + refresh an application so the pack exists.
	_, body := pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications", "maker", `{"period_year":2025}`)
	appID := appFrom(t, body)["id"].(string)
	if rec, body := pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/refresh", "maker", `{}`); rec.Code != 200 {
		t.Fatalf("refresh = %d %v", rec.Code, body)
	}

	// Staff gating: no X-Actor -> 403.
	if rec := pccPDFReq(t, h, "/v1/employers/emp-1/pcc/applications/"+appID+"/pack.pdf", ""); rec.Code != 403 {
		t.Fatalf("no actor = %d, want 403", rec.Code)
	}
	// Unknown application -> 404.
	if rec := pccPDFReq(t, h, "/v1/employers/emp-1/pcc/applications/pcc-999/pack.pdf", "ops"); rec.Code != 404 {
		t.Fatalf("unknown app = %d, want 404", rec.Code)
	}

	rec := pccPDFReq(t, h, "/v1/employers/emp-1/pcc/applications/"+appID+"/pack.pdf", "ops")
	if rec.Code != 200 {
		t.Fatalf("pack.pdf = %d (%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/pdf" {
		t.Fatalf("content-type %q", ct)
	}
	pdf := rec.Body.Bytes()
	if len(pdf) < 600 {
		t.Fatalf("trivial PDF size %d", len(pdf))
	}
	if !strings.HasPrefix(string(pdf), "%PDF-1.4") {
		t.Fatalf("missing %%PDF magic: %q", pdf[:8])
	}
	// Multi-object document with a trailer.
	if !strings.Contains(string(pdf), "/Type/Page") || !strings.Contains(string(pdf), "%%EOF") {
		t.Fatal("malformed PDF structure")
	}
}

func TestPCCPackPDFMultiPage(t *testing.T) {
	// A long line set paginates into several page objects.
	h := pccTestServer(t)
	seedEmployer("emp-1", "acme")
	_, body := pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications", "maker", `{"period_year":2025}`)
	appID := appFrom(t, body)["id"].(string)
	pccReq(t, h, "POST", "/v1/employers/emp-1/pcc/applications/"+appID+"/refresh", "maker", `{}`)
	app, ok := pccEngine.Get("acme", appID)
	if !ok {
		t.Fatal("application missing")
	}
	// Inflate the findings so the pack spans pages.
	for i := 0; i < 120; i++ {
		app.Evidence.Findings = append(app.Evidence.Findings,
			"finding line for pagination testing with a reasonably long body of text")
	}
	pdf := renderPCCPackPDF(app)
	if got, want := strings.Count(string(pdf), "/Type/Page/Parent"), 3; got < want {
		t.Fatalf("pages = %d, want >= %d", got, want)
	}
	if !strings.HasPrefix(string(pdf), "%PDF-1.4") {
		t.Fatal("missing %PDF magic")
	}
}
