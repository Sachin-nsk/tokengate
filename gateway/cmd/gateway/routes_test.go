package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sachin-nsk/tokengate/gateway/internal/metrics"
)

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func TestMetricsAreNotServedToClients(t *testing.T) {
	api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	pub := publicMux(api)

	if w := get(pub, "/healthz"); w.Code != http.StatusOK {
		t.Fatalf("healthz %d", w.Code)
	}
	// /metrics falls through to the Messages API handler (which answers 404 itself); it is
	// never the Prometheus endpoint.
	if w := get(pub, "/metrics"); w.Code != http.StatusTeapot || w.Body.Len() != 0 {
		t.Fatalf("public /metrics served %d %q", w.Code, w.Body.String())
	}
}

func TestMetricsListenerServesOnlyMetrics(t *testing.T) {
	m := metrics.New()
	m.InFlight.Set(7)
	mm := metricsMux(m)
	w := get(mm, "/metrics")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "tokengate_in_flight_requests 7") {
		t.Fatalf("metrics %d %q", w.Code, w.Body.String())
	}
	if w := get(mm, "/v1/messages"); w.Code != http.StatusNotFound {
		t.Fatalf("metrics listener served %d for an API path", w.Code)
	}
}
