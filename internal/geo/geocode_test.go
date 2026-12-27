package geo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// nominatimFixture serves canned Nominatim /search replies and records the
// User-Agent of the last request.
func nominatimFixture(t *testing.T, body string, status int, ua *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ua != nil {
			*ua = r.Header.Get("User-Agent")
		}
		if !strings.HasPrefix(r.URL.Path, "/search") {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func TestGeocodeFixtureHappyPath(t *testing.T) {
	var ua string
	srv := nominatimFixture(t, `[{"lat":"6.4541","lon":"3.3947","display_name":"CMS, Lagos Island"}]`, 200, &ua)
	defer srv.Close()

	g := NewGeocoder(srv.URL)
	lat, lng, ok := g.Geocode(context.Background(), "CMS, Lagos Island, Lagos, Nigeria")
	if !ok {
		t.Fatal("Geocode soft-failed on a valid fixture")
	}
	if lat != 6.4541 || lng != 3.3947 {
		t.Fatalf("Geocode = (%v,%v), want (6.4541,3.3947)", lat, lng)
	}
	if !strings.Contains(ua, "PFAEngine") {
		t.Fatalf("User-Agent %q does not identify PFAEngine (Nominatim policy)", ua)
	}
}

func TestGeocodeSoftFailures(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		status int
	}{
		{"empty result set", `[]`, 200},
		{"malformed json", `{not json`, 200},
		{"server error", `{"error":"boom"}`, 500},
		{"impossible coords", `[{"lat":"91","lon":"3"}]`, 200},
		{"non-numeric coords", `[{"lat":"abc","lon":"3.39"}]`, 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := nominatimFixture(t, tc.body, tc.status, nil)
			defer srv.Close()
			g := NewGeocoder(srv.URL)
			if _, _, ok := g.Geocode(context.Background(), "Lagos"); ok {
				t.Fatal("Geocode returned ok=true, want soft-fail")
			}
		})
	}

	// Disabled client (no base URL) is always a soft-fail.
	if _, _, ok := NewGeocoder("").Geocode(context.Background(), "Lagos"); ok {
		t.Fatal("disabled geocoder returned ok=true")
	}
	var nilG *Geocoder
	if nilG.Enabled() {
		t.Fatal("nil geocoder reported enabled")
	}
}

func TestGeocodeThrottle(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	g := NewGeocoder(srv.URL)
	start := time.Now()
	for i := 0; i < 3; i++ {
		g.Geocode(context.Background(), "Lagos")
	}
	if d := time.Since(start); d < 2*time.Second {
		t.Fatalf("3 lookups took %v — 1 req/s throttle not enforced", d)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("fixture saw %d calls, want 3", got)
	}
}

func TestNewGeocoderFromEnv(t *testing.T) {
	t.Setenv("GEOCODE_URL", "")
	if g := NewGeocoderFromEnv(); g != nil {
		t.Fatalf("GEOCODE_URL unset: got %+v, want nil (disabled)", g)
	}
	t.Setenv("GEOCODE_URL", "http://nominatim.internal:8080")
	g := NewGeocoderFromEnv()
	if g == nil || !g.Enabled() {
		t.Fatal("GEOCODE_URL set: geocoder not enabled")
	}
}
