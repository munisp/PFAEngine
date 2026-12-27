package geo

// Routing seam: an OSRM/BRouter-compatible HTTP client (ROUTING_URL). When
// the env var is unset (or the service is unreachable/misbehaving) every
// consumer fails open to great-circle (haversine / PostGIS spheroid)
// distances — see Engine.Nearest, which marks the provenance of the numbers
// it returns via BranchDistance.DistanceSource.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/httpsrv"
)

const (
	// routingEnvURL enables the routing client when set (e.g. a self-hosted
	// OSRM: "http://osrm:5000", or BRouter's OSRM-compatible endpoint).
	routingEnvURL = "ROUTING_URL"

	// routingProfile is the OSRM profile used for branch access.
	routingProfile = "driving"

	// routingTimeout bounds a single routing call; callers treat a timeout
	// as a soft-fail and fall back to great-circle distances.
	routingTimeout = 4 * time.Second

	// DistanceSourceHaverine marks great-circle distances (in-memory
	// haversine or PostGIS spheroid ST_Distance — both are "as the crow
	// flies" numbers).
	DistanceSourceHaversine = "haversine"

	// DistanceSourceOSRM marks road-network distances supplied by the
	// routing table service.
	DistanceSourceOSRM = "osrm"
)

// Router is an OSRM/BRouter-compatible client (route/v1 and table/v1).
type Router struct {
	base string
	hc   *http.Client
}

// NewRouter returns a client for base ("" disables — use NewRouterFromEnv for
// the standard wiring).
func NewRouter(base string) *Router {
	return &Router{base: base, hc: &http.Client{Timeout: routingTimeout}}
}

// NewRouterFromEnv returns a router wired from ROUTING_URL, or nil when the
// variable is unset (routing distances disabled platform-wide).
func NewRouterFromEnv() *Router {
	base := httpsrv.Getenv(routingEnvURL, "")
	if base == "" {
		return nil
	}
	return NewRouter(base)
}

// Enabled reports whether the client has an endpoint configured.
func (r *Router) Enabled() bool { return r != nil && r.base != "" }

// routeResponse is the OSRM route/v1 payload (subset).
type routeResponse struct {
	Code   string `json:"code"`
	Routes []struct {
		Distance float64 `json:"distance"` // metres
		Duration float64 `json:"duration"` // seconds
	} `json:"routes"`
}

// Route resolves the driving route between two points and returns road
// distance in kilometres plus the ETA in seconds.
func (r *Router) Route(ctx context.Context, fromLat, fromLng, toLat, toLng float64) (km, seconds float64, err error) {
	if !r.Enabled() {
		return 0, 0, errors.New("routing: disabled")
	}
	coords := fmt.Sprintf("%f,%f;%f,%f", fromLng, fromLat, toLng, toLat)
	u := fmt.Sprintf("%s/route/v1/%s/%s?overview=false", r.base, routingProfile, coords)
	var out routeResponse
	if err := r.get(ctx, u, &out); err != nil {
		return 0, 0, err
	}
	if out.Code != "Ok" || len(out.Routes) == 0 {
		return 0, 0, fmt.Errorf("routing: route returned code %q with %d routes", out.Code, len(out.Routes))
	}
	return out.Routes[0].Distance / 1000.0, out.Routes[0].Duration, nil
}

// tableResponse is the OSRM table/v1 payload (subset). Cells are nullable:
// OSRM emits null for unreachable source→destination pairs.
type tableResponse struct {
	Code      string       `json:"code"`
	Distances [][]*float64 `json:"distances"` // metres
}

// TableDistances returns the driving distance in kilometres from (lat,lng)
// to each target coordinate pair, in argument order. Any null cell or
// protocol error fails the whole call so the caller can fall back to
// great-circle distances uniformly.
func (r *Router) TableDistances(ctx context.Context, lat, lng float64, targets [][2]float64) ([]float64, error) {
	if !r.Enabled() {
		return nil, errors.New("routing: disabled")
	}
	if len(targets) == 0 {
		return nil, errors.New("routing: no targets")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%f,%f", lng, lat) // source first
	for _, t := range targets {
		fmt.Fprintf(&b, ";%f,%f", t[1], t[0])
	}
	u := fmt.Sprintf("%s/table/v1/%s/%s?sources=0&annotations=distance", r.base, routingProfile, b.String())
	var out tableResponse
	if err := r.get(ctx, u, &out); err != nil {
		return nil, err
	}
	if out.Code != "Ok" || len(out.Distances) != 1 || len(out.Distances[0]) != len(targets)+1 {
		return nil, fmt.Errorf("routing: table returned code %q or malformed matrix", out.Code)
	}
	row := out.Distances[0][1:] // cell 0 is source→source
	km := make([]float64, len(row))
	for i, cell := range row {
		if cell == nil {
			return nil, fmt.Errorf("routing: target %d unreachable", i)
		}
		km[i] = *cell / 1000.0
	}
	return km, nil
}

// get performs a GET and JSON-decodes the 200 body.
func (r *Router) get(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := r.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("routing: HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}
