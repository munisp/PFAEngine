package embedded

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"
)

func TestLoadKeyWebhook(t *testing.T) {
	e := NewEngine()
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte("pfa_deadbeef"))
	k := Key{ID: "key-000031", TenantID: "t1", Label: "payroll-x",
		Hash: hex.EncodeToString(sum[:]), Scopes: []Scope{ScopeContribute}, CreatedAt: now}
	w := Webhook{ID: "wh-000032", TenantID: "t1", URL: "https://x.example/hook",
		Events: []string{"contribution.posted"}, Secret: "s3cret", Active: true, CreatedAt: now}
	e.LoadKey(k)
	e.LoadWebhook(w)
	e.LoadKey(k) // duplicate is a no-op

	// Issued keys keep authorizing after the restart.
	if _, err := e.Authorize("t1", "pfa_deadbeef", ScopeContribute); err != nil {
		t.Fatalf("authorize after rehydrate: %v", err)
	}
	// Durable revocation wins on reload.
	k.Revoked = true
	e.LoadKey(k)
	if _, err := e.Authorize("t1", "pfa_deadbeef", ScopeContribute); err != ErrRevoked {
		t.Fatalf("revocation must survive rehydrate, got %v", err)
	}
	if got := e.Webhooks("t1"); len(got) != 1 || got[0].Secret != "s3cret" {
		t.Fatalf("webhooks after rehydrate: %+v", got)
	}
	// Sequence advanced past restored IDs (keys and webhooks share it).
	k2, _, err := e.IssueKey("t1", "new", []Scope{ScopeBalanceRead}, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if k2.ID == "key-000031" || k2.ID == "wh-000032" {
		t.Fatalf("ID collision after rehydrate: %s", k2.ID)
	}
}
