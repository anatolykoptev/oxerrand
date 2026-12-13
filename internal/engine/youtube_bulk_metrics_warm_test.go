package engine

// youtube_bulk_metrics_warm_test.go — RED→GREEN test for the metrics-audit
// boot-warmup fix (2026-07-01).
//
// Problem: gosearch_youtube_bulk_item_total{result=...}, the inflight gauge,
// and gosearch_transcript_fetch_ytdlp_fails_total are lazily materialized by
// go-kit's promBridge — a label combination with zero observations has no
// series in /metrics at all. All four alerts in
// the alert rule file for the YouTube bulk metrics, kept with the deployment config
// use increase()/comparison over these series, so a go-search restart wipes
// them and the alerts stay inert until the labelled result happens to fire
// for the first time (possibly hours away for the failure/empty-harvest
// paths). warmYouTubeBulkAlertMetrics (metrics.go) fixes this by zero-emitting
// every bounded label at boot.
//
// Two tests, two concerns:
//   - TestInit_WarmsYouTubeBulkAlertMetrics: WIRING — proves Init() actually
//     calls the warm-up (not just that the function exists but is unwired).
//   - TestWarmYouTubeBulkAlertMetrics_PrometheusSeriesAtZero: MECHANISM —
//     proves the warm-up reaches the real Prometheus registry (not just the
//     go-kit local counter store), since that's what the alert rules read.
//
// Revert warmYouTubeBulkAlertMetrics to a no-op (or drop its call from
// Init()) and both tests go RED.

import (
	"testing"
	"time"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func warmMetricsConfig() Config {
	return Config{
		LLMAPIBase:          "http://127.0.0.1:1", // unused: no LLM call made in this test
		LLMAPIKey:           "test-key-warm",
		LLMModel:            "primary-warm",
		LLMTimeout:          5 * time.Second,
		LLMTemperature:      0,
		LLMMaxTokens:        64,
		CrossEncoderEnabled: false,
		FetchTimeout:        5 * time.Second,
		MaxContentChars:     1000,
	}
}

func TestInitMetricsNamespace(t *testing.T) {
	for value, want := range map[string]string{"": "oxerrand", "gosearch": "gosearch"} {
		t.Run(want, func(t *testing.T) {
			snap := snapshotEngine()
			defer restoreEngine(snap)
			original := prometheus.DefaultRegisterer
			defer func() { prometheus.DefaultRegisterer = original }()
			registry := prometheus.NewRegistry()
			prometheus.DefaultRegisterer = registry
			t.Setenv("METRICS_NAMESPACE", value)
			Init(warmMetricsConfig())
			families, err := registry.Gather()
			if err != nil {
				t.Fatal(err)
			}
			name := want + "_" + MetricYouTubeBulkInflight
			for _, family := range families {
				if family.GetName() == name {
					return
				}
			}
			t.Errorf("missing Prometheus series %s", name)
		})
	}
}

// TestInit_WarmsYouTubeBulkAlertMetrics proves the real Init() path performs
// the warm-up, using the same minimal Init() config already exercised by
// TestInit_RealWiring_FailsOverAndBumpsMetric (init_real_wiring_test.go) —
// no LLM call is made here, only the metrics-registry side effect matters.
func TestInit_WarmsYouTubeBulkAlertMetrics(t *testing.T) {
	snap := snapshotEngine()
	defer restoreEngine(snap)

	Init(warmMetricsConfig())

	snapshot := reg.Snapshot()
	for _, result := range youtubeBulkItemResults {
		key := MetricYouTubeBulkItem + "{result=" + result + "}"
		v, ok := snapshot[key]
		if !ok {
			t.Errorf("Init(): %s missing from reg.Snapshot() — warmYouTubeBulkAlertMetrics not wired into Init()", key)
			continue
		}
		if v != 0 {
			t.Errorf("Init(): %s = %d, want 0 (warm-up must not perturb real counts)", key, v)
		}
	}

	if _, ok := snapshot[MetricTranscriptYtDlpFail]; !ok {
		t.Errorf("Init(): %s missing from reg.Snapshot() after warm-up", MetricTranscriptYtDlpFail)
	}

	gauges := reg.GaugeSnapshot()
	gv, ok := gauges[MetricYouTubeBulkInflight]
	if !ok {
		t.Fatalf("Init(): %s missing from reg.GaugeSnapshot() after warm-up", MetricYouTubeBulkInflight)
	}
	if gv != 0 {
		t.Errorf("Init(): %s = %v, want 0", MetricYouTubeBulkInflight, gv)
	}
}

// TestWarmYouTubeBulkAlertMetrics_PrometheusSeriesAtZero proves the warm-up
// reaches prometheus.DefaultRegisterer (what /metrics actually serves), not
// just go-kit's in-process counter map. Uses an isolated prom-backed
// *kitmetrics.Registry under the fleet deployment namespace —
// safe to run alongside other tests: go-kit's registerOrCollide reuses an
// already-registered collector instead of panicking (prom.go/prom_bridge.go),
// and no other test in this package drives real traffic through these
// specific series.
func TestWarmYouTubeBulkAlertMetrics_PrometheusSeriesAtZero(t *testing.T) {
	origReg := reg
	defer func() { reg = origReg }()

	reg = kitmetrics.NewPrometheusRegistry("gosearch")

	warmYouTubeBulkAlertMetrics()

	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	families := make(map[string]*dto.MetricFamily, len(mfs))
	for _, mf := range mfs {
		families[mf.GetName()] = mf
	}

	itemFamily, ok := families["gosearch_youtube_bulk_item_total"]
	if !ok {
		t.Fatal("gosearch_youtube_bulk_item_total family not found in Gather() after warm-up")
	}
	seenResults := make(map[string]float64, len(youtubeBulkItemResults))
	for _, m := range itemFamily.GetMetric() {
		for _, lp := range m.GetLabel() {
			if lp.GetName() == "result" {
				seenResults[lp.GetValue()] = m.GetCounter().GetValue()
			}
		}
	}
	for _, result := range youtubeBulkItemResults {
		v, ok := seenResults[result]
		if !ok {
			t.Errorf("gosearch_youtube_bulk_item_total{result=%s} not present in Gather() after warm-up — alert query would be blind to this label post-restart", result)
			continue
		}
		if v != 0 {
			t.Errorf("gosearch_youtube_bulk_item_total{result=%s} = %v, want 0", result, v)
		}
	}

	inflightFamily, ok := families["gosearch_youtube_bulk_concurrency_inflight"]
	if !ok {
		t.Fatal("gosearch_youtube_bulk_concurrency_inflight family not found in Gather() after warm-up")
	}
	if got := inflightFamily.GetMetric()[0].GetGauge().GetValue(); got != 0 {
		t.Errorf("gosearch_youtube_bulk_concurrency_inflight = %v, want 0", got)
	}

	ytdlpFamily, ok := families["gosearch_transcript_fetch_ytdlp_fails_total"]
	if !ok {
		t.Fatal("gosearch_transcript_fetch_ytdlp_fails_total family not found in Gather() after warm-up")
	}
	if got := ytdlpFamily.GetMetric()[0].GetCounter().GetValue(); got != 0 {
		t.Errorf("gosearch_transcript_fetch_ytdlp_fails_total = %v, want 0", got)
	}
}
