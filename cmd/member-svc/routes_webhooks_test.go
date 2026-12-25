package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/store"
	"github.com/munisp/pfaengine/internal/vendors"
)

// stubWebhookSecret installs a test webhook secret and restores it.
func stubWebhookSecret(t *testing.T, secret string) {
	t.Helper()
	prev := instantRailWebhookSecret
	instantRailWebhookSecret = func() []byte { return []byte(secret) }
	t.Cleanup(func() { instantRailWebhookSecret = prev })
}

// signedWebhook posts one instant-rail settlement event with a valid
// signature over the exact body bytes.
func signedWebhook(t *testing.T, h http.Handler, secret, body string, sign bool) (int, map[string]any) {
	t.Helper()
	hdr := map[string]string{"Content-Type": "application/json"}
	if sign {
		hdr[vendors.InstantRailSignatureHeader] = vendors.SignInstantRailEvent([]byte(secret), []byte(body))
	}
	rr := doHdr(t, h, http.MethodPost, "/api/v1/webhooks/instant-rails", "t1", body, hdr)
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

func settledBody(eventID, reference string, amountKobo int64) string {
	return `{"event_id":"` + eventID + `","type":"topup.settled","reference":"` + reference +
		`","amount_kobo":` + jsonNumber(amountKobo) +
		`,"status":"CONFIRMED","settled_at":"` + time.Date(2026, 1, 2, 9, 5, 0, 0, time.UTC).Format(time.RFC3339) + `"}`
}

func jsonNumber(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// initiatePendingTopup creates a member and initiates one PENDING paystack
// top-up, returning member id + rail reference. nin must be unique per
// member (KYC duplicate detection).
func initiatePendingTopup(t *testing.T, h http.Handler, amountKobo int64, nin string) (string, string) {
	t.Helper()
	memberID := onboardMemberC(t, h,
		`{"full_name":"Hook Test","dob":"1992-01-01","nin":"`+nin+`","phone":"+2348000000011"}`)
	rr := doHdr(t, h, http.MethodPost, "/api/v1/contributions/instant", "t1",
		`{"member_id":"`+memberID+`","amount_kobo":`+jsonNumber(amountKobo)+`,"rail":"paystack"}`,
		map[string]string{"X-Actor": memberID})
	if rr.Code != 201 {
		t.Fatalf("initiate status = %d (%s)", rr.Code, rr.Body.String())
	}
	return memberID, decodeInstant(t, rr.Body.Bytes()).Reference
}

func TestInstantRailWebhookConfirmsAndCredits(t *testing.T) {
	const secret = "test-webhook-secret"
	paystack := &fakeRail{name: "paystack", resp: vendors.RailResponse{AuthorizationURL: "https://checkout.paystack.com/x"}}
	stubRails(t, map[string]vendors.Rail{"paystack": paystack})
	stubWebhookSecret(t, secret)
	d := newTestDeps()
	h := d.handler()
	memberID, ref := initiatePendingTopup(t, h, 250000, "12345678910")

	// Unsigned callback → 401.
	if code, _ := signedWebhook(t, h, secret, settledBody("evt-0", ref, 250000), false); code != http.StatusUnauthorized {
		t.Fatalf("unsigned code = %d, want 401", code)
	}
	// Mis-signed callback → 401.
	hdr := map[string]string{vendors.InstantRailSignatureHeader: "sha256=0000000000000000000000000000000000000000000000000000000000000000"}
	if rr := doHdr(t, h, http.MethodPost, "/api/v1/webhooks/instant-rails", "t1", settledBody("evt-0", ref, 250000), hdr); rr.Code != http.StatusUnauthorized {
		t.Fatalf("mis-signed code = %d, want 401", rr.Code)
	}

	// Valid settlement → 200 CONFIRMED + ledger credit posted.
	code, out := signedWebhook(t, h, secret, settledBody("evt-1", ref, 250000), true)
	if code != http.StatusOK || out["status"] != "CONFIRMED" || out["ledger_posted"] != true {
		t.Fatalf("confirm: code=%d out=%v", code, out)
	}
	if got := d.ledger.Balance(rsaAccount(memberID)); int64(got) != 250000 {
		t.Fatalf("member RSA balance = %d, want 250000", got)
	}
	// Store state flipped.
	if tp, ok := instantTopups.ByReference(ref); !ok || tp.Status != contribution.InstantConfirmed {
		t.Fatalf("store top-up = %+v, %v", tp, ok)
	}

	// Replay of the same event id: duplicate no-op, NO double credit.
	code, out = signedWebhook(t, h, secret, settledBody("evt-1", ref, 250000), true)
	if code != http.StatusOK || out["status"] != "DUPLICATE" {
		t.Fatalf("replay: code=%d out=%v", code, out)
	}
	if got := d.ledger.Balance(rsaAccount(memberID)); int64(got) != 250000 {
		t.Fatalf("replay double-credited: balance = %d", got)
	}

	// Amount mismatch on a fresh top-up: 409, nothing applied.
	_, ref2 := initiatePendingTopup(t, h, 100000, "12345678911")
	if code, _ := signedWebhook(t, h, secret, settledBody("evt-2", ref2, 999999), true); code != http.StatusConflict {
		t.Fatalf("mismatch code = %d, want 409", code)
	}
	// Unknown reference: 404 (retryable by the rail).
	if code, _ := signedWebhook(t, h, secret, settledBody("evt-3", "inst-nope", 100), true); code != http.StatusNotFound {
		t.Fatalf("unknown ref code = %d, want 404", code)
	}
	// Malformed event (bad status for type): 400.
	if code, _ := signedWebhook(t, h, secret,
		`{"event_id":"evt-4","type":"topup.settled","reference":"`+ref2+`","amount_kobo":100000,"status":"FAILED","settled_at":"2026-01-02T09:05:00Z"}`, true); code != http.StatusBadRequest {
		t.Fatalf("bad event code = %d, want 400", code)
	}
}

func TestInstantRailWebhookFailedEvent(t *testing.T) {
	const secret = "test-webhook-secret"
	paystack := &fakeRail{name: "paystack", resp: vendors.RailResponse{AuthorizationURL: "https://checkout.paystack.com/x"}}
	stubRails(t, map[string]vendors.Rail{"paystack": paystack})
	stubWebhookSecret(t, secret)
	d := newTestDeps()
	h := d.handler()
	memberID, ref := initiatePendingTopup(t, h, 50000, "12345678912")

	body := `{"event_id":"evt-f1","type":"topup.failed","reference":"` + ref +
		`","amount_kobo":50000,"status":"FAILED","reason":"card declined","settled_at":"2026-01-02T09:05:00Z"}`
	code, out := signedWebhook(t, h, secret, body, true)
	if code != http.StatusOK || out["status"] != "FAILED" || out["ledger_posted"] != false {
		t.Fatalf("fail event: code=%d out=%v", code, out)
	}
	if got := d.ledger.Balance(rsaAccount(memberID)); int64(got) != 0 {
		t.Fatalf("FAILED event must post nothing: balance = %d", got)
	}
	// A later CONFIRMED event contradicts the terminal failure: 409.
	if code, _ := signedWebhook(t, h, secret, settledBody("evt-f2", ref, 50000), true); code != http.StatusConflict {
		t.Fatalf("confirm-after-fail code = %d, want 409", code)
	}
}

func TestInstantRailWebhookUnconfiguredSecretFailsClosed(t *testing.T) {
	stubWebhookSecret(t, "")
	h := newTestDeps().handler()
	code, _ := signedWebhook(t, h, "", settledBody("evt-1", "inst-x", 100), false)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured code = %d, want 503", code)
	}
}

// TestInstantRailWebhookSettlesPreRestartTopup is the Wave-11 (Track A)
// regression: a top-up initiated before a service restart settles via
// the signed webhook afterwards. The "pre-restart" PENDING row is
// pre-seeded directly into the durable repo; a FRESH InstantStore
// (simulating the restarted process) rehydrates it via Restore; the
// webhook then confirms it — 200 CONFIRMED and the member-RSA credit
// posts (previously this was 404 UNKNOWN_REFERENCE and the money rode
// the recon fallback). Live-DB: gated on TEST_DATABASE_URL.
func TestInstantRailWebhookSettlesPreRestartTopup(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := store.NewInstantRepo(db)
	// Unique reference + idempotency key per run (nanosecond timestamp)
	// — no cleanup needed.
	suffix := time.Now().Format("20060102150405.000000000")
	ref := "inst-prerestart-" + suffix

	const secret = "test-webhook-secret"
	stubWebhookSecret(t, secret)
	memberID := "p-prerestart"
	amount := money.NGN(1250)

	// Pre-seed the "pre-restart" PENDING row (what Wave-9 initiation
	// would have written through before the process died).
	pre := contribution.InstantRecord{
		Topup: contribution.InstantTopup{
			Reference: ref, TenantID: "t1", MemberID: memberID,
			Rail: "paystack", Amount: amount, Status: contribution.InstantPending,
			InitiatedAt: time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC),
		},
		IdempotencyKey: "pre-restart-key-" + suffix,
	}
	if err := repo.Save(ctx, pre); err != nil {
		t.Fatal(err)
	}

	// Simulated restart: swap in a FRESH store, attach the durable repo
	// and rehydrate tenant t1 (the main.go boot path).
	prevStore := instantTopups
	instantTopups = contribution.NewInstantStore()
	t.Cleanup(func() { instantTopups = prevStore })
	instantTopups.AttachRepo(repo)
	if err := instantTopups.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}

	d := newTestDeps()
	h := d.handler()

	// The settlement webhook for the pre-restart top-up now applies:
	// 200 CONFIRMED + the member-RSA credit posts.
	evtID := "evt-pre-1-" + suffix
	code, out := signedWebhook(t, h, secret, settledBody(evtID, ref, int64(amount)), true)
	if code != http.StatusOK || out["status"] != "CONFIRMED" || out["ledger_posted"] != true {
		t.Fatalf("pre-restart confirm: code=%d out=%v", code, out)
	}
	if got := d.ledger.Balance(rsaAccount(memberID)); int64(got) != int64(amount) {
		t.Fatalf("member RSA balance = %d, want %d", got, amount)
	}
	// Terminal state durable: a replay after ANOTHER restart is a
	// duplicate no-op (the event id restored as the replay anchor).
	restarted := contribution.NewInstantStore()
	restarted.AttachRepo(repo)
	if err := restarted.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if _, res := restarted.Settle(evtID, ref, amount, contribution.InstantConfirmed, "", time.Now().UTC()); res != contribution.ConfirmDuplicate {
		t.Fatalf("post-restore replay = %s", res)
	}
}
