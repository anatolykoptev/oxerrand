package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
	"math"
)

func TestSearchCratesIO_BasicAndScore(t *testing.T) {
	var gotQ string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQ = req.URL.Query().Get("q")
		if req.Header.Get("User-Agent") == "" {
			t.Error("missing User-Agent header")
		}
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{
			"crates": [
				{"name":"serde","description":"A generic serialization/deserialization framework","max_version":"1.0.228","downloads":1160289638,"repository":"https://github.com/serde-rs/serde"},
				{"name":"serde_json","description":"A JSON serialization file format","max_version":"1.0.140","downloads":950000000,"repository":"https://github.com/serde-rs/serde"}
			],
			"meta":{"total":2}
		}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchCratesIO(context.Background(), "serde")
	if err != nil {
		t.Fatalf("SearchCratesIO: %v", err)
	}
	if gotQ != "serde" {
		t.Errorf("q = %q, want serde", gotQ)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	if results[0].Title != "serde v1.0.228" {
		t.Errorf("title[0] = %q, want serde v1.0.228", results[0].Title)
	}
	if results[0].URL != "https://crates.io/crates/serde" {
		t.Errorf("url[0] = %q, want https://crates.io/crates/serde", results[0].URL)
	}
	if results[0].Score != registryTopScore {
		t.Errorf("score[0] = %f, want %f", results[0].Score, registryTopScore)
	}
	if math.Abs(results[1].Score-(registryTopScore-registryScoreStep)) > 1e-9 {
		t.Errorf("score[1] = %f, want %f", results[1].Score, registryTopScore-registryScoreStep)
	}
	if results[0].Metadata["source"] != "crates_io" {
		t.Errorf("metadata source = %q, want crates_io", results[0].Metadata["source"])
	}
	if results[0].Metadata["repository"] != "https://github.com/serde-rs/serde" {
		t.Errorf("metadata repository = %q", results[0].Metadata["repository"])
	}
}

func TestSearchCratesIO_EmptyResults(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{"crates":[],"meta":{"total":0}}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchCratesIO(context.Background(), "nonexistent")
	if err != nil {
		t.Fatalf("SearchCratesIO: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("got %d results, want 0", len(results))
	}
}

func TestSearchCratesIO_HTTPError(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusInternalServerError)
		_, _ = rec.WriteString(`{"errors":[{"detail":"server error"}]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	_, err := SearchCratesIO(context.Background(), "serde")
	if err == nil {
		t.Fatal("expected error for HTTP 500, got nil")
	}
}
