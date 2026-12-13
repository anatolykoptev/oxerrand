package sources

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func TestSearchHexPM_BasicAndScore(t *testing.T) {
	var gotQuery, gotPerPage string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQuery = req.URL.Query().Get("search")
		gotPerPage = req.URL.Query().Get("per_page")
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`[
			{"name":"phoenix","latest_stable_version":"1.8.17","latest_version":"1.8.17","html_url":"https://hex.pm/packages/phoenix","docs_html_url":"https://hexdocs.pm/phoenix/","meta":{"description":"Productive. Reliable. Fast.","licenses":["MIT"],"links":{"GitHub":"https://github.com/phoenixframework/phoenix"}},"downloads":{"all":1000000,"recent":500}},
			{"name":"phoenix_live_view","latest_stable_version":null,"latest_version":"1.1.0","html_url":"https://hex.pm/packages/phoenix_live_view","meta":{"description":"LiveView","licenses":["MIT"],"links":{"github":"https://github.com/phoenixframework/phoenix_live_view"}},"downloads":{"all":800000,"recent":400}}
		]`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchHexPM(context.Background(), "phoenix")
	if err != nil {
		t.Fatalf("SearchHexPM: %v", err)
	}
	if gotQuery != "phoenix" {
		t.Errorf("search = %q, want phoenix", gotQuery)
	}
	if gotPerPage != strconv.Itoa(hexpmLimit) {
		t.Errorf("per_page = %q, want %d", gotPerPage, hexpmLimit)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	if results[0].Title != "phoenix v1.8.17" {
		t.Errorf("title[0] = %q, want phoenix v1.8.17", results[0].Title)
	}
	if results[0].URL != "https://hex.pm/packages/phoenix" {
		t.Errorf("url[0] = %q", results[0].URL)
	}
	if results[0].Score != registryTopScore {
		t.Errorf("score[0] = %f, want %f", results[0].Score, registryTopScore)
	}
	wantScore1 := registryTopScore - float64(1)*registryScoreStep
	if results[1].Score != wantScore1 {
		t.Errorf("score[1] = %f, want %f", results[1].Score, wantScore1)
	}
	if results[0].Metadata["source"] != "hexpm" {
		t.Errorf("metadata source = %q, want hexpm", results[0].Metadata["source"])
	}
	if results[0].Metadata["downloads"] != "1000000" {
		t.Errorf("metadata downloads = %q, want 1000000", results[0].Metadata["downloads"])
	}
	if results[0].Metadata["repository"] != "https://github.com/phoenixframework/phoenix" {
		t.Errorf("metadata repository = %q", results[0].Metadata["repository"])
	}
	// latest_stable_version null -> falls back to latest_version.
	if results[1].Title != "phoenix_live_view v1.1.0" {
		t.Errorf("title[1] = %q, want phoenix_live_view v1.1.0", results[1].Title)
	}
	if results[1].Metadata["repository"] != "https://github.com/phoenixframework/phoenix_live_view" {
		t.Errorf("repository[1] = %q", results[1].Metadata["repository"])
	}
}

func TestSearchHexPM_TrimsToLimit(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		var items strings.Builder
		for i := 0; i < 10; i++ {
			if i > 0 {
				items.WriteByte(',')
			}
			fmt.Fprintf(&items, `{"name":"pkg%d","latest_stable_version":"1.0.0","html_url":"https://hex.pm/packages/pkg%d","meta":{"description":"pkg"},"downloads":{"all":100}}`, i, i)
		}
		_, _ = rec.WriteString("[" + items.String() + "]")
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchHexPM(context.Background(), "pkg")
	if err != nil {
		t.Fatalf("SearchHexPM: %v", err)
	}
	if len(results) != hexpmLimit {
		t.Fatalf("got %d results, want %d", len(results), hexpmLimit)
	}
}

func TestSearchHexPM_Non200(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusBadGateway)
		_, _ = rec.WriteString("bad gateway")
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	_, err := SearchHexPM(context.Background(), "phoenix")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if got := err.Error(); !strings.Contains(got, "HTTP 502") {
		t.Errorf("error = %q, want it to name HTTP 502", got)
	}
}

func TestSearchHexPM_MissingHTMLURL(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`[
			{"name":"my-pkg","latest_stable_version":"2.0.0","meta":{"description":"no url"},"downloads":{"all":7}}
		]`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchHexPM(context.Background(), "my-pkg")
	if err != nil {
		t.Fatalf("SearchHexPM: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	if results[0].URL != "https://hex.pm/packages/my-pkg" {
		t.Errorf("url = %q, want constructed hex.pm URL", results[0].URL)
	}
}
