package permify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakePermify is an httptest-backed fake Permify v1 server. allow maps
// "entityType:id|permission" to the decision; calls counts check
// requests; block hangs every request (timeout test).
type fakePermify struct {
	srv   *httptest.Server
	allow map[string]bool
	calls *int32
	block atomic.Bool
	stop  chan struct{}
}

func newFakePermify(t *testing.T, allow map[string]bool) *fakePermify {
	t.Helper()
	f := &fakePermify{allow: allow, calls: new(int32), stop: make(chan struct{})}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.block.Load() {
			select {
			case <-r.Context().Done(): // client gave up (timeout)
			case <-f.stop: // test teardown: never wedge httptest.Close
			}
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/permissions/check"):
			atomic.AddInt32(f.calls, 1)
			var body checkBody
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode check body: %v", err)
			}
			can := f.allow[body.Entity.Type+":"+body.Entity.ID+"|"+body.Permission]
			if can {
				fmt.Fprint(w, `{"can":"CHECK_RESULT_ALLOWED"}`)
			} else {
				fmt.Fprint(w, `{"can":"CHECK_RESULT_DENIED"}`)
			}
		case strings.HasSuffix(r.URL.Path, "/data/relationships/write"),
			strings.HasSuffix(r.URL.Path, "/data/relationships/delete"):
			fmt.Fprint(w, `{"snap_token":"tok"}`)
		case strings.HasSuffix(r.URL.Path, "/schemas/write"):
			fmt.Fprint(w, `{"schema_version":"v1"}`)
		default:
			http.Error(w, "no route", http.StatusNotFound)
		}
	}))
	t.Cleanup(func() {
		close(f.stop) // release blocked handlers before closing the server
		f.srv.Close()
	})
	return f
}

func checkReq() CheckRequest {
	return CheckRequest{
		Tenant:     "t1",
		Entity:     EntityRef{Type: "benefit_claim", ID: "clm-1"},
		Permission: "approve",
		Subject:    SubjectRef{Type: "user", ID: "ada"},
	}
}

func TestCheckAllowDeny(t *testing.T) {
	f := newFakePermify(t, map[string]bool{"benefit_claim:clm-1|approve": true})
	c := New(f.srv.URL)

	ok, err := c.Check(context.Background(), checkReq())
	if err != nil || !ok {
		t.Fatalf("allow check = %v, %v; want true, nil", ok, err)
	}

	req := checkReq()
	req.Entity.ID = "clm-2" // not in allow map -> deny
	ok, err = c.Check(context.Background(), req)
	if err != nil || ok {
		t.Fatalf("deny check = %v, %v; want false, nil", ok, err)
	}
}

func TestCheckNumericResultCompat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"can":1}`) // legacy numeric wire form
	}))
	defer srv.Close()
	ok, err := New(srv.URL).Check(context.Background(), checkReq())
	if err != nil || !ok {
		t.Fatalf("numeric can=1 = %v, %v; want true, nil", ok, err)
	}
}

func TestCheckTimeout(t *testing.T) {
	f := newFakePermify(t, nil)
	f.block.Store(true)
	c := New(f.srv.URL)
	c.timeout = 100 * time.Millisecond

	start := time.Now()
	ok, err := c.Check(context.Background(), checkReq())
	if err == nil || ok {
		t.Fatalf("blocked check = %v, %v; want false, error", ok, err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout not enforced: %s", elapsed)
	}
}

func TestCheckServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	if ok, err := New(srv.URL).Check(context.Background(), checkReq()); err == nil || ok {
		t.Fatalf("500 check = %v, %v; want false, error", ok, err)
	}
}

// Allows are cached (second identical check hits no server); denials are
// not cached; relationship writes invalidate the cache.
func TestCacheHitMissInvalidate(t *testing.T) {
	f := newFakePermify(t, map[string]bool{"benefit_claim:clm-1|approve": true})
	c := New(f.srv.URL)
	ctx := context.Background()

	// Two allows -> one server call (cache hit).
	for i := 0; i < 2; i++ {
		if ok, err := c.Check(ctx, checkReq()); err != nil || !ok {
			t.Fatalf("check %d = %v, %v", i, ok, err)
		}
	}
	if got := atomic.LoadInt32(f.calls); got != 1 {
		t.Fatalf("server calls after cached allow = %d, want 1", got)
	}

	// Denials are never cached: two denies -> two more calls.
	deny := checkReq()
	deny.Entity.ID = "clm-2"
	for i := 0; i < 2; i++ {
		if ok, err := c.Check(ctx, deny); err != nil || ok {
			t.Fatalf("deny %d = %v, %v", i, ok, err)
		}
	}
	if got := atomic.LoadInt32(f.calls); got != 3 {
		t.Fatalf("server calls after uncached denies = %d, want 3", got)
	}

	// Relationship write invalidates: flip the fake to deny, write, and
	// the next allow-check must reach the server again.
	f.allow = map[string]bool{}
	if err := c.WriteRelationship(ctx, "t1", Tuple{
		Entity:   EntityRef{Type: "organization", ID: "t1"},
		Relation: "ops",
		Subject:  SubjectRef{Type: "user", ID: "ada"},
	}); err != nil {
		t.Fatalf("WriteRelationship: %v", err)
	}
	if ok, err := c.Check(ctx, checkReq()); err != nil || ok {
		t.Fatalf("post-invalidate check = %v, %v; want false, nil", ok, err)
	}
	if got := atomic.LoadInt32(f.calls); got != 4 {
		t.Fatalf("server calls after invalidation = %d, want 4", got)
	}
}

func TestCacheTTLExpiry(t *testing.T) {
	f := newFakePermify(t, map[string]bool{"benefit_claim:clm-1|approve": true})
	c := New(f.srv.URL)
	c.cache.ttl = 20 * time.Millisecond

	if _, err := c.Check(context.Background(), checkReq()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	if _, err := c.Check(context.Background(), checkReq()); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(f.calls); got != 2 {
		t.Fatalf("server calls after TTL expiry = %d, want 2", got)
	}
}

func TestWriteDeleteSchema(t *testing.T) {
	f := newFakePermify(t, nil)
	c := New(f.srv.URL)
	ctx := context.Background()
	tup := Tuple{
		Entity:   EntityRef{Type: "organization", ID: "t1"},
		Relation: "compliance",
		Subject:  SubjectRef{Type: "user", ID: "grace"},
	}
	if err := c.WriteRelationship(ctx, "t1", tup); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := c.DeleteRelationship(ctx, "t1", tup); err != nil {
		t.Fatalf("delete: %v", err)
	}
	v, err := c.SchemaWrite(ctx, "t1", "entity user {}")
	if err != nil || v != "v1" {
		t.Fatalf("schema write = %q, %v; want v1, nil", v, err)
	}
}

func TestNoopClientFallback(t *testing.T) {
	var n Checker = NoopClient{}
	if _, err := n.Check(context.Background(), checkReq()); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("NoopClient.Check err = %v, want ErrNotConfigured", err)
	}
	if err := n.WriteRelationship(context.Background(), "t1", Tuple{}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("NoopClient.WriteRelationship err = %v, want ErrNotConfigured", err)
	}
	if err := n.DeleteRelationship(context.Background(), "t1", Tuple{}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("NoopClient.DeleteRelationship err = %v, want ErrNotConfigured", err)
	}
	if _, err := n.SchemaWrite(context.Background(), "t1", "x"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("NoopClient.SchemaWrite err = %v, want ErrNotConfigured", err)
	}
	// NewFromEnv with no PERMIFY_URL must return the noop.
	t.Setenv("PERMIFY_URL", "")
	if _, ok := NewFromEnv().(NoopClient); !ok {
		t.Fatal("NewFromEnv without PERMIFY_URL should return NoopClient")
	}
	t.Setenv("PERMIFY_URL", "http://permify:3476")
	if _, ok := NewFromEnv().(*Client); !ok {
		t.Fatal("NewFromEnv with PERMIFY_URL should return *Client")
	}
}

func TestEnvDurationFailClosed(t *testing.T) {
	const name = "TEST_PERMIFY_DUR"
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"", time.Second},
		{"garbage", time.Second},
		{"-5", time.Second},
		{"250ms", 250 * time.Millisecond},
		{"750", 750 * time.Millisecond}, // bare integer = milliseconds
	} {
		t.Setenv(name, tc.raw)
		if got := envDuration(name, time.Second); got != tc.want {
			t.Fatalf("envDuration(%q) = %s, want %s", tc.raw, got, tc.want)
		}
	}
}
