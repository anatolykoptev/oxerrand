package engine

import (
	"testing"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/prometheus/client_golang/prometheus"
)

// TestFetchMetricsWired verifies that go-engine v1.13.0 NewPromMetrics
// registers the four expected metric families on a prometheus.Registerer
// without error, and that WithMetrics accepts the result (no panic).
//
// Wiring in Init() uses prometheus.DefaultRegisterer; here we use an isolated
// registry so parallel test runs cannot collide with each other or with a live
// DefaultRegisterer from previous tests.
func TestFetchMetricsWired(t *testing.T) {
	reg := prometheus.NewRegistry()

	tierMet, err := fetch.NewPromMetrics(reg)
	if err != nil {
		t.Fatalf("NewPromMetrics: unexpected registration error: %v", err)
	}
	if tierMet == nil {
		t.Fatal("NewPromMetrics returned nil metrics")
	}

	// WithMetrics must accept the result without panic.
	opt := fetch.WithMetrics(tierMet)
	if opt == nil {
		t.Fatal("fetch.WithMetrics returned nil option")
	}

	// Metric families are registered even before observations. Gauge shows up
	// in Gather; counter vecs appear only after a label combination is observed
	// so we check that at least the Gauge is present.
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	found := false
	for _, mf := range mfs {
		if mf.GetName() == "go_engine_fetch_direct_block_cache_hosts" {
			found = true
			break
		}
	}
	if !found {
		t.Error("go_engine_fetch_direct_block_cache_hosts gauge not found in registry after NewPromMetrics")
	}
}
