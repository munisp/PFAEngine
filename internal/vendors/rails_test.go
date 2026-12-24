package vendors

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/money"
)

// fakeDoer stubs the HTTP seam — no network in unit tests.
type fakeDoer struct {
	t       *testing.T
	status  int
	body    string
	err     error
	lastReq *http.Request
	lastBod string
}

func (f *fakeDoer) Do(r *http.Request) (*http.Response, error) {
	f.lastReq = r
	if r.Body != nil {
		raw, _ := io.ReadAll(r.Body)
		f.lastBod = string(raw)
	}
	if f.err != nil {
		return nil, f.err
	}
	return &http.Response{
		StatusCode: f.status, Status: http.StatusText(f.status),
		Body: io.NopCloser(strings.NewReader(f.body)),
	}, nil
}

func TestPaystackInitiate(t *testing.T) {
	fake := &fakeDoer{t: t, status: 200, body: `{"status":true,"data":{"authorization_url":"https://checkout.paystack.com/abc","reference":"inst-1"}}`}
	p := &Paystack{SecretKey: "sk_test", BaseURL: DefaultPaystackBaseURL, HTTP: fake}
	out, err := p.Initiate(context.Background(), RailRequest{
		Reference: "inst-1", Amount: money.NGN(2500), MemberID: "m1", Email: "m1@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Reference != "inst-1" || out.AuthorizationURL != "https://checkout.paystack.com/abc" {
		t.Fatalf("response = %+v", out)
	}
	if out.USSDCode != "" || out.NIP != nil {
		t.Fatalf("paystack must only return an authorization url: %+v", out)
	}
	if !strings.Contains(fake.lastBod, `"amount":250000`) {
		t.Fatalf("amount must be kobo: %s", fake.lastBod)
	}
	if got := fake.lastReq.Header.Get("Authorization"); got != "Bearer sk_test" {
		t.Fatalf("auth header = %q", got)
	}
}

func TestPaystackFailClosedOnError(t *testing.T) {
	p := &Paystack{SecretKey: "sk", BaseURL: DefaultPaystackBaseURL,
		HTTP: &fakeDoer{t: t, status: 502, body: "bad gateway"}}
	if _, err := p.Initiate(context.Background(), RailRequest{Reference: "r", Amount: 100}); !errors.Is(err, ErrRailHTTP) {
		t.Fatalf("err = %v, want ErrRailHTTP", err)
	}
	p.HTTP = &fakeDoer{t: t, status: 200, body: `{"status":false}`}
	if _, err := p.Initiate(context.Background(), RailRequest{Reference: "r", Amount: 100}); !errors.Is(err, ErrRailReply) {
		t.Fatalf("err = %v, want ErrRailReply", err)
	}
	p.HTTP = &fakeDoer{t: t, err: errors.New("dial fail")}
	if _, err := p.Initiate(context.Background(), RailRequest{Reference: "r", Amount: 100}); err == nil {
		t.Fatal("want dial error")
	}
}

func TestOPayInitiate(t *testing.T) {
	fake := &fakeDoer{t: t, status: 200, body: `{"code":"00000","message":"SUCCESS","data":{"reference":"inst-2","orderNo":"OP123","ussdCode":"*737*50*2500*8192#","ussdBank":"GTB"}}`}
	o := &OPay{MerchantID: "M123", SecretKey: "opay-key", BaseURL: DefaultOPayBaseURL, HTTP: fake}
	out, err := o.Initiate(context.Background(), RailRequest{
		Reference: "inst-2", Amount: money.NGN(2500), MemberID: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.USSDCode != "*737*50*2500*8192#" || out.Reference != "inst-2" {
		t.Fatalf("response = %+v", out)
	}
	if out.AuthorizationURL != "" || out.NIP != nil {
		t.Fatalf("opay must only return a ussd code: %+v", out)
	}
	// Naira major-unit rendering + HMAC auth header are present.
	if !strings.Contains(fake.lastBod, `"total":"2500.00"`) {
		t.Fatalf("amount must be naira 2dp: %s", fake.lastBod)
	}
	if got := fake.lastReq.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer M123:") {
		t.Fatalf("auth header = %q", got)
	}
}

func TestOPayFailClosedOnError(t *testing.T) {
	o := &OPay{MerchantID: "M", SecretKey: "k", BaseURL: DefaultOPayBaseURL,
		HTTP: &fakeDoer{t: t, status: 200, body: `{"code":"10001","data":{}}`}}
	if _, err := o.Initiate(context.Background(), RailRequest{Reference: "r", Amount: 100}); !errors.Is(err, ErrRailReply) {
		t.Fatalf("err = %v, want ErrRailReply", err)
	}
}

func TestNIPInitiate(t *testing.T) {
	n := &NIP{BankCode: "999", BankName: "Test Custodian", AccountNumber: "0123456789", AccountName: "PFA NIP collection"}
	out, err := n.Initiate(context.Background(), RailRequest{Reference: "inst-3", Amount: money.NGN(1000), MemberID: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	if out.NIP == nil || out.AuthorizationURL != "" || out.USSDCode != "" {
		t.Fatalf("nip must only return an instruction: %+v", out)
	}
	if out.NIP.AccountNumber != "0123456789" || out.NIP.Amount != money.NGN(1000) {
		t.Fatalf("instruction = %+v", out.NIP)
	}
	if len(out.NIP.SessionID) != 30 {
		t.Fatalf("session id = %q (len %d)", out.NIP.SessionID, len(out.NIP.SessionID))
	}
	// Deterministic: same reference → same session id.
	again, _ := n.Initiate(context.Background(), RailRequest{Reference: "inst-3", Amount: money.NGN(1000), MemberID: "m1"})
	if again.NIP.SessionID != out.NIP.SessionID {
		t.Fatal("session id not deterministic")
	}
	other, _ := n.Initiate(context.Background(), RailRequest{Reference: "inst-4", Amount: money.NGN(1000), MemberID: "m1"})
	if other.NIP.SessionID == out.NIP.SessionID {
		t.Fatal("distinct references must not collide")
	}
}

func TestRailsFromEnv(t *testing.T) {
	// Fully configured.
	t.Setenv("PAYSTACK_SECRET_KEY", "sk")
	t.Setenv("OPAY_MERCHANT_ID", "M")
	t.Setenv("OPAY_SECRET_KEY", "k")
	t.Setenv("NIP_ACCOUNT_NUMBER", "0123456789")
	t.Setenv("NIP_BANK_CODE", "999")
	e := FromEnv()
	rails := e.Rails()
	if len(rails) != 3 {
		t.Fatalf("rails = %v", rails)
	}
	for _, name := range []string{RailPaystack, RailOPay, RailNIP} {
		if _, ok := rails[name]; !ok {
			t.Fatalf("rail %s missing", name)
		}
	}

	// Partial OPay config fails closed with a warning, no adapter.
	t.Setenv("OPAY_SECRET_KEY", "")
	e = FromEnv()
	if e.OPay != nil {
		t.Fatal("partial opay config must fail closed")
	}
	found := false
	for _, w := range e.Warnings {
		if strings.Contains(w, "opay") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing opay warning: %v", e.Warnings)
	}
	if len(e.Rails()) != 2 {
		t.Fatalf("rails = %v", e.Rails())
	}
}

func TestRailsUnconfiguredByDefault(t *testing.T) {
	e := Env{}
	if len(e.Rails()) != 0 {
		t.Fatal("zero Env must register no rails")
	}
}
