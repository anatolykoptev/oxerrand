package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func TestSearchRubyGems_BasicAndScore(t *testing.T) {
	var gotQuery string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQuery = req.URL.Query().Get("query")
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`[
			{"name":"rails","version":"8.1.3","description":"Full-stack web application framework","project_uri":"https://rubygems.org/gems/rails","source_code_uri":"https://github.com/rails/rails/tree/v8.1.3","downloads":763714159},
			{"name":"railties","version":"8.1.3","description":"Rails: a tiny rocket","project_uri":"https://rubygems.org/gems/railties","source_code_uri":"https://github.com/rails/rails/tree/v8.1.3","downloads":700000000}
		]`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchRubyGems(context.Background(), "rails")
	if err != nil {
		t.Fatalf("SearchRubyGems: %v", err)
	}
	if gotQuery != "rails" {
		t.Errorf("query = %q, want rails", gotQuery)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	if results[0].Title != "rails v8.1.3" {
		t.Errorf("title[0] = %q, want rails v8.1.3", results[0].Title)
	}
	if results[0].URL != "https://rubygems.org/gems/rails" {
		t.Errorf("url[0] = %q", results[0].URL)
	}
	if results[0].Score != registryTopScore {
		t.Errorf("score[0] = %f, want %f", results[0].Score, registryTopScore)
	}
	if results[0].Metadata["source"] != "rubygems" {
		t.Errorf("metadata source = %q, want rubygems", results[0].Metadata["source"])
	}
}

func TestSearchRubyGems_TrimsToLimit(t *testing.T) {
	// RubyGems returns up to 30 per page; verify we trim to rubygemsLimit (5).
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		var items string
		for i := 0; i < 10; i++ {
			if i > 0 {
				items += ","
			}
			items += `{"name":"gem` + string(rune('0'+i)) + `","version":"1.0","project_uri":"https://rubygems.org/gems/gem` + string(rune('0'+i)) + `","downloads":100}`
		}
		_, _ = rec.WriteString("[" + items + "]")
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchRubyGems(context.Background(), "gem")
	if err != nil {
		t.Fatalf("SearchRubyGems: %v", err)
	}
	if len(results) != rubygemsLimit {
		t.Fatalf("got %d results, want %d", len(results), rubygemsLimit)
	}
}

func TestSearchRubyGems_EmptyResults(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`[]`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchRubyGems(context.Background(), "nonexistent")
	if err != nil {
		t.Fatalf("SearchRubyGems: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("got %d results, want 0", len(results))
	}
}
