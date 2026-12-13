package sources

import (
	"context"
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func mustRenderRe(t *testing.T, expr string) *regexp.Regexp {
	t.Helper()
	re, err := regexp.Compile(expr)
	if err != nil {
		t.Fatalf("compile %q: %v", expr, err)
	}
	return re
}

func resultModeFixture(t *testing.T) RenderSite {
	t.Helper()
	return RenderSite{
		Domain:   "news.example.test",
		ResultRe: mustRenderRe(t, `class="result-title"[^>]*href="([^"]+)"[^>]*>(.*?)</a>`),
	}
}

func TestParseRenderSiteResults_ResultMode(t *testing.T) {
	html := `<div class="results">
		<a class="result-title" href="https://news.example.test/events/one/">First <b>concert</b> fixture</a>
		<a class="result-title" href="https://news.example.test/events/two/">Second concert fixture</a>
		<a class="result-title" href="https://external.example.test/page">External nav link</a>
		<a class="result-title" href="//external.example.test/page">Protocol-relative external link</a>
		<a class="result-title" href="https://external.example.test/out?ref=news.example.test">External link carrying the domain in its query</a>
	</div>`

	results := parseRenderSiteResults(html, resultModeFixture(t))
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2 (external link filtered)", len(results))
	}
	if results[0].Title != "First concert fixture" {
		t.Errorf("title[0] = %q, want stripped text", results[0].Title)
	}
	if results[0].URL != "https://news.example.test/events/one/" {
		t.Errorf("url[0] = %q", results[0].URL)
	}
	if results[0].Metadata["source"] != "render_site" {
		t.Errorf("metadata source = %q, want render_site", results[0].Metadata["source"])
	}
	if results[0].Metadata["site"] != "news.example.test" {
		t.Errorf("metadata site = %q", results[0].Metadata["site"])
	}
	if results[0].Score != renderSiteTopScore {
		t.Errorf("score[0] = %f, want %f", results[0].Score, renderSiteTopScore)
	}
	if math.Abs(results[1].Score-(renderSiteTopScore-renderSiteScoreStep)) > 1e-9 {
		t.Errorf("score[1] = %f, want %f", results[1].Score, renderSiteTopScore-renderSiteScoreStep)
	}
}

func TestParseRenderSiteResults_Empty(t *testing.T) {
	results := parseRenderSiteResults("<html><body>no results</body></html>", resultModeFixture(t))
	if len(results) != 0 {
		t.Errorf("got %d results, want 0", len(results))
	}
}

func TestParseRenderSiteResults_Dedup(t *testing.T) {
	html := `<a class="result-title" href="https://news.example.test/events/dup/">Duplicate event</a>
		<a class="result-title" href="https://news.example.test/events/dup/">Duplicate event</a>
		<a class="result-title" href="https://news.example.test/events/unique/">Unique event</a>`

	results := parseRenderSiteResults(html, resultModeFixture(t))
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2 (dedup)", len(results))
	}
	if results[0].URL != "https://news.example.test/events/dup/" || results[1].URL != "https://news.example.test/events/unique/" {
		t.Errorf("urls = %q, %q", results[0].URL, results[1].URL)
	}
}

func TestParseRenderSiteResults_CapAtPerSource(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 10; i++ {
		sb.WriteString(`<a class="result-title" href="https://news.example.test/events/item` + string(rune('A'+i)) + `/">Fixture title ` + string(rune('A'+i)) + `</a>`)
	}
	html := sb.String()

	results := parseRenderSiteResults(html, resultModeFixture(t))
	if len(results) != renderSitePerSource {
		t.Fatalf("got %d results, want %d (capped)", len(results), renderSitePerSource)
	}
}

func TestParseRenderSiteResults_HTMLEntitiesAndMinTitle(t *testing.T) {
	html := `<a class="result-title" href="https://news.example.test/events/test/?a=1&amp;b=2">Test Event</a>
		<a class="result-title" href="https://news.example.test/events/tiny/">tiny</a>`
	results := parseRenderSiteResults(html, resultModeFixture(t))
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1 (short title filtered)", len(results))
	}
	if results[0].URL != "https://news.example.test/events/test/?a=1&b=2" {
		t.Errorf("url = %q, want decoded &amp; → &", results[0].URL)
	}
}

func TestStripRenderSiteTags(t *testing.T) {
	tests := []struct {
		input  string
		output string
	}{
		{"plain text", "plain text"},
		{"<b>bold</b>", "bold"},
		{"text <b>with</b> tags", "text with tags"},
		{"<b>highlighted</b> word", "highlighted word"},
		{"", ""},
	}
	for _, tt := range tests {
		got := stripRenderSiteTags(tt.input)
		if got != tt.output {
			t.Errorf("stripRenderSiteTags(%q) = %q, want %q", tt.input, got, tt.output)
		}
	}
}

func TestParseRenderSiteResults_AcceptPrefixesAndAssets(t *testing.T) {
	site := resultModeFixture(t)
	site.AcceptPathPrefixes = []string{"/event/", "/places/", "/news/"}
	site.RejectSuffixes = []string{".css", ".js", ".png", ".jpg", ".ico", ".svg"}
	html := `<a class="result-title" href="/css/style.css">Stylesheet asset</a>
		<a class="result-title" href="/about/">About page fixture</a>
		<a class="result-title" href="/event/real-event/?tracking=1">Real Event Fixture</a>
		<a class="result-title" href="https://external.example.test/event/outside/">External Event Fixture</a>`

	results := parseRenderSiteResults(html, site)
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1 (only accepted content URL)", len(results))
	}
	if results[0].URL != "https://news.example.test/event/real-event/?tracking=1" {
		t.Errorf("url = %q", results[0].URL)
	}
}

func TestParseRenderSiteResults_StripQueryParamsAndDedup(t *testing.T) {
	site := resultModeFixture(t)
	site.AcceptPathPrefixes = []string{"/event/"}
	site.StripQueryParams = []string{"tracking"}
	html := `<a class="result-title" href="/event/dup/?tracking=1">Duplicate event</a>
		<a class="result-title" href="/event/dup/?tracking=2">Duplicate event</a>
		<a class="result-title" href="/event/unique/?keep=1&amp;tracking=3">Unique Event</a>`

	results := parseRenderSiteResults(html, site)
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2 (dedup after query strip)", len(results))
	}
	if results[0].URL != "https://news.example.test/event/dup/" {
		t.Errorf("url[0] = %q, want tracking removed", results[0].URL)
	}
	if results[1].URL != "https://news.example.test/event/unique/?keep=1" {
		t.Errorf("url[1] = %q, want unrelated query param preserved", results[1].URL)
	}
}

func TestNormalizeRenderSiteURL_UntouchedWithoutStrippedParam(t *testing.T) {
	site := resultModeFixture(t)
	site.StripQueryParams = []string{"tracking"}
	// A URL that carries none of the configured params must not be re-encoded
	// (param order and escaping stay exactly as the page emitted them).
	in := "https://news.example.test/event/x/?z=%D1%82&a=1"
	if got := normalizeRenderSiteURL(site, in); got != in {
		t.Errorf("normalizeRenderSiteURL(%q) = %q, want unchanged", in, got)
	}
	if got := normalizeRenderSiteURL(site, "https://news.example.test/event/x/?tracking=1"); got != "https://news.example.test/event/x/" {
		t.Errorf("sole param removal = %q, want bare path", got)
	}
}

func TestParseRenderSiteResults_AcceptContains(t *testing.T) {
	site := resultModeFixture(t)
	site.AcceptContains = "/news-events/"
	site.StripQueryParams = []string{"tracking"}
	html := `<a class="result-title" href="/news-events/events/?id=10&amp;tracking=1">First Concert Fixture</a>
		<a class="result-title" href="/science/centre/?tracking=1">Science Navigation</a>`

	results := parseRenderSiteResults(html, site)
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1 (contains filter)", len(results))
	}
	if results[0].URL != "https://news.example.test/news-events/events/?id=10" {
		t.Errorf("url = %q, want tracking removed and id preserved", results[0].URL)
	}
}

func TestParseRenderSiteResults_BlockMode(t *testing.T) {
	site := RenderSite{
		Domain:  "video.example.test",
		BlockRe: mustRenderRe(t, `(?s)<a\s+[^>]*card-link[^>]*>.*?</a>`),
		HrefRe:  mustRenderRe(t, `href="([^"]+)"`),
		TitleRe: mustRenderRe(t, `(?s)card-title"[^>]*>(.*?)</div>`),
	}
	html := `<ul>
		<li><a href="/event/orchestra" class="card-link"><div class="card-title">Orchestra Fixture</div></a></li>
		<li><a href="/event/roofers" class="card-link"><div class="card-title">Roofer <b>Fixture</b></div></a></li>
	</ul>
	<a href="/event/">All events navigation</a>`

	results := parseRenderSiteResults(html, site)
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2 (block mode only)", len(results))
	}
	if results[0].URL != "https://video.example.test/event/orchestra" {
		t.Errorf("url[0] = %q, want absolute URL", results[0].URL)
	}
	if results[1].Title != "Roofer Fixture" {
		t.Errorf("title[1] = %q, want stripped", results[1].Title)
	}
}

func TestParseRenderSiteResults_BlockModeEmpty(t *testing.T) {
	site := RenderSite{
		Domain:  "video.example.test",
		BlockRe: mustRenderRe(t, `(?s)<a\s+[^>]*card-link[^>]*>.*?</a>`),
		HrefRe:  mustRenderRe(t, `href="([^"]+)"`),
		TitleRe: mustRenderRe(t, `(?s)card-title"[^>]*>(.*?)</div>`),
	}
	results := parseRenderSiteResults(`<a href="/event/plain/">Plain link fixture</a>`, site)
	if len(results) != 0 {
		t.Errorf("got %d results, want 0", len(results))
	}
}

func TestRenderSiteCircuitBreaker(t *testing.T) {
	newCB := func() *renderSiteCircuitBreaker {
		return &renderSiteCircuitBreaker{failures: make(map[string]int), openUntil: make(map[string]time.Time)}
	}

	t.Run("allows on zero failures", func(t *testing.T) {
		cb := newCB()
		if !cb.allow("test.example") {
			t.Error("expected allow=true with zero failures")
		}
	})
	t.Run("blocks after threshold", func(t *testing.T) {
		cb := newCB()
		for i := 0; i < renderSiteCBThreshold; i++ {
			cb.recordFailure("test.example")
		}
		if cb.allow("test.example") {
			t.Error("expected allow=false after threshold failures")
		}
	})
	t.Run("resets on success", func(t *testing.T) {
		cb := newCB()
		cb.recordFailure("test.example")
		cb.recordFailure("test.example")
		cb.recordSuccess("test.example")
		if !cb.allow("test.example") {
			t.Error("expected allow=true after success reset")
		}
	})
	t.Run("allows other sites", func(t *testing.T) {
		cb := newCB()
		for i := 0; i < renderSiteCBThreshold; i++ {
			cb.recordFailure("broken.example")
		}
		if !cb.allow("healthy.example") {
			t.Error("expected allow=true for healthy site")
		}
	})
	t.Run("resets after cooldown", func(t *testing.T) {
		cb := newCB()
		for i := 0; i < renderSiteCBThreshold; i++ {
			cb.recordFailure("test.example")
		}
		cb.mu.Lock()
		cb.openUntil["test.example"] = time.Now().Add(-1 * time.Second)
		cb.mu.Unlock()
		if !cb.allow("test.example") {
			t.Error("expected allow=true after cooldown elapsed")
		}
	})
}

func TestSearchRenderSites_NoBrowser(t *testing.T) {
	if engine.BrowserAvailable() {
		t.Skip("browser available — skip no-browser test")
	}
	results := SearchRenderSites(context.Background(), "concert", []RenderSite{resultModeFixture(t)})
	if results != nil {
		t.Errorf("expected nil without browser, got %d results", len(results))
	}
}
