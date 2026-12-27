package geo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// osrmFixture serves canned OSRM route/v1 and table/v1 replies. tableBody
// must cover: source (query point) + one destination per branch.
func osrmFixture(t *testing.T, routeBody, tableBody string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case len(r.URL.Path) >= 6 && r.URL.Path[:6] == "/route":
			_, _ = w.Write([]byte(routeBody))
		case len(r.URL.Path) >= 6 && r.URL.Path[:6] == "/table":
			_, _ = w.Write([]byte(tableBody))
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
}

func TestRouteFixtureHappyPath(t *testing.T) {
	srv := osrmFixture(t,
		`{"code":"Ok","routes":[{"distance":21340.5,"duration":1832.1}]}`,
		`{"code":"Ok","distances":[[0,0]]}`)
	defer srv.Close()

	r := NewRouter(srv.URL)
	km, sec, err := r.Route(context.Background(), lagosIslandLat, lagosIslandLng, ikejaLat, ikejaLng)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if km < 21.3 || km > 21.4 {
		t.Fatalf("Route distance = %.3f km, want ~21.34 km", km)
	}
	if sec != 1832.1 {
		t.Fatalf("Route duration = %v s, want 1832.1", sec)
	}
}

func TestTableFixtureHappyPath(t *testing.T) {
	// Source + 3 destinations; metres.
	srv := osrmFixture(t, `{"code":"Ok"}`,
		`{"code":"Ok","distances":[[0, 0, 22100.4, 551230.7]]}`)
	defer srv.Close()

	r := NewRouter(srv.URL)
	km, err := r.TableDistances(context.Background(), lagosIslandLat, lagosIslandLng, [][2]float64{
		{lagosIslandLat, lagosIslandLng},
		{ikejaLat, ikejaLng},
		{abujaLat, abujaLng},
	})
	if err != nil {
		t.Fatalf("TableDistances: %v", err)
	}
	if len(km) != 3 || km[0] != 0 || km[1] < 22.0 || km[1] > 22.2 || km[2] < 551.2 || km[2] > 551.3 {
		t.Fatalf("TableDistances = %v", km)
	}
}

// TestNearestRoutingOverlay proves the routing table re-scores nearest-branch
// distances and marks them with the "osrm" provenance.
func TestNearestRoutingOverlay(t *testing.T) {
	srv := osrmFixture(t, `{"code":"Ok"}`,
		`{"code":"Ok","distances":[[0, 9000.0, 26000.0, 560000.0]]}`)
	defer srv.Close()

	e := New(newBranchEngine(t), nil)
	e.SetRouter(NewRouter(srv.URL))
	out := e.Nearest("t1", lagosIslandLat, lagosIslandLng, 3)
	if len(out) != 3 {
		t.Fatalf("Nearest returned %d, want 3", len(out))
	}
	for _, bd := range out {
		if bd.DistanceSource != DistanceSourceOSRM {
			t.Fatalf("DistanceSource = %q, want %q", bd.DistanceSource, DistanceSourceOSRM)
		}
	}
	// Road distances from the fixture must replace the great-circle ones.
	if out[0].DistanceKm != 9.0 || out[1].DistanceKm != 26.0 || out[2].DistanceKm != 560.0 {
		t.Fatalf("overlay distances = %v/%v/%v",
			out[0].DistanceKm, out[1].DistanceKm, out[2].DistanceKm)
	}
}

// TestNearestRoutingFailOpen covers timeout, malformed payload, unreachable
// (null cell) and disabled router: all must keep the haversine numbers and
// provenance.
func TestNearestRoutingFailOpen(t *testing.T) {
	sleepy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * routingTimeout) // force client timeout
	}))
	defer sleepy.Close()

	malformed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{not json`))
	}))
	defer malformed.Close()

	nullCell := osrmFixture(t, `{"code":"Ok"}`,
		`{"code":"Ok","distances":[[0, null, null, null]]}`)
	defer nullCell.Close()

	for name, base := range map[string]string{
		"timeout":   sleepy.URL,
		"malformed": malformed.URL,
		"null-cell": nullCell.URL,
		"empty":     "",
	} {
		t.Run(name, func(t *testing.T) {
			e := New(newBranchEngine(t), nil)
			e.SetRouter(NewRouter(base))
			out := e.Nearest("t1", lagosIslandLat, lagosIslandLng, 3)
			if len(out) != 3 {
				t.Fatalf("Nearest returned %d, want 3", len(out))
			}
			for _, bd := range out {
				if bd.DistanceSource != DistanceSourceHaversine {
					t.Fatalf("DistanceSource = %q, want %q (fail-open)", bd.DistanceSource, DistanceSourceHaversine)
				}
			}
			// Distances must still be the great-circle ones: Ikeja ~18 km.
			if out[1].DistanceKm < 15 || out[1].DistanceKm > 25 {
				t.Fatalf("fail-open distance = %.2f km, want ~18 km", out[1].DistanceKm)
			}
		})
	}
}

func TestRouterDisabled(t *testing.T) {
	var nilR *Router
	if nilR.Enabled() {
		t.Fatal("nil router reported enabled")
	}
	r := NewRouter("")
	if _, _, err := r.Route(context.Background(), 0, 0, 1, 1); err == nil {
		t.Fatal("disabled router Route returned nil error")
	}
	if _, err := r.TableDistances(context.Background(), 0, 0, [][2]float64{{1, 1}}); err == nil {
		t.Fatal("disabled router TableDistances returned nil error")
	}
	t.Setenv("ROUTING_URL", "http://osrm.internal:5000")
	if rr := NewRouterFromEnv(); rr == nil || !rr.Enabled() {
		t.Fatal("ROUTING_URL set: router not enabled")
	}
	t.Setenv("ROUTING_URL", "")
	if rr := NewRouterFromEnv(); rr != nil {
		t.Fatal("ROUTING_URL unset: want nil router")
	}
}

// Ensure the branch registry is untouched by routing (it only re-scores).
func TestNearestRoutingDoesNotMutateBranches(t *testing.T) {
	srv := osrmFixture(t, `{"code":"Ok"}`,
		`{"code":"Ok","distances":[[0, 1.0, 2.0, 3.0]]}`)
	defer srv.Close()
	be := newBranchEngine(t)
	e := New(be, nil)
	e.SetRouter(NewRouter(srv.URL))
	_ = e.Nearest("t1", lagosIslandLat, lagosIslandLng, 3)
	for _, b := range be.Branches("t1", "") {
		if b.Name == "Kano (no geo)" {
			continue
		}
		if (b.Lat == 0 && b.Lng == 0) || !ValidCoord(b.Lat, b.Lng) {
			t.Fatalf("branch registry mutated: %+v", b)
		}
	}
}
