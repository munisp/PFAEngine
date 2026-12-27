package permify

// Wave 31: decision-cache hardening tests — disable=0 semantics,
// hit/miss metrics, and the env TTL parser's zero allowance.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// PERMIFY_CACHE_TTL=0 disables the cache: every allow check reaches the
// server (fresh revocation semantics at full check QPS).
func TestCacheDisabledByZeroTTL(t *testing.T) {
	t.Setenv("PERMIFY_CACHE_TTL", "0")
	f := newFakePermify(t, map[string]bool{"benefit_claim:clm-1|approve": true})
	c := New(f.srv.URL)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if ok, err := c.Check(ctx, checkReq()); err != nil || !ok {
			t.Fatalf("check %d = %v, %v", i, ok, err)
		}
	}
	if got := atomic.LoadInt32(f.calls); got != 3 {
		t.Fatalf("server calls with disabled cache = %d, want 3 (no caching)", got)
	}
	if hits, misses := c.CacheStats(); hits != 0 || misses != 0 {
		t.Fatalf("CacheStats with disabled cache = %d/%d, want 0/0 (no caching in effect)", hits, misses)
	}
}

// envTTL honours an explicit zero, unlike envDuration.
func TestEnvTTLZeroAllowed(t *testing.T) {
	const name = "TEST_PERMIFY_TTL_ZERO"
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"", 10 * time.Second},
		{"0", 0},
		{"0s", 0},
		{"5s", 5 * time.Second},
		{"5000", 5 * time.Second}, // bare integer = milliseconds
		{"-5", 10 * time.Second},  // negative fails closed
		{"junk", 10 * time.Second},
	} {
		t.Setenv(name, tc.raw)
		if got := envTTL(name, 10*time.Second); got != tc.want {
			t.Fatalf("envTTL(%q) = %s, want %s", tc.raw, got, tc.want)
		}
	}
}

// CacheStats counts hits and misses accurately across the allow path.
func TestCacheStatsCounting(t *testing.T) {
	f := newFakePermify(t, map[string]bool{"benefit_claim:clm-1|approve": true})
	c := New(f.srv.URL)
	ctx := context.Background()

	// First allow: miss + populate; next two: hits.
	for i := 0; i < 3; i++ {
		if _, err := c.Check(ctx, checkReq()); err != nil {
			t.Fatal(err)
		}
	}
	// One deny: miss (denials never cached).
	deny := checkReq()
	deny.Entity.ID = "clm-2"
	if ok, err := c.Check(ctx, deny); err != nil || ok {
		t.Fatalf("deny = %v, %v", ok, err)
	}
	hits, misses := c.CacheStats()
	if hits != 2 || misses != 2 {
		t.Fatalf("CacheStats = %d hits / %d misses, want 2/2", hits, misses)
	}
	if got := atomic.LoadInt32(f.calls); got != 2 {
		t.Fatalf("server calls = %d, want 2 (one allow + one deny)", got)
	}
}

// Default TTL moved to 10s (Wave 31): New with no env must build an
// enabled cache with the tightened default.
func TestDefaultCacheTTLIsTenSeconds(t *testing.T) {
	c := New("http://unused.invalid")
	if c.cache.ttl != 10*time.Second {
		t.Fatalf("default cache TTL = %s, want 10s", c.cache.ttl)
	}
}
