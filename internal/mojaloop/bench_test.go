package mojaloop

// bench_test.go — Wave 31 (Track B): allocation-sensitive
// micro-benchmarks for the Mojaloop hot paths. Run with -benchmem.
// These exist to keep the Wave 31 optimizations honest: every change in
// jws.go / mojaloop.go / bulk.go / txnrequest.go / hubclient.go must
// keep or lower the allocs/op these report.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
)

func BenchmarkNewTransferID(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = newTransferID()
	}
}

// benchJWSFixture builds one valid compact JWS so Verify exercises the
// full decode+verify path every iteration.
type benchJWSFixture struct {
	verifier JWSVerifier
	body     []byte
	header   string
}

func newBenchJWSFixture(b *testing.B) benchJWSFixture {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		b.Fatal(err)
	}
	v, err := NewJWSVerifier(base64.RawURLEncoding.EncodeToString(pub))
	if err != nil {
		b.Fatal(err)
	}
	body := []byte(`{"transferId":"7c2b1f4a-9d3e-4f1a-8b2c-5e6d7a8b9c0d","payer_msisdn":"+2348012345678","payee_rsa":"RSA1100223344","amount_kobo":125000,"currency":"NGN","condition":"uE0A0MCvZv2lZjFlZGYwZGYwZGYwZGYwZGYwZGYwZGY","fulfilment":""}`)
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"EdDSA","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString(body)
	input := hdr + "." + payload
	sig := ed25519.Sign(priv, []byte(input))
	return benchJWSFixture{
		verifier: v,
		body:     body,
		header:   input + "." + base64.RawURLEncoding.EncodeToString(sig),
	}
}

func BenchmarkJWSVerify(b *testing.B) {
	fx := newBenchJWSFixture(b)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := fx.verifier.Verify(fx.body, fx.header); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkHashFulfilVerify(b *testing.B) {
	pre := sha256.Sum256([]byte("bench-preimage"))
	fulfil := base64.RawURLEncoding.EncodeToString([]byte("bench-preimage"))
	condition := base64.RawURLEncoding.EncodeToString(pre[:])
	v := HashFulfilVerifier{}
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := v.Verify(ctx, condition, fulfil); err != nil {
			b.Fatal(err)
		}
	}
}

func benchItems(n int) []IncomingTransfer {
	items := make([]IncomingTransfer, n)
	for i := range items {
		items[i] = IncomingTransfer{
			TransferID:  fmt.Sprintf("7c2b1f4a-9d3e-4f1a-8b2c-%012d", i),
			PayerMSISDN: "+2348012345678",
			PayeeRSA:    "RSA1100223344",
			Amount:      125000,
			Currency:    "NGN",
		}
	}
	return items
}

func BenchmarkBulkFingerprint(b *testing.B) {
	items := benchItems(64)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = bulkFingerprint(items)
	}
}

func BenchmarkTxnFingerprint(b *testing.B) {
	in := TxnRequestInput{
		TxnRequestID: "7c2b1f4a-9d3e-4f1a-8b2c-5e6d7a8b9c0d",
		PayerRSA:     "RSA1100223344",
		PayeeMSISDN:  "+2348012345678",
		Amount:       125000,
		Currency:     "NGN",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = txnFingerprint(in)
	}
}

// benchResolver is the minimal PartyResolver for hot-path benchmarks.
type benchResolver struct{ party Party }

func (r benchResolver) ResolveParty(_ context.Context, _, _, _ string) (Party, error) {
	return r.party, nil
}
func (r benchResolver) ResolveRSA(_ context.Context, _, _ string) (Party, error) {
	return r.party, nil
}

func newBenchEngine(b *testing.B) *Engine {
	backend := ledgerswitch.PostgresBackend{Engine: ledger.New()}
	eng, err := New(Config{DFSPID: "pfa1"}, backend,
		WithResolver(benchResolver{party: Party{
			IDType: "PERSONAL", IDValue: "RSA1100223344",
			RSAPIN: "RSA1100223344", MemberID: "person-1", Active: true,
		}}))
	if err != nil {
		b.Fatal(err)
	}
	return eng
}

// BenchmarkReceiveTransfer exercises the full payee-side money path
// (validate → record RECEIVED → ledger post → RECEIVED→COMMITTED) with
// a fresh transferId per iteration (no idempotency short-circuit).
func BenchmarkReceiveTransfer(b *testing.B) {
	eng := newBenchEngine(b)
	ctx := context.Background()
	ids := make([]string, b.N)
	for i := range ids {
		ids[i] = fmt.Sprintf("7c2b1f4a-9d3e-4f1a-8b2c-%012d", i)
	}
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, res, err := eng.ReceiveTransfer(ctx, "t1", IncomingTransfer{
			TransferID:  ids[i],
			PayerMSISDN: "+2348012345678",
			PayeeRSA:    "RSA1100223344",
			Amount:      125000,
			Currency:    "NGN",
		})
		if err != nil || res != ResultApplied {
			b.Fatalf("res=%s err=%v", res, err)
		}
	}
}

// BenchmarkReceiveBulkTransfer exercises the 16-item batch path
// (all-or-nothing validate → per-item commit).
func BenchmarkReceiveBulkTransfer(b *testing.B) {
	eng := newBenchEngine(b)
	ctx := context.Background()
	b.ReportAllocs()
	n := 0
	for i := 0; i < b.N; i++ {
		items := benchItems(16)
		for j := range items {
			items[j].TransferID = fmt.Sprintf("7c2b1f4a-9d3e-4f1a-8b2c-%012d", n)
			n++
		}
		_, _, res, err := eng.ReceiveBulkTransfer(ctx, "t1", BulkTransfer{
			BulkTransferID: fmt.Sprintf("bulk-%d", i),
			Items:          items,
		})
		if err != nil || res != ResultApplied {
			b.Fatalf("res=%s err=%v", res, err)
		}
	}
}

// BenchmarkPostTransfer measures the outbound hub call (marshal +
// request build + round trip against a local 202 sink).
func BenchmarkPostTransfer(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	c := NewHTTPHubClient(srv.URL, "pfa1", 0)
	ctx := context.Background()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := c.PostTransfer(ctx, TransferRequest{
			TransferID:  "7c2b1f4a-9d3e-4f1a-8b2c-5e6d7a8b9c0d",
			PayeeMSISDN: "+2348012345678",
			Amount:      125000,
			Currency:    "NGN",
		}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPostBulkTransfer measures the 16-item outbound batch marshal
// + round trip.
func BenchmarkPostBulkTransfer(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	c := NewHTTPHubClient(srv.URL, "pfa1", 0)
	ctx := context.Background()
	items := make([]TransferRequest, 16)
	for i := range items {
		items[i] = TransferRequest{
			TransferID:  fmt.Sprintf("7c2b1f4a-9d3e-4f1a-8b2c-%012d", i),
			PayeeMSISDN: "+2348012345678",
			Amount:      125000,
			Currency:    "NGN",
		}
	}
	req := BulkTransferRequest{BulkTransferID: "bulk-1", Items: items}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := c.PostBulkTransfer(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}
