package geo

// Geocoding seam: a Nominatim-compatible HTTP client (GEOCODE_URL). When the
// env var is unset the client is disabled and every call site soft-fails.
// The client honours the Nominatim usage policy: an identifying User-Agent
// and a self-imposed 1 request/second throttle. All lookups are advisory —
// callers must treat a miss as "leave the record as-is", never as an error.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/httpsrv"
)

const (
	// geocodeEnvURL enables the geocoder when set (e.g. a self-hosted
	// Nominatim: "http://nominatim:8080", or the public
	// "https://nominatim.openstreetmap.org" for low-volume backfill).
	geocodeEnvURL = "GEOCODE_URL"

	// geocodeUserAgent identifies us per the Nominatim usage policy.
	geocodeUserAgent = "PFAEngine/1.0 (branch geocoding; github.com/munisp/pfaengine)"

	// geocodeTimeout bounds a single lookup.
	geocodeTimeout = 5 * time.Second

	// geocodeMinInterval is the self-throttle: max 1 request/second.
	geocodeMinInterval = time.Second
)

// Geocoder is a Nominatim-compatible search client.
type Geocoder struct {
	base string
	hc   *http.Client

	mu   sync.Mutex
	last time.Time
}

// NewGeocoder returns a client for base ("" disables — use NewGeocoderFromEnv
// for the standard wiring).
func NewGeocoder(base string) *Geocoder {
	return &Geocoder{base: base, hc: &http.Client{Timeout: geocodeTimeout}}
}

// NewGeocoderFromEnv returns a geocoder wired from GEOCODE_URL, or nil when
// the variable is unset (geocoding disabled platform-wide).
func NewGeocoderFromEnv() *Geocoder {
	base := httpsrv.Getenv(geocodeEnvURL, "")
	if base == "" {
		return nil
	}
	return NewGeocoder(base)
}

// Enabled reports whether the client has an endpoint configured.
func (g *Geocoder) Enabled() bool { return g != nil && g.base != "" }

// Geocode resolves a free-form address to WGS84 coordinates. ok=false is a
// soft-fail (disabled, unreachable, malformed, or no result) — never an
// error worth failing a request over.
func (g *Geocoder) Geocode(ctx context.Context, query string) (lat, lng float64, ok bool) {
	if !g.Enabled() || query == "" {
		return 0, 0, false
	}
	g.throttle()
	u := g.base + "/search?q=" + url.QueryEscape(query) + "&format=jsonv2&limit=1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, 0, false
	}
	req.Header.Set("User-Agent", geocodeUserAgent)
	resp, err := g.hc.Do(req)
	if err != nil {
		return 0, 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, false
	}
	// Nominatim /search returns an array of {lat, lon} strings.
	var hits []struct {
		Lat string `json:"lat"`
		Lon string `json:"lon"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&hits); err != nil || len(hits) == 0 {
		return 0, 0, false
	}
	lat, errLat := strconv.ParseFloat(hits[0].Lat, 64)
	lng, errLng := strconv.ParseFloat(hits[0].Lon, 64)
	if errLat != nil || errLng != nil || !ValidCoord(lat, lng) {
		return 0, 0, false
	}
	return lat, lng, true
}

// throttle enforces the 1 req/s Nominatim policy across callers.
func (g *Geocoder) throttle() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if d := time.Since(g.last); d < geocodeMinInterval {
		time.Sleep(geocodeMinInterval - d)
	}
	g.last = time.Now()
}
