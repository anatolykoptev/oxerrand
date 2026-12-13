package engine

// Yahoo parser and request tests. The fixtures are real Yahoo SERPs captured
// 2026-11-14 through the stealth client (trimmed to the #results container,
// scripts/images/tracking attributes removed): "git rebase vs git merge" (EN) and
// "как работает фотосинтез" (RU).
//
// Falsification (see the F-lines in the PR description):
//   - unwrapYahooURL returns the raw wrapper → TestParseYahooHTML_* RED
//   - parseYahooHTML selects every div.dd instead of div.algo-sr → the
//     non-organic-module assertions RED
//   - the Yahoo-internal / Bing-ad host filter removed → TestParseYahooHTML_Ads RED

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/anatolykoptev/go-engine/websearch"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestParseYahooHTML_English(t *testing.T) {
	got, err := parseYahooHTML(readFixture(t, "yahoo_serp_en.html"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != 7 {
		t.Fatalf("got %d results, want 7 (one per div.algo-sr)", len(got))
	}
	first := got[0]
	if first.URL != "https://www.geeksforgeeks.org/git/git-difference-between-merging-and-rebasing/" {
		t.Errorf("first URL = %q: redirect wrapper not unwrapped", first.URL)
	}
	if first.Title != "Git - Difference Between Merging and Rebasing - GeeksforGeeks" {
		t.Errorf("first title = %q (must be the h3 text, not site name/breadcrumb)", first.Title)
	}
	if !strings.Contains(first.Content, "two common strategies for integrating changes") {
		t.Errorf("first content = %q", first.Content)
	}
	if got[1].URL != "https://www.atlassian.com/git/tutorials/merging-vs-rebasing" {
		t.Errorf("second URL = %q", got[1].URL)
	}
	if got[4].URL != "https://git-scm.com/book/en/v2/Git-Branching-Rebasing" {
		t.Errorf("fifth URL = %q", got[4].URL)
	}
	assertCleanYahooResults(t, got)
}

func TestParseYahooHTML_Russian(t *testing.T) {
	got, err := parseYahooHTML(readFixture(t, "yahoo_serp_ru.html"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(got) != 7 {
		t.Fatalf("got %d results, want 7", len(got))
	}
	// The Wikipedia target is percent-encoded twice inside the wrapper
	// (%25D0...): one decode must leave the single-encoded path.
	want := "https://ru.wikipedia.org/wiki/%D0%A4%D0%BE%D1%82%D0%BE%D1%81%D0%B8%D0%BD%D1%82%D0%B5%D0%B7"
	if got[0].URL != want {
		t.Errorf("first URL = %q, want %q", got[0].URL, want)
	}
	if got[0].Title != "Фотосинтез — Википедия" {
		t.Errorf("first title = %q", got[0].Title)
	}
	if got[1].URL != "https://www.rbc.ru/life/news/693c2f449a7947aeedf99444" {
		t.Errorf("second URL = %q", got[1].URL)
	}
	assertCleanYahooResults(t, got)
}

// assertCleanYahooResults checks invariants every Yahoo result must satisfy:
// a real external target, a title, the engine tag, and nothing from Yahoo's own
// modules (also-try suggestions, pagination, AI panels).
func assertCleanYahooResults(t *testing.T, got []SearxngResult) {
	t.Helper()
	for i, r := range got {
		if !strings.HasPrefix(r.URL, "https://") {
			t.Errorf("result %d URL %q is not an unwrapped https target", i, r.URL)
		}
		if strings.Contains(r.URL, "yahoo.com") || strings.Contains(r.URL, "/RU=") {
			t.Errorf("result %d URL %q still points at Yahoo", i, r.URL)
		}
		if r.Title == "" {
			t.Errorf("result %d has empty title", i)
		}
		if r.Metadata["engine"] != "yahoo" {
			t.Errorf("result %d engine = %q", i, r.Metadata["engine"])
		}
	}
}

// TestParseYahooHTML_NonOrganicModulesExcluded proves the fixture really
// contains non-organic modules and that none of them leaks into the results.
func TestParseYahooHTML_NonOrganicModulesExcluded(t *testing.T) {
	html := string(readFixture(t, "yahoo_serp_en.html"))
	for _, module := range []string{"AlsoTry", "Pgntn", "sys_algo_rs"} {
		if !strings.Contains(html, module) {
			t.Fatalf("fixture lacks the %s module; the exclusion check would be vacuous", module)
		}
	}
	got, err := parseYahooHTML([]byte(html))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(html, "algo-sr"); len(got) != n {
		t.Errorf("results = %d, algo-sr blocks = %d: a non-organic module was parsed or an organic one lost", len(got), n)
	}
}

// TestParseYahooHTML_Ads appends SYNTHETIC ad blocks to the real EN fixture:
// none of the captured pages (nine queries, two egress IPs) carried a sponsored
// block, so the markup of a real ad could not be captured. Both shapes the
// parser must refuse are covered: an ad module that is not div.algo-sr, and an
// algo-sr block that wraps a Bing ad click or a Yahoo-internal link.
func TestParseYahooHTML_Ads(t *testing.T) {
	const adBlocks = `<ol class="reg searchTop"><li>
<div class="dd sys_ad ads"><div class="compTitle"><a href="https://r.search.yahoo.com/_ylt=x/RV=2/RU=https%3a%2f%2fads.example.net%2foffer/RK=2/RS=z"><h3>Sponsored offer</h3></a></div><div class="compText">Buy now</div></div>
</li><li>
<div class="dd algo algo-sr"><div class="compTitle"><a href="https://r.search.yahoo.com/_ylt=x/RV=2/RU=https%3a%2f%2fwww.bing.com%2faclick%3fld%3dabc/RK=2/RS=z"><h3>Bing ad click</h3></a></div><div class="compText">ad</div></div>
</li><li>
<div class="dd algo algo-sr"><div class="compTitle"><a href="https://r.search.yahoo.com/_ylt=x/RV=2/RU=https%3a%2f%2fnews.yahoo.com%2fstory/RK=2/RS=z"><h3>Yahoo internal</h3></a></div><div class="compText">internal</div></div>
</li></ol>`
	base := string(readFixture(t, "yahoo_serp_en.html"))
	html := strings.Replace(base, "</body>", adBlocks+"</body>", 1)
	got, err := parseYahooHTML([]byte(html))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 {
		t.Fatalf("got %d results, want the 7 organic ones only", len(got))
	}
	for _, r := range got {
		if strings.Contains(r.Title, "Sponsored") || strings.Contains(r.Title, "Bing ad") || strings.Contains(r.Title, "Yahoo internal") {
			t.Errorf("ad/internal block leaked: %+v", r)
		}
	}
}

func TestParseYahooHTML_NoContainerIsError(t *testing.T) {
	_, err := parseYahooHTML([]byte(`<html><body><form action="https://guce.yahoo.com/consent">Agree</form></body></html>`))
	if err == nil {
		t.Fatal("a page with no results container (consent/anti-bot) must be an error, not an empty result")
	}
}

func TestParseYahooHTML_EmptyResultsPageIsEmptyNotError(t *testing.T) {
	got, err := parseYahooHTML([]byte(`<html><body><div id="results"><div id="web"></div></div></body></html>`))
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v; want 0 results and no error", got, err)
	}
}

func TestUnwrapYahooURL(t *testing.T) {
	cases := []struct {
		name, in, want string
		ok             bool
	}{
		{"wrapped", "https://r.search.yahoo.com/_ylt=a;_ylu=b/RV=2/RE=1/RO=10/RU=https%3a%2f%2fexample.org%2fa%3fq%3d1/RK=2/RS=tok-", "https://example.org/a?q=1", true},
		{"double encoded path keeps single encoding", "https://r.search.yahoo.com/x/RU=https%3a%2f%2fru.wikipedia.org%2fwiki%2f%25D0%25A4/RK=2/RS=t", "https://ru.wikipedia.org/wiki/%D0%A4", true},
		{"no RU segment", "https://r.search.yahoo.com/x/RK=2/RS=t", "", false},
		{"non-http target", "https://r.search.yahoo.com/x/RU=javascript%3aalert(1)/RK=2", "", false},
		{"plain external link passes through", "https://example.org/page", "https://example.org/page", true},
		{"relative link rejected", "/search?p=more", "", false},
		{"empty", "", "", false},
	}
	for _, c := range cases {
		got, ok := unwrapYahooURL(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: unwrapYahooURL(%q) = %q, %v; want %q, %v", c.name, c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestSearchYahooDirect_RequestShape(t *testing.T) {
	d := &extraFakeDoer{respond: func(string) ([]byte, int) { return readFixture(t, "yahoo_serp_ru.html"), http.StatusOK }}
	got, err := searchYahooDirect(context.Background(), d, "как работает фотосинтез", "all", "week")
	if err != nil || len(got) != 7 {
		t.Fatalf("got %d results, err %v", len(got), err)
	}
	c := d.only(t)
	if c.method != http.MethodGet || !strings.HasPrefix(c.url, "https://search.yahoo.com/search?") {
		t.Errorf("request = %s %s", c.method, c.url)
	}
	for _, want := range []string{"p=%D0%BA%D0%B0%D0%BA", "btf=w", "iscqry="} {
		if !strings.Contains(c.url, want) {
			t.Errorf("url %q lacks %q", c.url, want)
		}
	}
	if !strings.Contains(c.headers["cookie"], "vl=lang_ru") {
		t.Errorf("Russian query must set the ru result language, cookie = %q", c.headers["cookie"])
	}
}

func TestSearchYahooDirect_Statuses(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusForbidden, yahooBlockedStatus} {
		d := &extraFakeDoer{respond: func(string) ([]byte, int) { return nil, status }}
		_, err := searchYahooDirect(context.Background(), d, "q", "en", "")
		var rl *websearch.ErrRateLimited
		if !errors.As(err, &rl) {
			t.Errorf("status %d: err = %v, want *ErrRateLimited", status, err)
		}
	}
	d := &extraFakeDoer{respond: func(string) ([]byte, int) { return nil, http.StatusInternalServerError }}
	if _, err := searchYahooDirect(context.Background(), d, "q", "en", ""); err == nil {
		t.Error("status 500 must be an error")
	}
}

// An over-limit page is a leg failure, not a truncated parse: the real SERP
// padded past the cap must not yield its (valid) first results.
func TestSearchYahooDirect_OversizedBodyIsFailure(t *testing.T) {
	page := readFixture(t, "yahoo_serp_en.html")
	big := append(append([]byte{}, page...), bytes.Repeat([]byte(" "), yahooMaxBodyBytes)...)
	d := &extraFakeDoer{respond: func(string) ([]byte, int) { return big, http.StatusOK }}
	got, err := searchYahooDirect(context.Background(), d, "q", "en", "")
	if err == nil {
		t.Fatalf("oversized body (%d bytes) parsed into %d results; want an error", len(big), len(got))
	}
	// The unpadded page is accepted, so the cap (not the content) is what failed.
	d = &extraFakeDoer{respond: func(string) ([]byte, int) { return page, http.StatusOK }}
	if _, err := searchYahooDirect(context.Background(), d, "q", "en", ""); err != nil {
		t.Fatalf("normal page rejected: %v", err)
	}
}
