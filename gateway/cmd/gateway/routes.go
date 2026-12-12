package main

import (
	"net/http"

	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
)

// publicMux is the client-facing handler: the Messages API and a health probe. It never
// serves metrics, which expose feature names, models and spend.
func publicMux(api http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.Handle("/", api)
	return mux
}

// metricsMux serves the Prometheus scrape endpoint on its own listener.
func metricsMux(m *metrics.Metrics) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler())
	return mux
}
