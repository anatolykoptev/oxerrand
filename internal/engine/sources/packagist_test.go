package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func TestSearchPackagist_BasicAndScore(t *testing.T) {
	var gotQ string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQ = req.URL.Query().Get("q")
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{
			"results": [
				{"name":"laravel/framework","description":"The Laravel Framework.","url":"https://packagist.org/packages/laravel/framework","repository":"https://github.com/laravel/framework","downloads":549171333,"favers":35282},
				{"name":"spatie/laravel-permission","description":"Permission handling for Laravel 12 and up","url":"https://packagist.org/packages/spatie/laravel-permission","repository":"https://github.com/spatie/laravel-permission","downloads":104403633,"favers":13094}
			],
			"total":2
		}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchPackagist(context.Background(), "laravel")
	if err != nil {
		t.Fatalf("SearchPackagist: %v", err)
	}
	if gotQ != "laravel" {
		t.Errorf("q = %q, want laravel", gotQ)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	if results[0].Title != "laravel/framework" {
		t.Errorf("title[0] = %q, want laravel/framework", results[0].Title)
	}
	if results[0].URL != "https://packagist.org/packages/laravel/framework" {
		t.Errorf("url[0] = %q", results[0].URL)
	}
	if results[0].Score != registryTopScore {
		t.Errorf("score[0] = %f, want %f", results[0].Score, registryTopScore)
	}
	if results[0].Metadata["source"] != "packagist" {
		t.Errorf("metadata source = %q, want packagist", results[0].Metadata["source"])
	}
}

func TestSearchPackagist_EmptyResults(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{"results":[],"total":0}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchPackagist(context.Background(), "nonexistent")
	if err != nil {
		t.Fatalf("SearchPackagist: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("got %d results, want 0", len(results))
	}
}
