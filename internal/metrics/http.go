package metrics

import "net/http"

// Handler returns an http.Handler serving the registry in Prometheus text
// exposition format (Content-Type text/plain; version=0.0.4), suitable for
// mounting directly on a mux or behind a scraper-only listener.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		r.Write(w)
	})
}
