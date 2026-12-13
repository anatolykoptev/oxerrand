package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func TestSearchPkgGoDev_BasicAndScore(t *testing.T) {
	var gotQ string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQ = req.URL.Query().Get("q")
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{
			"items": [
				{"packagePath":"github.com/google/uuid","modulePath":"github.com/google/uuid","version":"v1.6.0","synopsis":"Package uuid generates and inspects UUIDs."},
				{"packagePath":"github.com/pborman/uuid","modulePath":"github.com/pborman/uuid","version":"v1.2.1","synopsis":"The uuid package generates and inspects UUIDs."}
			],
			"total":2
		}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchPkgGoDev(context.Background(), "uuid")
	if err != nil {
		t.Fatalf("SearchPkgGoDev: %v", err)
	}
	if gotQ != "uuid" {
		t.Errorf("q = %q, want uuid", gotQ)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	if results[0].Title != "github.com/google/uuid@v1.6.0" {
		t.Errorf("title[0] = %q, want github.com/google/uuid@v1.6.0", results[0].Title)
	}
	if results[0].URL != "https://pkg.go.dev/github.com/google/uuid" {
		t.Errorf("url[0] = %q", results[0].URL)
	}
	if results[0].Score != registryTopScore {
		t.Errorf("score[0] = %f, want %f", results[0].Score, registryTopScore)
	}
	if results[0].Metadata["source"] != "pkg_go_dev" {
		t.Errorf("metadata source = %q, want pkg_go_dev", results[0].Metadata["source"])
	}
}

func TestSearchPkgGoDev_EmptyResults(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{"items":[],"total":0}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchPkgGoDev(context.Background(), "nonexistent")
	if err != nil {
		t.Fatalf("SearchPkgGoDev: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("got %d results, want 0", len(results))
	}
}
