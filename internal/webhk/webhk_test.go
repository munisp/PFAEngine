package webhk

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/events"
)

func testEnvelope() events.Envelope {
	return events.New(events.TopicKYCVerified, "t1", "ky-000001", "test", map[string]string{"member_id": "mem-1"})
}

func TestDispatchRealSenderSignatureAndDelivered(t *testing.T) {
	var gotSig string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig = r.Header.Get(SignatureHeader)
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := NewDispatcher(nil) // nil = production HTTP sender
	ep := d.Register(Endpoint{TenantID: "t1", URL: srv.URL, Secret: "s3cret", Events: []string{events.TopicKYCVerified}})
	ds := d.Dispatch(testEnvelope())
	if len(ds) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(ds))
	}
	dlv := ds[0]
	if !dlv.Delivered || dlv.StatusCode != 200 || dlv.Attempts != 1 || dlv.Error != "" {
		t.Fatalf("delivery = %+v", dlv)
	}
	if dlv.EndpointID != ep.ID {
		t.Fatalf("endpoint = %q, want %q", dlv.EndpointID, ep.ID)
	}
	if !VerifySignature("s3cret", gotBody, gotSig) {
		t.Fatalf("signature header %q does not verify over body", gotSig)
	}
}

func TestDispatch500RetriesThenFailed(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	d := NewDispatcher(nil)
	d.Register(Endpoint{TenantID: "t1", URL: srv.URL, Secret: "s", Events: []string{"*"}})
	ds := d.Dispatch(testEnvelope())
	if len(ds) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(ds))
	}
	dlv := ds[0]
	if dlv.Delivered || dlv.StatusCode != 500 || dlv.Attempts != maxAttempts {
		t.Fatalf("delivery = %+v, want undelivered status=500 attempts=%d", dlv, maxAttempts)
	}
	if got := atomic.LoadInt32(&calls); got != int32(maxAttempts) {
		t.Fatalf("endpoint calls = %d, want %d", got, maxAttempts)
	}
	// Logged for audit even though it failed.
	if log := d.Deliveries(); len(log) != 1 || log[0].Delivered {
		t.Fatalf("delivery log = %+v", log)
	}
}

func TestDispatch4xxNotRetried(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	d := NewDispatcher(nil)
	d.Register(Endpoint{TenantID: "t1", URL: srv.URL, Secret: "s", Events: []string{"*"}})
	ds := d.Dispatch(testEnvelope())
	if len(ds) != 1 || ds[0].Delivered || ds[0].StatusCode != 400 || ds[0].Attempts != 1 {
		t.Fatalf("delivery = %+v", ds)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("endpoint calls = %d, want 1 (4xx is terminal)", got)
	}
}

func TestDispatchTransportErrorRecorded(t *testing.T) {
	d := NewDispatcher(nil)
	// Nothing listening on 127.0.0.1:1.
	d.Register(Endpoint{TenantID: "t1", URL: "http://127.0.0.1:1/hook", Secret: "s", Events: []string{"*"}})
	start := time.Now()
	ds := d.Dispatch(testEnvelope())
	if len(ds) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(ds))
	}
	dlv := ds[0]
	if dlv.Delivered || dlv.StatusCode != 0 || dlv.Error == "" || dlv.Attempts != maxAttempts {
		t.Fatalf("delivery = %+v, want transport failure recorded", dlv)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("dispatch took %v, retries not bounded", elapsed)
	}
}

func TestDispatchFiltersAndTestDispatcher(t *testing.T) {
	d := NewTestDispatcher() // no network
	ep := d.Register(Endpoint{TenantID: "t1", URL: "http://unreachable.invalid/", Secret: "s", Events: []string{"other.topic"}})
	if ds := d.Dispatch(testEnvelope()); len(ds) != 0 {
		t.Fatalf("non-matching topic delivered: %+v", ds)
	}
	// Wrong tenant filtered even on wildcard.
	d.Register(Endpoint{TenantID: "t2", URL: "http://x/", Secret: "s", Events: []string{"*"}})
	if ds := d.Dispatch(testEnvelope()); len(ds) != 0 {
		t.Fatalf("cross-tenant delivery: %+v", ds)
	}
	ep2 := d.Register(Endpoint{TenantID: "t1", URL: "http://unreachable.invalid/", Secret: "s", Events: []string{"*"}})
	ds := d.Dispatch(testEnvelope())
	if len(ds) != 1 || ds[0].EndpointID != ep2.ID || !ds[0].Delivered {
		t.Fatalf("test dispatcher delivery = %+v", ds)
	}
	if ep.ID == ep2.ID {
		t.Fatal("endpoint IDs collide")
	}
}
