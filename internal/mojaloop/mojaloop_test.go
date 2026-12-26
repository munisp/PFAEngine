package mojaloop_test

// Wave 18 engine tests: full state-machine coverage with ledger
// postings asserted against the real ledger engine behind
// ledgerswitch.PostgresBackend (the default backend; dual mode shares
// the same Backend contract).

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/mojaloop"
	"github.com/munisp/pfaengine/internal/money"
)

// --- fakes ----------------------------------------------------------------

type fakeResolver struct {
	parties map[string]mojaloop.Party // RSA PIN -> party
}

func (f fakeResolver) ResolveRSA(_ context.Context, tenant, pin string) (mojaloop.Party, error) {
	p, ok := f.parties[tenant+"|"+pin]
	if !ok {
		return mojaloop.Party{}, fmt.Errorf("%w: %s", mojaloop.ErrPartyNotFound, pin)
	}
	return p, nil
}

func (f fakeResolver) ResolveParty(_ context.Context, tenant, idType, idValue string) (mojaloop.Party, error) {
	for key, p := range f.parties {
		if strings.HasPrefix(key, tenant+"|") && p.IDType == idType && p.IDValue == idValue {
			return p, nil
		}
	}
	return mojaloop.Party{}, fmt.Errorf("%w: %s %s", mojaloop.ErrPartyNotFound, idType, idValue)
}

// memRepo is the in-memory Repo fake (write-through assertions +
// DB-wins restore seeding).
type memRepo struct {
	mu       sync.Mutex
	rows     map[string]mojaloop.Transfer
	bulkRows map[string]mojaloop.BulkRecord
	txnRows  map[string]mojaloop.TxnRequest
}

func newMemRepo() *memRepo {
	return &memRepo{
		rows:     map[string]mojaloop.Transfer{},
		bulkRows: map[string]mojaloop.BulkRecord{},
		txnRows:  map[string]mojaloop.TxnRequest{},
	}
}

func key(tenant, id string) string { return tenant + "|" + id }

func (r *memRepo) Upsert(_ context.Context, t mojaloop.Transfer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.rows[key(t.TenantID, t.TransferID)]; ok && existing.State.Terminal() {
		return nil // guarded: never resurrect terminal (mirrors the SQL)
	}
	r.rows[key(t.TenantID, t.TransferID)] = t
	return nil
}

func (r *memRepo) Get(_ context.Context, tenant, id string) (mojaloop.Transfer, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.rows[key(tenant, id)]
	return t, ok, nil
}

func (r *memRepo) ListByTenant(_ context.Context, tenant string) ([]mojaloop.Transfer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []mojaloop.Transfer
	for k, t := range r.rows {
		if strings.HasPrefix(k, tenant+"|") {
			out = append(out, t)
		}
	}
	return out, nil
}

func (r *memRepo) MarkState(_ context.Context, tenant, id string, from []mojaloop.State, to mojaloop.State) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := key(tenant, id)
	t, ok := r.rows[k]
	if !ok || t.State.Terminal() {
		return false, nil
	}
	if len(from) > 0 {
		match := false
		for _, s := range from {
			if t.State == s {
				match = true
			}
		}
		if !match {
			return false, nil
		}
	}
	t.State = to
	r.rows[k] = t
	return true, nil
}

// --- Wave 20: bulk + txn-request fake state (mirrors the SQL guards) ---

func (r *memRepo) bulkMaps() {
	if r.bulkRows == nil {
		r.bulkRows = map[string]mojaloop.BulkRecord{}
	}
	if r.txnRows == nil {
		r.txnRows = map[string]mojaloop.TxnRequest{}
	}
}

func (r *memRepo) BulkUpsert(_ context.Context, b mojaloop.BulkRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bulkMaps()
	k := key(b.TenantID, b.BulkTransferID)
	if existing, ok := r.bulkRows[k]; ok && existing.State.Terminal() {
		return nil // guarded: never resurrect terminal (mirrors the SQL)
	}
	r.bulkRows[k] = b
	return nil
}

func (r *memRepo) BulkGet(_ context.Context, tenant, id string) (mojaloop.BulkRecord, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bulkMaps()
	b, ok := r.bulkRows[key(tenant, id)]
	return b, ok, nil
}

func (r *memRepo) BulkListByTenant(_ context.Context, tenant string) ([]mojaloop.BulkRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bulkMaps()
	var out []mojaloop.BulkRecord
	for k, b := range r.bulkRows {
		if strings.HasPrefix(k, tenant+"|") {
			out = append(out, b)
		}
	}
	return out, nil
}

func (r *memRepo) BulkMarkState(_ context.Context, tenant, id string, from, to mojaloop.BulkState) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bulkMaps()
	k := key(tenant, id)
	b, ok := r.bulkRows[k]
	if !ok || b.State != from || b.State.Terminal() {
		return false, nil
	}
	b.State = to
	r.bulkRows[k] = b
	return true, nil
}

func (r *memRepo) TxnUpsert(_ context.Context, tr mojaloop.TxnRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bulkMaps()
	k := key(tr.TenantID, tr.TxnRequestID)
	if existing, ok := r.txnRows[k]; ok && existing.State.Terminal() {
		return nil // guarded: never resurrect terminal (mirrors the SQL)
	}
	r.txnRows[k] = tr
	return nil
}

func (r *memRepo) TxnGet(_ context.Context, tenant, id string) (mojaloop.TxnRequest, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bulkMaps()
	tr, ok := r.txnRows[key(tenant, id)]
	return tr, ok, nil
}

func (r *memRepo) TxnListByTenant(_ context.Context, tenant string) ([]mojaloop.TxnRequest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bulkMaps()
	var out []mojaloop.TxnRequest
	for k, tr := range r.txnRows {
		if strings.HasPrefix(k, tenant+"|") {
			out = append(out, tr)
		}
	}
	return out, nil
}

func (r *memRepo) TxnMarkState(_ context.Context, tenant, id string, from, to mojaloop.TxnState) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bulkMaps()
	k := key(tenant, id)
	tr, ok := r.txnRows[k]
	if !ok || tr.State != from || tr.State.Terminal() {
		return false, nil
	}
	tr.State = to
	r.txnRows[k] = tr
	return true, nil
}

// recordHubClient is a HubClient that accepts the POST but delivers no
// callback (the test drives the callback transitions explicitly).
type recordHubClient struct {
	mu       sync.Mutex
	requests []mojaloop.TransferRequest
	bulks    []mojaloop.BulkTransferRequest
	err      error
}

func (h *recordHubClient) PostTransfer(_ context.Context, tr mojaloop.TransferRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, tr)
	return h.err
}

func (h *recordHubClient) PostBulkTransfer(_ context.Context, br mojaloop.BulkTransferRequest) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.bulks = append(h.bulks, br)
	return h.err
}

// --- harness --------------------------------------------------------------

func newEngine(t *testing.T, opts ...mojaloop.Option) (*mojaloop.Engine, *ledger.Ledger) {
	t.Helper()
	l := ledger.New()
	backend := ledgerswitch.PostgresBackend{Engine: l}
	base := []mojaloop.Option{mojaloop.WithResolver(fakeResolver{parties: map[string]mojaloop.Party{
		"t1|PEN123": {IDType: "MSISDN", IDValue: "2348012345678", DisplayName: "Ada", RSAPIN: "PEN123", MemberID: "prs-1", Active: true},
		"t1|PEN999": {IDType: "PERSONAL", IDValue: "PEN999", DisplayName: "Old", RSAPIN: "PEN999", MemberID: "prs-9", Active: false},
	}})}
	eng, err := mojaloop.New(mojaloop.Config{DFSPID: "pfa1"}, backend, append(base, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !eng.Simulator() {
		t.Fatal("expected simulator mode without MOJALOOP_HUB_URL")
	}
	return eng, l
}

func refs(l *ledger.Ledger, prefix string) []string {
	var out []string
	for _, e := range l.Entries() {
		if strings.HasPrefix(e.Reference, prefix) {
			out = append(out, e.Reference)
		}
	}
	return out
}

// --- tests ----------------------------------------------------------------

func TestLookupPartyNotFound(t *testing.T) {
	eng, _ := newEngine(t)
	if _, err := eng.LookupParty(context.Background(), "t1", "MSISDN", "2348099999999"); !errors.Is(err, mojaloop.ErrPartyNotFound) {
		t.Fatalf("err = %v, want ErrPartyNotFound", err)
	}
	// Inactive RSAs never resolve (fail-closed).
	if _, err := eng.LookupParty(context.Background(), "t1", "PERSONAL", "PEN999"); !errors.Is(err, mojaloop.ErrPartyNotFound) {
		t.Fatalf("inactive RSA err = %v, want ErrPartyNotFound", err)
	}
	// Active party resolves.
	p, err := eng.LookupParty(context.Background(), "t1", "MSISDN", "2348012345678")
	if err != nil || p.RSAPIN != "PEN123" || p.MemberID != "prs-1" {
		t.Fatalf("party = %+v err=%v", p, err)
	}
}

func TestQuoteValidation(t *testing.T) {
	eng, _ := newEngine(t)
	ctx := context.Background()
	// Currency reject: NGN only, fail-closed.
	if _, err := eng.Quote(ctx, "t1", mojaloop.QuoteRequest{
		PayeeIDType: "MSISDN", PayeeIDValue: "2348012345678", Amount: money.NGN(100), Currency: "USD",
	}); !errors.Is(err, mojaloop.ErrUnsupportedCurrency) {
		t.Fatalf("USD quote err = %v, want ErrUnsupportedCurrency", err)
	}
	// Amount validation: positive kobo only.
	if _, err := eng.Quote(ctx, "t1", mojaloop.QuoteRequest{
		PayeeIDType: "MSISDN", PayeeIDValue: "2348012345678", Amount: 0, Currency: "NGN",
	}); !errors.Is(err, mojaloop.ErrInvalidAmount) {
		t.Fatalf("zero quote err = %v, want ErrInvalidAmount", err)
	}
	// Unknown payee fails closed.
	if _, err := eng.Quote(ctx, "t1", mojaloop.QuoteRequest{
		PayeeIDType: "MSISDN", PayeeIDValue: "2348000000000", Amount: money.NGN(100), Currency: "NGN",
	}); !errors.Is(err, mojaloop.ErrPartyNotFound) {
		t.Fatalf("unknown payee err = %v, want ErrPartyNotFound", err)
	}
	// Valid quote: zero payee fee, NGN, positive expiry.
	q, err := eng.Quote(ctx, "t1", mojaloop.QuoteRequest{
		PayeeIDType: "MSISDN", PayeeIDValue: "2348012345678", Amount: money.NGN(100), Currency: "NGN",
	})
	if err != nil {
		t.Fatal(err)
	}
	if q.TransferAmount != money.NGN(100) || q.Currency != "NGN" || q.PayeeFspFee != 0 || q.Expiration.Before(time.Now()) {
		t.Fatalf("quote = %+v", q)
	}
}

func TestReceiveTransferIdempotentReplay(t *testing.T) {
	eng, l := newEngine(t)
	ctx := context.Background()
	in := mojaloop.IncomingTransfer{
		TransferID:  "11111111-2222-3333-4444-555555555555",
		PayerMSISDN: "2348077777777", PayeeRSA: "PEN123",
		Amount: money.NGN(500), Currency: "NGN",
		Condition: "cond", Fulfilment: "ful",
	}
	tr, res, err := eng.ReceiveTransfer(ctx, "t1", in)
	if err != nil || res != mojaloop.ResultApplied {
		t.Fatalf("first receive res=%s err=%v", res, err)
	}
	if tr.State != mojaloop.StateCommitted {
		t.Fatalf("state = %s, want COMMITTED", tr.State)
	}
	// Ledger: Dr mojaloop-hub-clearing:pfa1 / Cr member-rsa:prs-1.
	if got := l.Balance(mojaloop.ClearingAccount("pfa1")); got != money.NGN(500) {
		t.Fatalf("clearing balance = %v", got)
	}
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != money.NGN(500) {
		t.Fatalf("member balance = %v", got)
	}
	// Replay: duplicate, NO double post.
	tr2, res2, err := eng.ReceiveTransfer(ctx, "t1", in)
	if err != nil || res2 != mojaloop.ResultDuplicate {
		t.Fatalf("replay res=%s err=%v", res2, err)
	}
	if tr2.State != mojaloop.StateCommitted {
		t.Fatalf("replay state = %s", tr2.State)
	}
	if got := refs(l, "mojaloop:in:"); len(got) != 1 {
		t.Fatalf("inbound refs = %v, want exactly 1", got)
	}
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != money.NGN(500) {
		t.Fatalf("member balance after replay = %v (double post!)", got)
	}
}

func TestReceiveTransferValidation(t *testing.T) {
	eng, _ := newEngine(t)
	ctx := context.Background()
	base := mojaloop.IncomingTransfer{
		TransferID: "tx-1", PayeeRSA: "PEN123",
		Amount: money.NGN(10), Currency: "NGN", Condition: "c", Fulfilment: "f",
	}
	// Currency.
	bad := base
	bad.Currency = "USD"
	if _, _, err := eng.ReceiveTransfer(ctx, "t1", bad); !errors.Is(err, mojaloop.ErrUnsupportedCurrency) {
		t.Fatalf("USD err = %v", err)
	}
	// Amount.
	bad = base
	bad.Amount = -5
	if _, _, err := eng.ReceiveTransfer(ctx, "t1", bad); !errors.Is(err, mojaloop.ErrInvalidAmount) {
		t.Fatalf("negative err = %v", err)
	}
	// Unknown payee RSA fails closed.
	bad = base
	bad.PayeeRSA = "PEN_UNKNOWN"
	if _, _, err := eng.ReceiveTransfer(ctx, "t1", bad); !errors.Is(err, mojaloop.ErrPartyNotFound) {
		t.Fatalf("unknown payee err = %v", err)
	}
}

func TestPayoutReserveFulfilSettle(t *testing.T) {
	hub := &recordHubClient{}
	eng, l := newEngine(t, mojaloop.WithHubClient(hub))
	ctx := context.Background()

	tr, err := eng.Payout(ctx, "t1", "PEN123", money.NGN(250), "2348011111111")
	if err != nil {
		t.Fatal(err)
	}
	if tr.State != mojaloop.StateReserved || tr.Direction != mojaloop.DirectionOut {
		t.Fatalf("transfer = %+v", tr)
	}
	if len(hub.requests) != 1 || hub.requests[0].TransferID != tr.TransferID {
		t.Fatalf("hub requests = %+v", hub.requests)
	}
	// Reserve: Dr member-rsa:prs-1 / Cr mojaloop-hub-payable:pfa1.
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != -money.NGN(250) {
		t.Fatalf("member balance after reserve = %v", got)
	}
	if got := l.Balance(mojaloop.PayableAccount("pfa1")); got != money.NGN(250) {
		t.Fatalf("payable after reserve = %v", got)
	}
	// Hub accepts → COMMITTED (no posting).
	if _, err := eng.MarkState(ctx, "t1", tr.TransferID, mojaloop.StateCommitted); err != nil {
		t.Fatal(err)
	}
	// Fulfil → SETTLED: Dr hub-payable / Cr hub-clearing (:settle ref).
	tr, res, err := eng.FulfilCallback(ctx, "t1", tr.TransferID, "fulfil-1")
	if err != nil || res != mojaloop.ResultApplied {
		t.Fatalf("fulfil res=%s err=%v", res, err)
	}
	if tr.State != mojaloop.StateSettled {
		t.Fatalf("state = %s, want SETTLED", tr.State)
	}
	if got := l.Balance(mojaloop.PayableAccount("pfa1")); got != 0 {
		t.Fatalf("payable after settle = %v", got)
	}
	if got := l.Balance(mojaloop.ClearingAccount("pfa1")); got != -money.NGN(250) {
		t.Fatalf("clearing after settle = %v", got)
	}
	// Replay of the callback is a duplicate no-op.
	if _, res, err := eng.FulfilCallback(ctx, "t1", tr.TransferID, "fulfil-1"); err != nil || res != mojaloop.ResultDuplicate {
		t.Fatalf("settle replay res=%s err=%v", res, err)
	}
	if got := refs(l, "mojaloop:out:"+tr.TransferID); len(got) != 2 {
		t.Fatalf("out refs = %v, want reserve + settle", got)
	}
}

func TestPayoutAbortReversal(t *testing.T) {
	hub := &recordHubClient{}
	eng, l := newEngine(t, mojaloop.WithHubClient(hub))
	ctx := context.Background()

	tr, err := eng.Payout(ctx, "t1", "PEN123", money.NGN(400), "2348022222222")
	if err != nil {
		t.Fatal(err)
	}
	// Hub aborts → ABORTED (no posting) → REVERSED via the callback.
	if _, err := eng.MarkState(ctx, "t1", tr.TransferID, mojaloop.StateAborted); err != nil {
		t.Fatal(err)
	}
	tr, res, err := eng.FulfilCallback(ctx, "t1", tr.TransferID, "")
	if err != nil || res != mojaloop.ResultApplied {
		t.Fatalf("abort fulfil res=%s err=%v", res, err)
	}
	if tr.State != mojaloop.StateReversed {
		t.Fatalf("state = %s, want REVERSED", tr.State)
	}
	// Money fully reversed: member whole, payable cleared.
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != 0 {
		t.Fatalf("member balance after reversal = %v", got)
	}
	if got := l.Balance(mojaloop.PayableAccount("pfa1")); got != 0 {
		t.Fatalf("payable after reversal = %v", got)
	}
	// Replay: duplicate.
	if _, res, err := eng.FulfilCallback(ctx, "t1", tr.TransferID, ""); err != nil || res != mojaloop.ResultDuplicate {
		t.Fatalf("reversal replay res=%s err=%v", res, err)
	}
	if got := refs(l, "mojaloop:out:"+tr.TransferID); len(got) != 2 {
		t.Fatalf("out refs = %v, want reserve + reversal", got)
	}
}

func TestPayoutHubUnreachableReverses(t *testing.T) {
	hub := &recordHubClient{err: errors.New("connection refused")}
	eng, l := newEngine(t, mojaloop.WithHubClient(hub))
	ctx := context.Background()
	if _, err := eng.Payout(ctx, "t1", "PEN123", money.NGN(100), "2348033333333"); err == nil {
		t.Fatal("expected hub failure")
	}
	// Fail-closed: reserve reversed, nothing strands.
	if got := l.Balance(mojaloop.MemberAccount("prs-1")); got != 0 {
		t.Fatalf("member balance = %v (reserve stranded!)", got)
	}
	if got := l.Balance(mojaloop.PayableAccount("pfa1")); got != 0 {
		t.Fatalf("payable = %v (reserve stranded!)", got)
	}
}

func TestFulfilCallbackUnknownTransfer(t *testing.T) {
	eng, _ := newEngine(t)
	if _, _, err := eng.FulfilCallback(context.Background(), "t1", "no-such", "f"); !errors.Is(err, mojaloop.ErrTransferNotFound) {
		t.Fatalf("err = %v, want ErrTransferNotFound", err)
	}
}

func TestJWSFailClosedConstruction(t *testing.T) {
	l := ledger.New()
	backend := ledgerswitch.PostgresBackend{Engine: l}
	// Hub mode without a JWS key is a construction error (logged).
	if _, err := mojaloop.New(mojaloop.Config{HubURL: "http://hub:8080", DFSPID: "pfa1"}, backend); !errors.Is(err, mojaloop.ErrConfig) {
		t.Fatalf("err = %v, want ErrConfig", err)
	}
	// Hub mode without a DFSP id is a construction error.
	if _, err := mojaloop.New(mojaloop.Config{HubURL: "http://hub:8080"}, backend); !errors.Is(err, mojaloop.ErrConfig) {
		t.Fatalf("err = %v, want ErrConfig (dfsp id)", err)
	}
	// Nil backend is a construction error.
	if _, err := mojaloop.New(mojaloop.Config{}, nil); !errors.Is(err, mojaloop.ErrConfig) {
		t.Fatalf("err = %v, want ErrConfig (nil backend)", err)
	}
	// Garbage key is a construction error.
	if _, err := mojaloop.New(mojaloop.Config{HubURL: "http://hub:8080", DFSPID: "pfa1", JWSPublicKey: "not-a-key"}, backend); !errors.Is(err, mojaloop.ErrConfig) {
		t.Fatalf("err = %v, want ErrConfig (bad key)", err)
	}
	// A valid Ed25519 key constructs the engine and verifies requests.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := mojaloop.New(mojaloop.Config{
		HubURL: "http://hub:8080", DFSPID: "pfa1",
		JWSPublicKey: base64.StdEncoding.EncodeToString(pub),
	}, backend)
	if err != nil {
		t.Fatal(err)
	}
	if eng.Mode() != mojaloop.ModeHub {
		t.Fatalf("mode = %s", eng.Mode())
	}
	// Sign a compact JWS over the body.
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"EdDSA","typ":"JWT"}`))
	body := []byte(`{"hello":"world"}`)
	payload := base64.RawURLEncoding.EncodeToString(body)
	sig := ed25519.Sign(priv, []byte(header+"."+payload))
	jws := header + "." + payload + "." + base64.RawURLEncoding.EncodeToString(sig)
	if err := eng.VerifyRequest(body, jws); err != nil {
		t.Fatalf("valid JWS rejected: %v", err)
	}
	// A tampered body fails closed.
	if err := eng.VerifyRequest([]byte(`{"hello":"tampered"}`), jws); !errors.Is(err, mojaloop.ErrJWSVerification) {
		t.Fatalf("tampered body err = %v", err)
	}
	// A wrong signature fails closed.
	_, priv2, _ := ed25519.GenerateKey(rand.Reader)
	bad := header + "." + payload + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv2, []byte(header+"."+payload)))
	if err := eng.VerifyRequest(body, bad); !errors.Is(err, mojaloop.ErrJWSVerification) {
		t.Fatalf("bad signature err = %v", err)
	}
	// A malformed header fails closed.
	if err := eng.VerifyRequest(body, "nope"); !errors.Is(err, mojaloop.ErrJWSVerification) {
		t.Fatalf("malformed err = %v", err)
	}
}

func TestHashFulfilVerifier(t *testing.T) {
	v := mojaloop.HashFulfilVerifier{}
	ctx := context.Background()
	// Fail-closed without a condition.
	if err := v.Verify(ctx, "", "anything"); !errors.Is(err, mojaloop.ErrFulfilInvalid) {
		t.Fatalf("no-condition err = %v", err)
	}
	// Round-trip: fulfil = sha256 preimage; condition = base64url(sum).
	preimage := make([]byte, 32)
	if _, err := rand.Read(preimage); err != nil {
		t.Fatal(err)
	}
	fulfil := base64.RawURLEncoding.EncodeToString(preimage)
	sum := sha256.Sum256(preimage)
	condition := base64.RawURLEncoding.EncodeToString(sum[:])
	if err := v.Verify(ctx, condition, fulfil); err != nil {
		t.Fatalf("matching fulfil rejected: %v", err)
	}
	if err := v.Verify(ctx, condition, mojaloop.SimFulfilment("other")); !errors.Is(err, mojaloop.ErrFulfilInvalid) {
		t.Fatalf("mismatched fulfil err = %v", err)
	}
}

func TestRestoreDBWins(t *testing.T) {
	repo := newMemRepo()
	// DB holds a terminal row.
	repo.rows[key("t1", "tx-db")] = mojaloop.Transfer{
		TenantID: "t1", TransferID: "tx-db", Direction: mojaloop.DirectionOut,
		State: mojaloop.StateSettled, RSAPIN: "PEN123", Amount: money.NGN(10), Currency: "NGN",
	}
	eng, _ := newEngine(t)
	eng.AttachRepo(repo)
	// In-memory entry for the same id disagrees — DB must win.
	if _, _, err := eng.ReceiveTransfer(context.Background(), "t1", mojaloop.IncomingTransfer{
		TransferID: "tx-live", PayeeRSA: "PEN123", Amount: money.NGN(5), Currency: "NGN",
	}); err != nil {
		t.Fatal(err)
	}
	if err := eng.Restore(context.Background(), "t1"); err != nil {
		t.Fatal(err)
	}
	tr, ok, err := eng.Get(context.Background(), "t1", "tx-db")
	if err != nil || !ok {
		t.Fatalf("restored transfer missing: %+v %v", tr, err)
	}
	if tr.State != mojaloop.StateSettled {
		t.Fatalf("DB-wins violated: state = %s", tr.State)
	}
	// In-memory-only entry survives (DB doesn't know it).
	if _, ok, _ := eng.Get(context.Background(), "t1", "tx-live"); !ok {
		t.Fatal("in-memory entry lost on restore")
	}
	if !eng.Restored("t1") {
		t.Fatal("Restored = false after Restore")
	}
	// Restored terminal row is replay-safe: fulfil callback is a
	// duplicate, never a double settle.
	if _, res, err := eng.FulfilCallback(context.Background(), "t1", "tx-db", "f"); err != nil || res != mojaloop.ResultDuplicate {
		t.Fatalf("restored replay res=%s err=%v", res, err)
	}
}

func TestSimHubClientLoopback(t *testing.T) {
	// Default simulator engine wires the SimHubClient loopback: payout
	// reserve → COMMITTED + fulfil settle synchronously.
	eng, l := newEngine(t)
	ctx := context.Background()
	tr, err := eng.Payout(ctx, "t1", "PEN123", money.NGN(150), "2348044444444")
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := eng.Get(ctx, "t1", tr.TransferID)
	if err != nil || !ok {
		t.Fatal("transfer missing")
	}
	if got.State != mojaloop.StateSettled {
		t.Fatalf("loopback state = %s, want SETTLED", got.State)
	}
	if got := refs(l, "mojaloop:out:"+tr.TransferID); len(got) != 2 {
		t.Fatalf("loopback refs = %v, want reserve + settle", got)
	}
}

// --- Wave 19: ILP condition/fulfil persistence (0038) ---------------------

// TestReceivePersistsConditionRoundTrip: the condition recorded at
// transfer creation is written through to the repo and survives a
// Restore into a fresh engine (restore round-trip preserves the
// condition AND the fulfil observed at receive).
func TestReceivePersistsConditionRoundTrip(t *testing.T) {
	repo := newMemRepo()
	ctx := context.Background()

	preimage := make([]byte, 32)
	if _, err := rand.Read(preimage); err != nil {
		t.Fatal(err)
	}
	fulfil := base64.RawURLEncoding.EncodeToString(preimage)
	sum := sha256.Sum256(preimage)
	condition := base64.RawURLEncoding.EncodeToString(sum[:])

	eng1, _ := newEngine(t, mojaloop.WithFulfilVerifier(mojaloop.HashFulfilVerifier{}))
	eng1.AttachRepo(repo)
	if _, res, err := eng1.ReceiveTransfer(ctx, "t1", mojaloop.IncomingTransfer{
		TransferID: "tx-ilp", PayerMSISDN: "2348099999999", PayeeRSA: "PEN123",
		Amount: money.NGN(50), Currency: "NGN", Condition: condition, Fulfilment: fulfil,
	}); err != nil || res != mojaloop.ResultApplied {
		t.Fatalf("receive res=%s err=%v", res, err)
	}
	// The write-through row carries the ILP material.
	row := repo.rows[key("t1", "tx-ilp")]
	if row.Condition != condition || row.Fulfil != fulfil {
		t.Fatalf("repo row condition/fulfil = %q/%q", row.Condition, row.Fulfil)
	}

	// A fresh engine restoring from the repo sees the persisted values.
	eng2, _ := newEngine(t, mojaloop.WithFulfilVerifier(mojaloop.HashFulfilVerifier{}))
	eng2.AttachRepo(repo)
	if err := eng2.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	tr, ok, err := eng2.Get(ctx, "t1", "tx-ilp")
	if err != nil || !ok {
		t.Fatal("restored transfer missing")
	}
	if tr.Condition != condition || tr.Fulfil != fulfil {
		t.Fatalf("restored condition/fulfil = %q/%q", tr.Condition, tr.Fulfil)
	}
	if tr.State != mojaloop.StateCommitted {
		t.Fatalf("restored state = %s, want COMMITTED", tr.State)
	}
}

// TestFulfilVerifyUsesPersistedCondition: hub-mode settle verification
// after a restart uses the PERSISTED condition — a wrong fulfilment is
// rejected fail-closed and the correct preimage settles.
func TestFulfilVerifyUsesPersistedCondition(t *testing.T) {
	repo := newMemRepo()
	ctx := context.Background()

	preimage := make([]byte, 32)
	if _, err := rand.Read(preimage); err != nil {
		t.Fatal(err)
	}
	fulfil := base64.RawURLEncoding.EncodeToString(preimage)
	sum := sha256.Sum256(preimage)
	condition := base64.RawURLEncoding.EncodeToString(sum[:])

	// Seed a reserved-then-committed OUT transfer WITH a persisted
	// condition (as written by the pre-restart process).
	repo.rows[key("t1", "tx-out")] = mojaloop.Transfer{
		TenantID: "t1", TransferID: "tx-out", Direction: mojaloop.DirectionOut,
		State: mojaloop.StateCommitted, RSAPIN: "PEN123", Amount: money.NGN(75),
		Currency: "NGN", Counterparty: "2348011111111", Condition: condition,
	}

	eng, _ := newEngine(t, mojaloop.WithFulfilVerifier(mojaloop.HashFulfilVerifier{}))
	eng.AttachRepo(repo)
	if err := eng.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if err := eng.OpenHubAccounts("t1"); err != nil {
		t.Fatal(err)
	}
	// Wrong fulfilment fails closed against the persisted condition.
	if _, _, err := eng.FulfilCallback(ctx, "t1", "tx-out", mojaloop.SimFulfilment("other")); !errors.Is(err, mojaloop.ErrFulfilInvalid) {
		t.Fatalf("wrong fulfil err = %v, want ErrFulfilInvalid", err)
	}
	// Correct preimage settles and the fulfil is persisted.
	tr, res, err := eng.FulfilCallback(ctx, "t1", "tx-out", fulfil)
	if err != nil || res != mojaloop.ResultApplied {
		t.Fatalf("fulfil res=%s err=%v", res, err)
	}
	if tr.State != mojaloop.StateSettled || tr.Fulfil != fulfil {
		t.Fatalf("settled transfer = %+v", tr)
	}
	if got := repo.rows[key("t1", "tx-out")].Fulfil; got != fulfil {
		t.Fatalf("persisted fulfil = %q, want %q", got, fulfil)
	}
}

// TestRestoreLegacyConditionFallback: a pre-0038 row (condition NULL in
// the DB) keeps the in-memory condition on Restore — the legacy
// fallback; a persisted condition always wins over memory.
func TestRestoreLegacyConditionFallback(t *testing.T) {
	repo := newMemRepo()
	ctx := context.Background()

	// Legacy row: NO persisted condition, non-terminal.
	repo.rows[key("t1", "tx-legacy")] = mojaloop.Transfer{
		TenantID: "t1", TransferID: "tx-legacy", Direction: mojaloop.DirectionOut,
		State: mojaloop.StateCommitted, RSAPIN: "PEN123", Amount: money.NGN(10), Currency: "NGN",
	}
	// Persisted row: condition present — DB must win outright.
	repo.rows[key("t1", "tx-persisted")] = mojaloop.Transfer{
		TenantID: "t1", TransferID: "tx-persisted", Direction: mojaloop.DirectionOut,
		State: mojaloop.StateCommitted, RSAPIN: "PEN123", Amount: money.NGN(10),
		Currency: "NGN", Condition: "db-condition",
	}

	eng, _ := newEngine(t)
	// In-memory state the DB doesn't know about (condition held only in
	// memory, as a pre-0038 process would have left it).
	eng.AttachRepo(newMemRepo()) // isolate the write-through from the seeded repo
	if _, _, err := eng.ReceiveTransfer(ctx, "t1", mojaloop.IncomingTransfer{
		TransferID: "tx-legacy", PayeeRSA: "PEN123", Amount: money.NGN(10),
		Currency: "NGN", Condition: "mem-condition",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.ReceiveTransfer(ctx, "t1", mojaloop.IncomingTransfer{
		TransferID: "tx-persisted", PayeeRSA: "PEN123", Amount: money.NGN(10),
		Currency: "NGN", Condition: "stale-mem-condition",
	}); err != nil {
		t.Fatal(err)
	}
	eng.AttachRepo(repo)
	if err := eng.Restore(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	legacy, _, _ := eng.Get(ctx, "t1", "tx-legacy")
	if legacy.Condition != "mem-condition" {
		t.Fatalf("legacy fallback condition = %q, want in-memory value", legacy.Condition)
	}
	persisted, _, _ := eng.Get(ctx, "t1", "tx-persisted")
	if persisted.Condition != "db-condition" {
		t.Fatalf("DB-wins violated: condition = %q", persisted.Condition)
	}
}
