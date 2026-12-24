package embedded

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/webhk"
)

var now = time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)

func TestKeyLifecycle(t *testing.T) {
	e := NewEngine()
	k, token, err := e.IssueKey("t1", "payroll-acme", []Scope{ScopeContribute}, true, now)
	if err != nil || token == "" {
		t.Fatalf("issue: %v", err)
	}
	// Correct scope authorizes; hash stored, not token.
	got, err := e.Authorize("t1", token, ScopeContribute)
	if err != nil || got.ID != k.ID {
		t.Fatalf("auth: %v %+v", err, got)
	}
	// Wrong scope denied.
	if _, err := e.Authorize("t1", token, ScopeBalanceRead); err != ErrScopeDenied {
		t.Fatalf("scope: %v", err)
	}
	// Unknown token.
	if _, err := e.Authorize("t1", "pfa_nope", ScopeContribute); err != ErrNoKey {
		t.Fatalf("unknown: %v", err)
	}
	// Revoked key rejected.
	if err := e.RevokeKey("t1", k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Authorize("t1", token, ScopeContribute); err != ErrRevoked {
		t.Fatalf("revoked: %v", err)
	}
}

func TestWebhooks(t *testing.T) {
	var gotSig string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get(webhk.SignatureHeader)
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	e := NewEngine()
	w := e.Subscribe("t1", srv.URL+"/hooks", []string{"contribution.posted"}, now)
	if w.Secret == "" {
		t.Fatal("secret")
	}
	ds := e.Dispatch("t1", "contribution.posted", now)
	if len(ds) != 1 || ds[0].WebhookID != w.ID || ds[0].Status != 200 {
		t.Fatalf("dispatch: %+v", ds)
	}
	// Real POST carried an HMAC signature over the body with the webhook secret.
	if !webhk.VerifySignature(w.Secret, gotBody, gotSig) {
		t.Fatalf("signature %q does not verify over body %s", gotSig, gotBody)
	}
	// Non-matching event delivers nothing.
	if ds := e.Dispatch("t1", "benefit.approved", now); len(ds) != 0 {
		t.Fatalf("misdispatch: %+v", ds)
	}
	// Tenant isolation.
	if ds := e.Dispatch("t2", "contribution.posted", now); len(ds) != 0 {
		t.Fatalf("tenant leak: %+v", ds)
	}
}

func TestWebhookDispatchRecordsRealStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	e := NewEngine()
	w := e.Subscribe("t1", srv.URL, []string{"contribution.posted"}, now)
	ds := e.Dispatch("t1", "contribution.posted", now)
	if len(ds) != 1 || ds[0].Status != 500 {
		t.Fatalf("dispatch: %+v, want honest 500", ds)
	}

	// Transport failure records status 0, never a faked 2xx.
	e2 := NewEngine()
	e2.Subscribe("t1", "http://127.0.0.1:1/hooks", []string{"contribution.posted"}, now)
	ds = e2.Dispatch("t1", "contribution.posted", now)
	if len(ds) != 1 || ds[0].Status != 0 {
		t.Fatalf("unreachable dispatch: %+v, want status 0", ds)
	}
	_ = w
}
