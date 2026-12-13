package sources

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func TestSearchKudago_BasicAndScore(t *testing.T) {
	var gotQ, gotLoc string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQ = req.URL.Query().Get("q")
		gotLoc = req.URL.Query().Get("location")
		if req.Header.Get("User-Agent") == "" {
			t.Error("missing User-Agent header")
		}
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{
			"count": 2,
			"results": [
				{"id":10271,"slug":"koncertnyj-zal","title":"Городской театр (Концертный зал)","description":"Зал на главной улице","item_url":"https://kudago.com/test/place/koncertnyj-zal/","ctype":"place","address":"ул. Писарева, д. 20","location":"test","favorites_count":14},
				{"id":49855,"slug":"bilet-deshevle","title":"Как купить билет дешевле","description":"","body_text":"Инструкция по покупке билетов","item_url":"https://kudago.com/all/news/bilet-deshevle/","ctype":"news","location":"test"}
			]
		}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	// No time_range → uses /search/ endpoint.
	results, err := SearchKudago(context.Background(), "концерт", "", "test", 5)
	if err != nil {
		t.Fatalf("SearchKudago: %v", err)
	}
	if gotQ != "концерт" {
		t.Errorf("q = %q, want концерт", gotQ)
	}
	if gotLoc != "test" {
		t.Errorf("location = %q, want test", gotLoc)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	if results[0].Title != "Городской театр (Концертный зал)" {
		t.Errorf("title[0] = %q", results[0].Title)
	}
	if results[0].URL != "https://kudago.com/test/place/koncertnyj-zal/" {
		t.Errorf("url[0] = %q", results[0].URL)
	}
	if results[0].Score != registryTopScore {
		t.Errorf("score[0] = %f, want %f", results[0].Score, registryTopScore)
	}
	if math.Abs(results[1].Score-(registryTopScore-registryScoreStep)) > 1e-9 {
		t.Errorf("score[1] = %f, want %f", results[1].Score, registryTopScore-registryScoreStep)
	}
	if results[0].Metadata["source"] != "kudago" {
		t.Errorf("metadata source = %q, want kudago", results[0].Metadata["source"])
	}
	if results[0].Metadata["ctype"] != "place" {
		t.Errorf("metadata ctype = %q, want place", results[0].Metadata["ctype"])
	}
	// Second result has empty description → falls back to body_text.
	if results[1].Content != "Инструкция по покупке билетов" {
		t.Errorf("content[1] = %q, want body_text fallback", results[1].Content)
	}
}

func TestSearchKudago_EventsWithTimeRange(t *testing.T) {
	var gotEndpoint string
	var gotSince, gotUntil string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotEndpoint = req.URL.Path
		gotSince = req.URL.Query().Get("actual_since")
		gotUntil = req.URL.Query().Get("actual_until")
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{
			"count": 1,
			"results": [
				{"id":123,"slug":"festival-sveta","title":"Фестиваль света","description":"Световой фестиваль","site_url":"https://kudago.com/test/event/festival-sveta/","dates":[{"start":1509811200,"end":1509912000}]}
			]
		}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	// time_range=month → uses /events/ endpoint with actual_since/actual_until.
	results, err := SearchKudago(context.Background(), "фестиваль", "month", "test", 5)
	if err != nil {
		t.Fatalf("SearchKudago: %v", err)
	}
	if gotEndpoint != "/public-api/v1/events/" {
		t.Errorf("endpoint = %q, want /public-api/v1/events/", gotEndpoint)
	}
	if gotSince == "" {
		t.Error("actual_since not set for time_range=month")
	}
	if gotUntil == "" {
		t.Error("actual_until not set for time_range=month")
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}
	// Events endpoint uses site_url, not item_url.
	if results[0].URL != "https://kudago.com/test/event/festival-sveta/" {
		t.Errorf("url[0] = %q, want site_url", results[0].URL)
	}
	if results[0].Metadata["ctype"] != "event" {
		t.Errorf("ctype = %q, want event (default for events endpoint)", results[0].Metadata["ctype"])
	}
	if results[0].Metadata["date_start"] != "1509811200" {
		t.Errorf("date_start = %q, want 1509811200", results[0].Metadata["date_start"])
	}
}

func TestSearchKudago_EmptyResults(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`{"count":0,"results":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchKudago(context.Background(), "nonexistent", "", "test", 5)
	if err != nil {
		t.Fatalf("SearchKudago: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("got %d results, want 0", len(results))
	}
}

func TestSearchKudago_HTTPError(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusInternalServerError)
		_, _ = rec.WriteString(`{"detail":"server error"}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	_, err := SearchKudago(context.Background(), "концерт", "", "test", 5)
	if err == nil {
		t.Fatal("expected error for HTTP 500, got nil")
	}
}

func TestKudagoTimeWindow(t *testing.T) {
	tests := []struct {
		timeRange string
		wantOk    bool
	}{
		{"day", true},
		{"week", true},
		{"month", true},
		{"year", true},
		{"", false},
		{"invalid", false},
	}
	for _, tt := range tests {
		_, _, ok := kudagoTimeWindow(tt.timeRange)
		if ok != tt.wantOk {
			t.Errorf("kudagoTimeWindow(%q) ok = %v, want %v", tt.timeRange, ok, tt.wantOk)
		}
	}
}
