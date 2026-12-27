package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/munisp/pfaengine/internal/geo"
)

// geocodeFixture serves a canned Nominatim reply for any search.
func geocodeFixture(t *testing.T, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
}

// TestBranchAddGeocodesWhenCoordsAbsent proves the geocoding seam behind
// GEOCODE_URL: a branch added without coordinates gets resolved through the
// (fixture) geocoder and lands in nearest-branch reads.
func TestBranchAddGeocodesWhenCoordsAbsent(t *testing.T) {
	srv := geocodeFixture(t, `[{"lat":"6.4541","lon":"3.3947"}]`)
	defer srv.Close()

	d := newTestDeps()
	d.geocoder = geo.NewGeocoder(srv.URL)
	h := d.handler()

	rr := do(t, h, "POST", "/api/v1/branches", "t1",
		`{"name":"CMS Branch","city":"Lagos","state":"Lagos","address":"CMS Bus Stop"}`)
	if rr.Code != 201 {
		t.Fatalf("branch add: %d %s", rr.Code, rr.Body)
	}
	var b map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if b["lat"] != 6.4541 || b["lng"] != 3.3947 {
		t.Fatalf("branch not geocoded on add: %s", rr.Body)
	}

	// The geocoded branch must be visible to nearest-branch reads, carrying
	// the haversine provenance (no router wired in tests).
	rr = do(t, h, "GET", "/api/v1/geo/branches/nearest?lat=6.4541&lng=3.3947", "t1", "")
	if rr.Code != 200 {
		t.Fatalf("nearest: %d %s", rr.Code, rr.Body)
	}
	var out []map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 {
		t.Fatalf("nearest returned %d, want 1: %s", len(out), rr.Body)
	}
	if out[0]["distance_source"] != "haversine" {
		t.Fatalf("distance_source = %v, want haversine", out[0]["distance_source"])
	}
}

// TestBranchAddGeocoderDisabledKeepsCoordsAbsent verifies the seam is a
// no-op (and never fails the request) when the geocoder is disabled.
func TestBranchAddGeocoderDisabledKeepsCoordsAbsent(t *testing.T) {
	d := newTestDeps() // geocoder nil = GEOCODE_URL unset
	h := d.handler()
	rr := do(t, h, "POST", "/api/v1/branches", "t1",
		`{"name":"Kano Branch","city":"Kano","state":"Kano","address":"1 Zoo Rd"}`)
	if rr.Code != 201 {
		t.Fatalf("branch add: %d %s", rr.Code, rr.Body)
	}
	var b map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if b["lat"] != 0.0 || b["lng"] != 0.0 {
		t.Fatalf("disabled geocoder changed coords: %s", rr.Body)
	}
}

// TestBranchGeocodeRoute covers the explicit backfill endpoint: 503 when
// the geocoder is disabled, 404 for a missing branch, and a successful
// resolve otherwise.
func TestBranchGeocodeRoute(t *testing.T) {
	d := newTestDeps()
	h := d.handler()

	rr := do(t, h, "POST", "/api/v1/branches", "t1",
		`{"name":"Ikeja","city":"Lagos","state":"Lagos","address":"1 Allen Ave"}`)
	if rr.Code != 201 {
		t.Fatalf("branch add: %d %s", rr.Code, rr.Body)
	}
	var b map[string]any
	json.Unmarshal(rr.Body.Bytes(), &b)
	id := b["id"].(string)

	// Disabled geocoder → 503 GEOCODING_DISABLED.
	rr = do(t, h, "POST", "/api/v1/branches/"+id+"/geocode", "t1", "")
	if rr.Code != 503 {
		t.Fatalf("geocode disabled: %d %s, want 503", rr.Code, rr.Body)
	}

	// Unknown branch → 404.
	srv := geocodeFixture(t, `[{"lat":"6.6018","lon":"3.3515"}]`)
	defer srv.Close()
	d.geocoder = geo.NewGeocoder(srv.URL)
	rr = do(t, h, "POST", "/api/v1/branches/br-9999/geocode", "t1", "")
	if rr.Code != 404 {
		t.Fatalf("geocode unknown branch: %d, want 404", rr.Code)
	}

	// Happy path: geocoded=true and coords land on the branch.
	rr = do(t, h, "POST", "/api/v1/branches/"+id+"/geocode", "t1", "")
	if rr.Code != 200 {
		t.Fatalf("geocode: %d %s", rr.Code, rr.Body)
	}
	var resp struct {
		Branch   map[string]any `json:"branch"`
		Geocoded bool           `json:"geocoded"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Geocoded || resp.Branch["lat"] != 6.6018 || resp.Branch["lng"] != 3.3515 {
		t.Fatalf("geocode response: %s", rr.Body)
	}

	// Idempotent: a second call resolves nothing new.
	rr = do(t, h, "POST", "/api/v1/branches/"+id+"/geocode", "t1", "")
	if rr.Code != 200 {
		t.Fatalf("geocode again: %d", rr.Code)
	}
	json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp.Geocoded {
		t.Fatalf("already-geocoded branch reported geocoded=true: %s", rr.Body)
	}
}
