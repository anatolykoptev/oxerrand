package main

import (
	"fmt"
	"log/slog"

	twitter "github.com/anatolykoptev/go-twitter"
	"github.com/prometheus/client_golang/prometheus"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// newOTelMeterProvider builds an OpenTelemetry MeterProvider whose instruments
// are exported through reg. main passes prometheus.DefaultRegisterer, the
// registry kitmetrics.MetricsHandler() serves on PROM_PORT/metrics, so OTel
// series (go-twitter) appear on the existing scrape endpoint with no second
// listener.
func newOTelMeterProvider(reg prometheus.Registerer) (*sdkmetric.MeterProvider, error) {
	exporter, err := otelprom.New(otelprom.WithRegisterer(reg))
	if err != nil {
		return nil, fmt.Errorf("otel prometheus exporter: %w", err)
	}
	return sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter)), nil
}

// initOTelMetrics routes go-twitter's *WithSocial metrics (every Twitter read
// in go-search) to reg. Call once at startup, before any Twitter call.
// Metrics must never break the service: on failure it logs and leaves
// go-twitter on its no-op default.
func initOTelMetrics(reg prometheus.Registerer) {
	mp, err := newOTelMeterProvider(reg)
	if err != nil {
		slog.Warn("otel metrics disabled", slog.Any("error", err))
		return
	}
	twitter.SetSocialMeterProvider(mp)
}
