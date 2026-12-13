package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func TestSearchNPM_BasicAndScore(t *testing.T) {
	var gotText string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotText = req.URL.Query().Get("text")
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{
			"objects": [
				{
					"package": {
						"name":"react","version":"19.2.7","description":"React is a JavaScript library for building user interfaces.",
						"links":{"npm":"https://www.npmjs.com/package/react","repository":"git+https://github.com/facebook/react.git","homepage":"https://react.dev/"}
					},
					"score":{"final":2267.6,"detail":{"popularity":1,"quality":1,"maintenance":1}}
				},
				{
					"package": {
						"name":"react-dom","version":"19.2.7","description":"React DOM.",
						"links":{"npm":"https://www.npmjs.com/package/react-dom","repository":"git+https://github.com/facebook/react.git"}
					},
					"score":{"final":2000,"detail":{"popularity":0.95,"quality":0.9,"maintenance":1}}
				}
			],
			"total":2
		}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchNPM(context.Background(), "react")
	if err != nil {
		t.Fatalf("SearchNPM: %v", err)
	}
	if gotText != "react" {
		t.Errorf("text = %q, want react", gotText)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	if results[0].Title != "react v19.2.7" {
		t.Errorf("title[0] = %q, want react v19.2.7", results[0].Title)
	}
	if results[0].URL != "https://www.npmjs.com/package/react" {
		t.Errorf("url[0] = %q", results[0].URL)
	}
	if results[0].Score != registryTopScore {
		t.Errorf("score[0] = %f, want %f", results[0].Score, registryTopScore)
	}
	if results[0].Metadata["source"] != "npm" {
		t.Errorf("metadata source = %q, want npm", results[0].Metadata["source"])
	}
	if results[0].Metadata["repository"] != "git+https://github.com/facebook/react.git" {
		t.Errorf("metadata repository = %q", results[0].Metadata["repository"])
	}
}

func TestSearchNPM_EmptyResults(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{"objects":[],"total":0}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchNPM(context.Background(), "nonexistent")
	if err != nil {
		t.Fatalf("SearchNPM: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("got %d results, want 0", len(results))
	}
}

func TestSearchNPM_HTTPError(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusServiceUnavailable)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	_, err := SearchNPM(context.Background(), "react")
	if err == nil {
		t.Fatal("expected error for HTTP 503, got nil")
	}
}
