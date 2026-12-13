package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func useTransport(t *testing.T, fn func(*http.Request) *http.Response) {
	t.Helper()
	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) { return fn(r), nil })
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })
}

func TestKudagoFetchCharacterization(t *testing.T) {
	serve := func(t *testing.T, status int, body string) {
		useTransport(t, func(*http.Request) *http.Response { return ghResp(status, body, nil) })
	}
	t.Run("field fallbacks, metadata and endpoint-specific ctype", func(t *testing.T) {
		serve(t, 200, `{"results":[
			{"slug":"e1","title":"Event one","site_url":"https://kudago.com/test/event/e1/","body_text":"body only","location":"test","address":"Main St 1","dates":[{"start":1700000000,"end":1700003600}]},
			{"slug":"e2","title":"Event two","ctype":"news"}
		]}`)
		got, err := kudagoFetch(context.Background(), kudagoBaseURL+"/events/?q=x", "events", "test")
		if err != nil || len(got) != 2 {
			t.Fatalf("got=%v err=%v", got, err)
		}
		a, b := got[0], got[1]
		if a.URL != "https://kudago.com/test/event/e1/" || a.Content != "body only" || a.Score != registryTopScore {
			t.Errorf("first = %+v", a)
		}
		if a.Metadata["ctype"] != "event" || a.Metadata["city"] != "test" || a.Metadata["address"] != "Main St 1" || a.Metadata["date_start"] != "1700000000" || a.Metadata["source"] != "kudago" {
			t.Errorf("first metadata = %v", a.Metadata)
		}
		if b.URL != "https://kudago.com/test/event/e2/" || b.Content != "KudaGo: news" || b.Metadata["ctype"] != "news" {
			t.Errorf("second = %+v", b)
		}
		if _, ok := b.Metadata["address"]; ok {
			t.Errorf("empty address must be omitted: %v", b.Metadata)
		}
		if _, ok := b.Metadata["date_start"]; ok {
			t.Errorf("no dates must omit date_start: %v", b.Metadata)
		}
	})
	t.Run("search endpoint keeps an empty ctype", func(t *testing.T) {
		serve(t, 200, `{"results":[{"slug":"s","title":"T","description":"d"}]}`)
		got, _ := kudagoFetch(context.Background(), kudagoBaseURL+"/search/?q=x", "search", "test")
		if len(got) != 1 || got[0].Metadata["ctype"] != "" {
			t.Fatalf("got=%+v", got)
		}
	})
	t.Run("score never drops below the registry floor", func(t *testing.T) {
		var items []string
		for i := 0; i < 40; i++ {
			items = append(items, `{"slug":"s","title":"T"}`)
		}
		serve(t, 200, `{"results":[`+strings.Join(items, ",")+`]}`)
		got, _ := kudagoFetch(context.Background(), kudagoBaseURL+"/search/?q=x", "search", "test")
		if len(got) != 40 || got[39].Score != registryMinScore {
			t.Fatalf("len=%d last score=%v want %v", len(got), got[len(got)-1].Score, registryMinScore)
		}
	})
	t.Run("non-200 reports status and body", func(t *testing.T) {
		serve(t, 503, "maintenance")
		_, err := kudagoFetch(context.Background(), kudagoBaseURL+"/search/?q=x", "search", "test")
		if err == nil || err.Error() != "kudago search: HTTP 503: maintenance" {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("bad JSON reports decode error", func(t *testing.T) {
		serve(t, 200, "{not json")
		_, err := kudagoFetch(context.Background(), kudagoBaseURL+"/events/?q=x", "events", "test")
		if err == nil || !strings.HasPrefix(err.Error(), "kudago events: decode: ") {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestSearchContext7Characterization(t *testing.T) {
	route := func(t *testing.T, search, docs func() *http.Response) {
		useTransport(t, func(r *http.Request) *http.Response {
			if strings.Contains(r.URL.Path, "/libs/search") {
				return search()
			}
			return docs()
		})
	}
	okSearch := func() *http.Response {
		return ghResp(200, `{"results":[
			{"id":"/skip/me","title":"Draft","state":"initial","totalSnippets":9},
			{"id":"/org/lib","title":"Lib","state":"finalized","totalSnippets":3}]}`, nil)
	}
	t.Run("code then info snippets, titles, truncation and descending scores", func(t *testing.T) {
		long := strings.Repeat("x", 3000)
		route(t, okSearch, func() *http.Response {
			return ghResp(200, `{"codeSnippets":[
				{"codeTitle":"Init","pageTitle":"Guide","codeDescription":"Set up","codeList":[{"language":"go","code":"a := 1"}]},
				{"codeTitle":"Big","codeList":[{"language":"go","code":"`+long+`"}]}],
				"infoSnippets":[{"content":"plain info","breadcrumb":"Docs > Intro"},{"content":"no crumb"}]}`, nil)
		})
		got, err := SearchContext7(context.Background(), "q", "lib")
		if err != nil || len(got) != 4 {
			t.Fatalf("got=%d err=%v", len(got), err)
		}
		if got[0].Title != "[Docs] Lib — Guide — Init" || got[0].URL != "https://context7.com/org/lib" ||
			got[0].Content != "Set up\n\n```go\na := 1\n```\n" || got[0].Score != registryTopScore {
			t.Errorf("code[0] = %+v", got[0])
		}
		if got[1].Title != "[Docs] Lib — Big" || !strings.HasSuffix(got[1].Content, "...") || len(got[1].Content) != context7MaxCodeTextLen+3 {
			t.Errorf("code[1] title=%q len=%d", got[1].Title, len(got[1].Content))
		}
		if got[2].Title != "[Docs] Docs > Intro" || got[2].Content != "plain info" || got[3].Title != "[Docs] Lib Documentation" {
			t.Errorf("info = %q / %q", got[2].Title, got[3].Title)
		}
		for i := 1; i < len(got); i++ {
			if got[i].Score >= got[i-1].Score {
				t.Errorf("scores must descend: %v then %v", got[i-1].Score, got[i].Score)
			}
		}
	})
	t.Run("results are capped", func(t *testing.T) {
		route(t, okSearch, func() *http.Response {
			var parts []string
			for i := 0; i < 9; i++ {
				parts = append(parts, `{"content":"c","breadcrumb":"b"}`)
			}
			return ghResp(200, `{"infoSnippets":[`+strings.Join(parts, ",")+`]}`, nil)
		})
		got, err := SearchContext7(context.Background(), "q", "lib")
		if err != nil || len(got) != context7MaxResults {
			t.Fatalf("len=%d err=%v", len(got), err)
		}
	})
	t.Run("resolve failure is wrapped", func(t *testing.T) {
		route(t, func() *http.Response { return ghResp(500, `{}`, nil) }, func() *http.Response { return ghResp(200, `{}`, nil) })
		_, err := SearchContext7(context.Background(), "q", "lib")
		if err == nil || err.Error() != "resolve: context7 search status 500" {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("docs failure is wrapped", func(t *testing.T) {
		route(t, okSearch, func() *http.Response { return ghResp(404, `{}`, nil) })
		_, err := SearchContext7(context.Background(), "q", "lib")
		if err == nil || err.Error() != "query docs: context7 docs status 404" {
			t.Fatalf("err=%v", err)
		}
	})
}

func TestDoYouTubeDataSearchCharacterization(t *testing.T) {
	run := func(t *testing.T, h http.HandlerFunc, language string) ([]engine.YouTubeVideo, *http.Request, error) {
		t.Helper()
		var first *http.Request
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if first == nil {
				first = r
			}
			h(w, r)
		}))
		defer srv.Close()
		orig := ytDataAPIBase
		ytDataAPIBase = srv.URL
		defer func() { ytDataAPIBase = orig }()
		v, err := doYouTubeDataSearch(context.Background(), "q", language, 3, "k", "primary")
		return v, first, err
	}
	item := `{"items":[{"id":{"videoId":"vid1"},"snippet":{"title":"T","channelTitle":"C","description":"D","publishedAt":"2026-01-02T03:04:05Z"}}]}`

	t.Run("language param is sent unless empty or all", func(t *testing.T) {
		for lang, want := range map[string]string{"ru": "ru", "": "", "all": ""} {
			_, req, _ := run(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/videos") {
					_, _ = w.Write([]byte(`{"items":[]}`))
					return
				}
				_, _ = w.Write([]byte(item))
			}, lang)
			if got := req.URL.Query().Get("relevanceLanguage"); got != want {
				t.Errorf("language %q: relevanceLanguage=%q, want %q", lang, got, want)
			}
			if req.URL.Query().Get("maxResults") != "3" || req.URL.Query().Get("type") != "video" {
				t.Errorf("query = %s", req.URL.RawQuery)
			}
		}
	})
	t.Run("non-200 search returns API error with body", func(t *testing.T) {
		_, _, err := run(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("bad request body"))
		}, "")
		if err == nil || err.Error() != "youtube data API 400: bad request body" {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("bad JSON returns decode error", func(t *testing.T) {
		_, _, err := run(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{")) }, "")
		if err == nil || !strings.HasPrefix(err.Error(), "decode youtube data API: ") {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("statistics failure keeps the videos without views", func(t *testing.T) {
		v, _, err := run(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/videos") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(item))
		}, "")
		if err != nil || len(v) != 1 || v[0].ID != "vid1" || v[0].Views != 0 {
			t.Fatalf("v=%+v err=%v", v, err)
		}
	})
	t.Run("empty result skips the statistics call", func(t *testing.T) {
		statsCalled := false
		v, _, err := run(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/videos") {
				statsCalled = true
			}
			_, _ = w.Write([]byte(`{"items":[]}`))
		}, "")
		if err != nil || len(v) != 0 || statsCalled {
			t.Fatalf("v=%v err=%v statsCalled=%v", v, err, statsCalled)
		}
	})
}
