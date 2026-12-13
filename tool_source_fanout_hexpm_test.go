package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

type fanoutRoundTripFunc func(*http.Request) (*http.Response, error)

func (f fanoutRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestSharedCodeSourceTasks_HexPMWired proves the hexpm leg is wired into the
// source=code fan-out: with engine.HTTPClient() redirected to a stub, exactly
// one collected result across all legs carries Metadata["source"] == "hexpm".
// Every other leg is answered with HTTP 500 so it degrades to nil without
// reaching the real network.
func TestSharedCodeSourceTasks_HexPMWired(t *testing.T) {
	initTestEngine(t)

	rt := fanoutRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Host, "hex.pm") {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			_, _ = rec.WriteString(`[
				{"name":"phoenix","latest_stable_version":"1.8.17","html_url":"https://hex.pm/packages/phoenix","meta":{"description":"web framework","links":{"GitHub":"https://github.com/phoenixframework/phoenix"}},"downloads":{"all":42,"recent":7}}
			]`)
			return rec.Result(), nil
		}
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusInternalServerError)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	tasks := sharedCodeSourceTasks(context.Background(), "phoenix", "test", func() []engine.SearxngResult {
		return nil
	})

	collected := 0
	for _, task := range tasks {
		for _, res := range task() {
			if res.Metadata["source"] == "hexpm" {
				collected++
			}
		}
	}
	if collected != 1 {
		t.Fatalf("got %d hexpm results across fan-out, want exactly 1", collected)
	}
}
