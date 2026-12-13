package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func TestSearchNuGet_BasicAndScore(t *testing.T) {
	var gotQ string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQ = req.URL.Query().Get("q")
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{
			"totalHits": 35,
			"data": [
				{"id":"Serde","version":"0.17.0","description":"Serde.NET is a multi-format serialization library inspired by Rust's serde crate.","title":"Serde","projectUrl":"https://commentout.com/serde-dn","totalDownloads":64733},
				{"id":"Serde.Json","version":"1.0.0","description":"JSON support for Serde.NET","title":"Serde.Json","projectUrl":"","totalDownloads":12000}
			]
		}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchNuGet(context.Background(), "serde")
	if err != nil {
		t.Fatalf("SearchNuGet: %v", err)
	}
	if gotQ != "serde" {
		t.Errorf("q = %q, want serde", gotQ)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	if results[0].Title != "Serde v0.17.0" {
		t.Errorf("title[0] = %q, want Serde v0.17.0", results[0].Title)
	}
	if results[0].URL != "https://www.nuget.org/packages/Serde" {
		t.Errorf("url[0] = %q", results[0].URL)
	}
	if results[0].Score != registryTopScore {
		t.Errorf("score[0] = %f, want %f", results[0].Score, registryTopScore)
	}
	if results[0].Metadata["source"] != "nuget" {
		t.Errorf("metadata source = %q, want nuget", results[0].Metadata["source"])
	}
}

func TestSearchNuGet_EmptyResults(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{"totalHits":0,"data":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchNuGet(context.Background(), "nonexistent")
	if err != nil {
		t.Fatalf("SearchNuGet: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("got %d results, want 0", len(results))
	}
}
