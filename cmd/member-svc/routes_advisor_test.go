package main

// Wave 33 Track 1: hermetic tests for the advisor handlers. The engine
// runs against the real in-memory ledger (the PostgresBackend fallback of
// d.moneyLedger()); claims and tenant are injected directly into the
// request context (the RequireAuth/Tenant middleware is covered
// elsewhere), so no network or DB is involved.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/tenancy"
)

// advisorTestDeps builds deps with a funded member RSA and the advisor
// engine wired (NLU/TTS unset — the Go fallback parser path).
func advisorTestDeps(t *testing.T) *deps {
	t.Helper()
	d := newTestDeps()
	for _, a := range []ledger.Account{
		{ID: "custody-cash", TenantID: "t1", Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"},
		{ID: rsaAccount("m-1"), TenantID: "t1", Name: "RSA m-1", Type: ledger.Liability, Currency: "NGN"},
	} {
		if err := d.ledger.OpenAccount(a); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.ledger.Post("t1", "contribution 2025-07", "contrib:t1|e1|2025-07|PEN1|7000000", []ledger.Posting{
		{AccountID: "custody-cash", Debit: money.NGN(70000)},
		{AccountID: rsaAccount("m-1"), Credit: money.NGN(70000)},
	}); err != nil {
		t.Fatal(err)
	}
	d.wireAdvisor()
	if advisorEngine == nil {
		t.Fatal("wireAdvisor left advisorEngine nil")
	}
	t.Cleanup(func() { advisorEngine = nil })
	return d
}

// advisorReq builds a request with verified claims + tenant in context.
func advisorReq(t *testing.T, method, body string, claims *authn.Claims) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, "/api/v1/advisor/x", strings.NewReader(body))
	ctx := tenancy.WithTenant(req.Context(), "t1")
	if claims != nil {
		ctx = authn.WithClaims(ctx, claims)
	}
	return req.WithContext(ctx)
}

func memberClaims(rsaID string) *authn.Claims {
	return &authn.Claims{Subject: rsaID, TenantID: "t1", RSAIDs: []string{rsaID}}
}

func staffClaims() *authn.Claims {
	return &authn.Claims{Subject: "ops@pfa", Actor: "ops@pfa", TenantID: "t1", Roles: []authn.Role{authn.RoleOps}}
}

type advisorReply struct {
	Intent      string `json:"intent"`
	Lang        string `json:"lang"`
	Text        string `json:"reply_text"`
	AudioB64    string `json:"reply_audio_b64"`
	TemplateKey string `json:"template_key"`
}

func TestAdvisorChatMemberBalance(t *testing.T) {
	d := advisorTestDeps(t)
	rr := httptest.NewRecorder()
	d.advisorChat(rr, advisorReq(t, http.MethodPost,
		`{"text":"what is my balance?"}`, memberClaims("m-1")))
	if rr.Code != 200 {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out advisorReply
	if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Intent != "balance_inquiry" || !strings.Contains(out.Text, "₦70,000.00") {
		t.Fatalf("reply = %+v", out)
	}
}

func TestAdvisorChatPidgin(t *testing.T) {
	d := advisorTestDeps(t)
	rr := httptest.NewRecorder()
	d.advisorChat(rr, advisorReq(t, http.MethodPost,
		`{"text":"wetin dey my account balance?"}`, memberClaims("m-1")))
	if rr.Code != 200 {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out advisorReply
	_ = json.NewDecoder(rr.Body).Decode(&out)
	if out.Lang != "pcm" || !strings.Contains(out.Text, "na ₦70,000.00") {
		t.Fatalf("reply = %+v", out)
	}
}

func TestAdvisorChatOtherMemberForbidden(t *testing.T) {
	d := advisorTestDeps(t)
	rr := httptest.NewRecorder()
	d.advisorChat(rr, advisorReq(t, http.MethodPost,
		`{"member_id":"m-1","text":"balance"}`, memberClaims("m-2")))
	if rr.Code != 403 {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
}

func TestAdvisorChatStaffNeedsMemberID(t *testing.T) {
	d := advisorTestDeps(t)
	rr := httptest.NewRecorder()
	d.advisorChat(rr, advisorReq(t, http.MethodPost, `{"text":"balance"}`, staffClaims()))
	if rr.Code != 400 {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	d.advisorChat(rr, advisorReq(t, http.MethodPost,
		`{"member_id":"m-1","text":"balance"}`, staffClaims()))
	if rr.Code != 200 {
		t.Fatalf("staff status = %d (%s)", rr.Code, rr.Body.String())
	}
}

func TestAdvisorChatValidation(t *testing.T) {
	d := advisorTestDeps(t)
	rr := httptest.NewRecorder()
	d.advisorChat(rr, advisorReq(t, http.MethodPost, `{"text":""}`, memberClaims("m-1")))
	if rr.Code != 400 {
		t.Fatalf("status = %d", rr.Code)
	}
	rr = httptest.NewRecorder()
	d.advisorChat(rr, advisorReq(t, http.MethodPost, `{"text":"hi"}`, nil))
	if rr.Code != 401 {
		t.Fatalf("unauthenticated status = %d", rr.Code)
	}
}

func TestAdvisorVoiceProviderUnset(t *testing.T) {
	d := advisorTestDeps(t) // ADVISOR_NLU_URL unset → voice fails closed
	rr := httptest.NewRecorder()
	d.advisorVoice(rr, advisorReq(t, http.MethodPost,
		`{"audio_b64":"QUJD"}`, memberClaims("m-1")))
	if rr.Code != 503 || !strings.Contains(rr.Body.String(), "VOICE_PROVIDER_UNSET") {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	d.advisorVoice(rr, advisorReq(t, http.MethodPost, `{}`, memberClaims("m-1")))
	if rr.Code != 400 {
		t.Fatalf("empty audio status = %d", rr.Code)
	}
}

// TestAdvisorVoiceEndToEnd runs the voice path against a fake sidecar
// (httptest) that transcribes and advises.
func TestAdvisorVoiceEndToEnd(t *testing.T) {
	sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/transcribe":
			w.Write([]byte(`{"text":"what is my balance","lang":"en","confidence":0.9}`))
		case "/advise":
			w.Write([]byte(`{"intent":"balance_inquiry","lang":"en","slots":{},"reply_template_key":"balance_inquiry.en"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer sidecar.Close()

	d := advisorTestDeps(t)
	t.Setenv("ADVISOR_NLU_URL", sidecar.URL)
	d.wireAdvisor()
	t.Cleanup(func() { advisorEngine = nil })

	rr := httptest.NewRecorder()
	d.advisorVoice(rr, advisorReq(t, http.MethodPost,
		`{"audio_b64":"QUJD"}`, memberClaims("m-1")))
	if rr.Code != 200 {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
	var out advisorReply
	if err := json.NewDecoder(rr.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Intent != "balance_inquiry" || !strings.Contains(out.Text, "₦70,000.00") {
		t.Fatalf("reply = %+v", out)
	}
	if out.AudioB64 != "" { // ADVISOR_TTS_URL unset → no audio
		t.Fatalf("unexpected audio %q", out.AudioB64)
	}
}

func TestAdvisorUnconfigured(t *testing.T) {
	_ = newTestDeps()
	advisorEngine = nil
	d := &deps{}
	rr := httptest.NewRecorder()
	d.advisorChat(rr, advisorReq(t, http.MethodPost, `{"text":"hi"}`, memberClaims("m-1")))
	if rr.Code != 503 || !strings.Contains(rr.Body.String(), "ADVISOR_UNCONFIGURED") {
		t.Fatalf("status = %d (%s)", rr.Code, rr.Body.String())
	}
}
