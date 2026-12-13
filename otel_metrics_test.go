package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	twitter "github.com/anatolykoptev/go-twitter"
	"github.com/anatolykoptev/go-twitter/social"
	"github.com/prometheus/client_golang/prometheus"
)

// TestInitOTelMetrics_TwitterSeriesOnMetricsHandler is the startup-wiring
// guard: after initOTelMetrics, a go-twitter *WithSocial call must leave a
// twitter_client_request_duration_seconds series on the handler PROM_PORT
// serves (kitmetrics.MetricsHandler, default registry).
//
// The credential service is faked; the leased account's proxy is a closed
// loopback port (blocked by go-stealth's SSRF guard), so the request fails at
// the transport layer without reaching x.com. A recorded attempt, whatever
// its outcome, is all this asserts. It does not cover the live x.com response
// path, the pool gauge, or that main() actually calls initOTelMetrics.
func TestInitOTelMetrics_TwitterSeriesOnMetricsHandler(t *testing.T) {
	credSvc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost { // ReportUsage
			w.WriteHeader(http.StatusOK)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "acc-1",
			"credentials": map[string]string{"username": "u", "auth_token": "a", "ct0": "c"},
			"proxy":       "http://127.0.0.1:1",
			"expires_in":  60,
		})
	}))
	defer credSvc.Close()

	initOTelMetrics(prometheus.DefaultRegisterer)

	// The call keeps retrying other accounts after the first failed attempt;
	// poll for the series, then cancel so the test does not wait out the loop.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := social.NewClient(credSvc.URL, "tok", "go-search-test")
		_, _ = twitter.GetUserWithSocial(ctx, sc, "jack")
	}()
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		rec := httptest.NewRecorder()
		kitmetrics.MetricsHandler().ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", nil))
		if strings.Contains(rec.Body.String(), "twitter_client_request_duration_seconds") {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatal("no twitter_client_request_duration_seconds series on /metrics after initOTelMetrics + a *WithSocial call")
}
