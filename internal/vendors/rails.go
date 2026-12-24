package vendors

// rails.go — G9: instant PPP/VC top-up collection rails.
//
// Three Nigerian collection rails behind one seam (Rail):
//
//	paystack — Paystack transaction/initialize → hosted checkout URL
//	           (card/bank-transfer/USSD rendered by Paystack).
//	opay     — OPay cashier order create with the USSD pay channel →
//	           a dialable USSD code (OPay's mass-market channel).
//	nip      — NIBSS Instant Payment: a dynamic bank-transfer instruction
//	           (dedicated collection account + deterministic session id
//	           for tracking); no HTTP call, the member completes the
//	           transfer from their own bank app.
//
// All adapters are env-configured and FAIL CLOSED: a rail with missing
// credentials is simply not registered (see Env.Rails / FromEnv), and the
// HTTP layer answers 503 RAIL_UNCONFIGURED — never a mock success.
//
// Confirmation is dual-path: the rail returns a PENDING instruction and
// settlement lands on the existing recon flow (custodian statement lines
// matched against the rail reference / NIP session id — the fallback),
// or arrives earlier on the signed instant-rail webhook (see webhooks.go:
// HMAC-SHA256 over the raw body, event-id idempotent).
//
// The HTTP seam (Doer) makes every adapter unit-testable without network.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// Rail names (the API's `rail` values).
const (
	RailPaystack = "paystack"
	RailOPay     = "opay"
	RailNIP      = "nip"
)

// Default rail base URLs (overridable via *_BASE_URL for sandbox).
const (
	DefaultPaystackBaseURL = "https://api.paystack.co"
	DefaultOPayBaseURL     = "https://api.opaycheckout.com"
)

var (
	ErrRailHTTP  = errors.New("vendors: rail upstream error")
	ErrRailReply = errors.New("vendors: rail returned no usable instruction")
)

// Doer is the HTTP seam (satisfied by *http.Client).
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// RailRequest is one instant top-up initiation.
type RailRequest struct {
	Reference string     `json:"reference"` // idempotency/recon anchor
	Amount    money.Kobo `json:"amount_kobo"`
	MemberID  string     `json:"member_id"`
	Email     string     `json:"email,omitempty"` // Paystack requires an email; defaulted upstream
}

// NIPInstruction is the bank-transfer instruction for the NIP rail.
type NIPInstruction struct {
	BankName      string     `json:"bank_name"`
	BankCode      string     `json:"bank_code"`
	AccountNumber string     `json:"account_number"`
	AccountName   string     `json:"account_name"`
	Amount        money.Kobo `json:"amount_kobo"`
	// SessionID is the deterministic NIBSS-style tracking token derived
	// from the top-up reference; the member's transfer narration carries
	// it and recon matches on it.
	SessionID string `json:"session_id"`
	Note      string `json:"note"`
}

// RailResponse is the instruction the member completes. Exactly one of
// AuthorizationURL / USSDCode / NIP is set, per rail.
type RailResponse struct {
	Reference        string          `json:"reference"`
	AuthorizationURL string          `json:"authorization_url,omitempty"`
	USSDCode         string          `json:"ussd_code,omitempty"`
	NIP              *NIPInstruction `json:"nip_instruction,omitempty"`
}

// Rail is one instant collection rail.
type Rail interface {
	Name() string
	Initiate(ctx context.Context, req RailRequest) (RailResponse, error)
}

func httpClient(d Doer) Doer {
	if d != nil {
		return d
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// Rails returns the fully-configured instant collection rails keyed by
// rail name. Absent credentials leave the rail unregistered (fail-closed);
// partial configuration is reported in Env.Warnings by FromEnv.
func (e Env) Rails() map[string]Rail {
	out := map[string]Rail{}
	if e.Paystack != nil {
		out[RailPaystack] = e.Paystack
	}
	if e.OPay != nil {
		out[RailOPay] = e.OPay
	}
	if e.NIP != nil {
		out[RailNIP] = e.NIP
	}
	return out
}

// ---- Paystack (transaction/initialize → hosted checkout URL) ----

// Paystack initializes hosted-checkout transactions (card, bank transfer
// or USSD rendered by Paystack's checkout) for instant VC/PPP top-ups.
type Paystack struct {
	SecretKey string
	BaseURL   string // DefaultPaystackBaseURL
	HTTP      Doer
}

func (p *Paystack) Name() string { return RailPaystack }

type paystackInitializeReply struct {
	Status bool `json:"status"`
	Data   struct {
		AuthorizationURL string `json:"authorization_url"`
		Reference        string `json:"reference"`
	} `json:"data"`
}

// Initiate calls POST {BaseURL}/transaction/initialize. Amounts are sent
// in kobo, Paystack's native minor unit for NGN.
func (p *Paystack) Initiate(ctx context.Context, req RailRequest) (RailResponse, error) {
	body, _ := json.Marshal(map[string]any{
		"reference": req.Reference,
		"amount":    int64(req.Amount),
		"email":     req.Email,
		"metadata":  map[string]string{"member_id": req.MemberID, "kind": "instant_vc_topup"},
	})
	r, err := http.NewRequestWithContext(ctx, "POST", p.BaseURL+"/transaction/initialize", bytes.NewReader(body))
	if err != nil {
		return RailResponse{}, err
	}
	r.Header.Set("Authorization", "Bearer "+p.SecretKey)
	r.Header.Set("Content-Type", "application/json")
	resp, err := httpClient(p.HTTP).Do(r)
	if err != nil {
		return RailResponse{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return RailResponse{}, fmt.Errorf("%w: paystack: %s", ErrRailHTTP, resp.Status)
	}
	var out paystackInitializeReply
	if err := json.Unmarshal(raw, &out); err != nil || out.Data.AuthorizationURL == "" {
		return RailResponse{}, ErrRailReply
	}
	return RailResponse{Reference: out.Data.Reference, AuthorizationURL: out.Data.AuthorizationURL}, nil
}

// ---- OPay (cashier order create → USSD code) ----

// OPay creates cashier orders on OPay's USSD pay channel — the mass-market
// path for informal-sector savers without data. Requests are signed per
// OPay's HMAC-SHA512 convention (hex HMAC of the exact request body with
// the merchant private key, sent as the Authorization bearer token).
type OPay struct {
	MerchantID string
	SecretKey  string // merchant private key
	BaseURL    string // DefaultOPayBaseURL
	HTTP       Doer
}

func (o *OPay) Name() string { return RailOPay }

type opayCreateReply struct {
	Code string `json:"code"`
	Data struct {
		Reference string `json:"reference"`
		OrderNo   string `json:"orderNo"`
		USSDCode  string `json:"ussdCode"`
		USSDBank  string `json:"ussdBank"`
	} `json:"data"`
}

// Initiate calls POST {BaseURL}/api/v1/payment/create with the USSD pay
// channel. OPay amounts are major-unit strings, so the kobo amount is
// rendered as naira with 2dp.
func (o *OPay) Initiate(ctx context.Context, req RailRequest) (RailResponse, error) {
	body, _ := json.Marshal(map[string]any{
		"reference": req.Reference,
		"country":   "NG",
		"amount":    map[string]string{"total": fmt.Sprintf("%.2f", float64(req.Amount)/100), "currency": "NGN"},
		"payMethod": "USSD",
		"userInfo":  map[string]string{"userId": req.MemberID, "userEmail": req.Email},
	})
	r, err := http.NewRequestWithContext(ctx, "POST", o.BaseURL+"/api/v1/payment/create", bytes.NewReader(body))
	if err != nil {
		return RailResponse{}, err
	}
	mac := hmac.New(sha512.New, []byte(o.SecretKey))
	mac.Write(body)
	r.Header.Set("Authorization", "Bearer "+o.MerchantID+":"+hex.EncodeToString(mac.Sum(nil)))
	r.Header.Set("MerchantId", o.MerchantID)
	r.Header.Set("Content-Type", "application/json")
	resp, err := httpClient(o.HTTP).Do(r)
	if err != nil {
		return RailResponse{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return RailResponse{}, fmt.Errorf("%w: opay: %s", ErrRailHTTP, resp.Status)
	}
	var out opayCreateReply
	if err := json.Unmarshal(raw, &out); err != nil || out.Data.USSDCode == "" {
		return RailResponse{}, ErrRailReply
	}
	return RailResponse{Reference: out.Data.Reference, USSDCode: out.Data.USSDCode}, nil
}

// ---- NIP (NIBSS Instant Payment instruction; no HTTP call) ----

// NIP issues a dynamic bank-transfer instruction against the PFA's
// dedicated NIP collection account. The member transfers the exact amount
// from any Nigerian bank app; NIBSS settles instantly and the credit lands
// on the custodian statement where recon matches the session id.
type NIP struct {
	BankCode      string // NIBSS bank code of the collection account
	BankName      string
	AccountNumber string // 10-digit NUBAN collection account
	AccountName   string
}

func (n *NIP) Name() string { return RailNIP }

// NIPSessionID derives the deterministic tracking session id for a top-up
// reference: a 30-digit NIBSS-style token folded from SHA-256(reference).
// The same reference always yields the same session id (idempotency and
// recon anchor), with no per-call randomness to lose on retry.
func NIPSessionID(reference string) string {
	sum := sha256.Sum256([]byte("nip-session:" + reference))
	out := make([]byte, 0, 30)
	for _, b := range sum {
		out = append(out, '0'+b/100, '0'+(b/10)%10)
		if len(out) == 30 {
			break
		}
	}
	return string(out)
}

// Initiate builds the transfer instruction. No network: the member's own
// bank app is the transport; this PFA never moves the money itself.
func (n *NIP) Initiate(_ context.Context, req RailRequest) (RailResponse, error) {
	return RailResponse{
		Reference: req.Reference,
		NIP: &NIPInstruction{
			BankName:      n.BankName,
			BankCode:      n.BankCode,
			AccountNumber: n.AccountNumber,
			AccountName:   n.AccountName,
			Amount:        req.Amount,
			SessionID:     NIPSessionID(req.Reference),
			Note:          "Transfer the exact amount from any bank app; quote the session id as narration. NIBSS settles instantly.",
		},
	}, nil
}
