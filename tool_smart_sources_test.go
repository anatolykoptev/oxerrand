package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func TestTextOverlap_Identical(t *testing.T) {
	a := "the quick brown fox jumps over the lazy dog"
	if got := textOverlap(a, a); got != 1.0 {
		t.Fatalf("identical strings must return exactly 1.0, got %.3f", got)
	}
}

func TestTextOverlap_Disjoint(t *testing.T) {
	if got := textOverlap("cats eat mice", "rain falls softly"); got > 0.0 {
		t.Fatalf("disjoint bigrams should be 0, got %.3f", got)
	}
}

func TestTextOverlap_EmptyInputs(t *testing.T) {
	if got := textOverlap("", "hello world"); got != 0 {
		t.Fatalf("empty a must return 0, got %.3f", got)
	}
	if got := textOverlap("hello world", ""); got != 0 {
		t.Fatalf("empty b must return 0, got %.3f", got)
	}
}

func TestTextOverlap_LengthDisparityReturnsZero(t *testing.T) {
	short := "hi there"
	long := "hi there word xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
	if got := textOverlap(short, long); got != 0 {
		t.Fatalf("length ratio <0.5 must short-circuit to 0, got %.3f", got)
	}
}

func TestTextOverlap_PartialOverlap(t *testing.T) {
	a := "machine learning is fun and useful"
	b := "machine learning can be fun at times"
	got := textOverlap(a, b)
	want := 2.0 / 11.0
	if diff := got - want; diff < -1e-9 || diff > 1e-9 {
		t.Fatalf("Dice coefficient: want %.6f, got %.6f", want, got)
	}
}

func TestTextOverlap_SingleWordReturnsZero(t *testing.T) {
	if got := textOverlap("hello", "hello world foo"); got != 0 {
		t.Fatalf("single-word input must return 0 (no bigrams), got %.3f", got)
	}
	if got := textOverlap("hello world foo", "bar"); got != 0 {
		t.Fatalf("single-word b must return 0, got %.3f", got)
	}
}

func TestTextOverlap_CaseInsensitive(t *testing.T) {
	upper := "Hello World Foo Bar"
	lower := "hello world foo bar"
	if got := textOverlap(upper, lower); got != 1.0 {
		t.Fatalf("case differences must not affect overlap, got %.3f", got)
	}
}

func TestDeduplicateChunks_SingleKept(t *testing.T) {
	in := []chunkWithMeta{{chunk: engine.TranscriptChunk{Text: "unique content one"}}}
	out := deduplicateChunks(in)
	if len(out) != 1 {
		t.Fatalf("want 1 chunk, got %d", len(out))
	}
	if out[0].chunk.Text != in[0].chunk.Text {
		t.Fatalf("kept chunk text mismatch: got %q", out[0].chunk.Text)
	}
}

func TestDeduplicateChunks_ExactDuplicateDropped(t *testing.T) {
	txt := "machine learning models generate embeddings for semantic search and retrieval"
	in := []chunkWithMeta{
		{chunk: engine.TranscriptChunk{Text: txt}},
		{chunk: engine.TranscriptChunk{Text: txt}},
	}
	out := deduplicateChunks(in)
	if len(out) != 1 {
		t.Fatalf("exact duplicates should collapse to 1, got %d", len(out))
	}
	if out[0].chunk.Text != txt {
		t.Fatalf("first-wins expected, got %q", out[0].chunk.Text)
	}
}

func TestDeduplicateChunks_DifferentKept(t *testing.T) {
	in := []chunkWithMeta{
		{chunk: engine.TranscriptChunk{Text: "python async coroutines explained with examples"}},
		{chunk: engine.TranscriptChunk{Text: "rust ownership borrowing and lifetime rules"}},
	}
	out := deduplicateChunks(in)
	if len(out) != 2 {
		t.Fatalf("distinct chunks must be preserved, got %d", len(out))
	}
	if out[0].chunk.Text != in[0].chunk.Text || out[1].chunk.Text != in[1].chunk.Text {
		t.Fatalf("order/text not preserved, got: %q, %q", out[0].chunk.Text, out[1].chunk.Text)
	}
}

func TestDeduplicateChunks_EmptyInput(t *testing.T) {
	if out := deduplicateChunks([]chunkWithMeta{}); len(out) != 0 {
		t.Fatalf("empty input must return empty, got len=%d", len(out))
	}
	if out := deduplicateChunks(nil); len(out) != 0 {
		t.Fatalf("nil input must return empty/nil, got len=%d", len(out))
	}
}

func TestDeduplicateChunks_TransitiveCluster(t *testing.T) {
	txt := "machine learning models generate embeddings for semantic search and retrieval"
	in := []chunkWithMeta{
		{chunk: engine.TranscriptChunk{Text: txt}},
		{chunk: engine.TranscriptChunk{Text: txt}},
		{chunk: engine.TranscriptChunk{Text: txt}},
	}
	out := deduplicateChunks(in)
	if len(out) != 1 {
		t.Fatalf("3 identical chunks must collapse to 1, got %d", len(out))
	}
	if out[0].chunk.Text != txt {
		t.Fatalf("first-wins expected, got %q", out[0].chunk.Text)
	}
}

func TestDeduplicateChunks_OrderPreservedWithMixedInput(t *testing.T) {
	a := "machine learning models generate embeddings for semantic search and retrieval"
	b := "rust ownership borrowing and lifetime rules explained clearly"
	c := "python async coroutines and tasks explained with runnable examples"
	in := []chunkWithMeta{
		{chunk: engine.TranscriptChunk{Text: a}},
		{chunk: engine.TranscriptChunk{Text: b}},
		{chunk: engine.TranscriptChunk{Text: a}}, // dup of first
		{chunk: engine.TranscriptChunk{Text: c}},
	}
	out := deduplicateChunks(in)
	if len(out) != 3 {
		t.Fatalf("want 3 distinct, got %d", len(out))
	}
	if out[0].chunk.Text != a || out[1].chunk.Text != b || out[2].chunk.Text != c {
		t.Fatalf("order not preserved, got: %q, %q, %q", out[0].chunk.Text, out[1].chunk.Text, out[2].chunk.Text)
	}
}

func TestDeduplicateChunks_BelowThresholdKept(t *testing.T) {
	// Two sentences with ~33%% bigram overlap - below the strict >0.9 threshold.
	in := []chunkWithMeta{
		{chunk: engine.TranscriptChunk{Text: "machine learning models generate embeddings for search"}},
		{chunk: engine.TranscriptChunk{Text: "machine learning models produce vectors for retrieval"}},
	}
	out := deduplicateChunks(in)
	if len(out) != 2 {
		t.Fatalf("sub-threshold chunks must both be kept, got %d", len(out))
	}
}

func TestScoreAndRankVideos_EmbedderFailReturnsInputOrder(t *testing.T) {
	orig := embedBatchFn
	t.Cleanup(func() { embedBatchFn = orig })
	embedBatchFn = func(ctx context.Context, texts []string) ([][]float32, error) {
		return nil, errors.New("embed down")
	}

	videos := []engine.YouTubeVideo{
		{ID: "a", Title: "first"},
		{ID: "b", Title: "second"},
		{ID: "c", Title: "third"},
	}
	got := scoreAndRankVideos(context.Background(), "q", videos, 2)
	if len(got) != 3 || got[0].ID != "a" || got[1].ID != "b" || got[2].ID != "c" {
		t.Fatalf("order must be preserved on embed failure, got %+v", got)
	}
}

func TestScoreAndRankVideos_RanksByCosine(t *testing.T) {
	orig := embedBatchFn
	t.Cleanup(func() { embedBatchFn = orig })
	embedBatchFn = func(ctx context.Context, texts []string) ([][]float32, error) {
		return [][]float32{
			{1, 0, 0},     // query
			{0, 1, 0},     // v1: cos=0
			{1, 0, 0},     // v2: cos=1 (best)
			{0.7, 0.7, 0}, // v3: cos=0.7
		}, nil
	}
	videos := []engine.YouTubeVideo{
		{ID: "v1", Title: "t1"},
		{ID: "v2", Title: "t2"},
		{ID: "v3", Title: "t3"},
	}
	got := scoreAndRankVideos(context.Background(), "q", videos, 2)
	if got[0].ID != "v2" {
		t.Fatalf("top should be v2, got %s", got[0].ID)
	}
	if got[1].ID != "v3" {
		t.Fatalf("second should be v3, got %s", got[1].ID)
	}
}

func TestComputeYouTubeLimits(t *testing.T) {
	cases := []struct {
		name        string
		opts        *engine.YouTubeOpts
		wantVideo   int
		wantProcess int
	}{
		{"nil", nil, 5, 3},
		{"zero", &engine.YouTubeOpts{}, 5, 3},
		{"negative", &engine.YouTubeOpts{VideoLimit: -1, ProcessLimit: -1}, 5, 3},
		{"respects", &engine.YouTubeOpts{VideoLimit: 7, ProcessLimit: 4}, 7, 4},
		{"caps_video", &engine.YouTubeOpts{VideoLimit: 999}, 10, 3},
		{"caps_process", &engine.YouTubeOpts{ProcessLimit: 999}, 5, 5},
		{"caps_both", &engine.YouTubeOpts{VideoLimit: 999, ProcessLimit: 999}, 10, 5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, p := computeYouTubeLimits(c.opts)
			if v != c.wantVideo || p != c.wantProcess {
				t.Fatalf("%s: got video=%d process=%d, want video=%d process=%d", c.name, v, p, c.wantVideo, c.wantProcess)
			}
		})
	}
}

func TestFetchYouTubeSources_RespectsVideoLimit(t *testing.T) {
	origEnabled := youtubeEnabledFn
	youtubeEnabledFn = func() bool { return true }
	t.Cleanup(func() { youtubeEnabledFn = origEnabled })

	orig := searchYouTubeFn
	t.Cleanup(func() { searchYouTubeFn = orig })

	var gotLimit int
	searchYouTubeFn = func(ctx context.Context, q, lang string, lim int) ([]engine.YouTubeVideo, error) {
		gotLimit = lim
		return nil, nil
	}
	_ = fetchYouTubeSources(context.Background(), "q", "en", "", &engine.YouTubeOpts{VideoLimit: 7})
	if gotLimit != 7 {
		t.Fatalf("want limit=7, got %d", gotLimit)
	}
}

func TestFetchYouTubeSources_CapsVideoLimit(t *testing.T) {
	origEnabled := youtubeEnabledFn
	youtubeEnabledFn = func() bool { return true }
	t.Cleanup(func() { youtubeEnabledFn = origEnabled })

	orig := searchYouTubeFn
	t.Cleanup(func() { searchYouTubeFn = orig })

	var gotLimit int
	searchYouTubeFn = func(ctx context.Context, q, lang string, lim int) ([]engine.YouTubeVideo, error) {
		gotLimit = lim
		return nil, nil
	}
	_ = fetchYouTubeSources(context.Background(), "q", "en", "", &engine.YouTubeOpts{VideoLimit: 999})
	if gotLimit != ytResearchMaxVideoLimit {
		t.Fatalf("want cap=%d, got %d", ytResearchMaxVideoLimit, gotLimit)
	}
}

func TestFetchYouTubeSources_DefaultLimitWhenNil(t *testing.T) {
	origEnabled := youtubeEnabledFn
	youtubeEnabledFn = func() bool { return true }
	t.Cleanup(func() { youtubeEnabledFn = origEnabled })

	orig := searchYouTubeFn
	t.Cleanup(func() { searchYouTubeFn = orig })
	var gotLimit int
	searchYouTubeFn = func(ctx context.Context, q, lang string, lim int) ([]engine.YouTubeVideo, error) {
		gotLimit = lim
		return nil, nil
	}
	_ = fetchYouTubeSources(context.Background(), "q", "en", "", nil)
	if gotLimit != ytResearchDefaultVideoLimit {
		t.Fatalf("default %d expected, got %d", ytResearchDefaultVideoLimit, gotLimit)
	}
}

func TestFetchYouTubeSources_RerankRunsWhenLenEqualsProcessLimit(t *testing.T) {
	initTestEngine(t)
	origSearch := searchYouTubeFn
	origEmbed := embedBatchFn
	origEnabled := youtubeEnabledFn
	origAvail := embedderAvailableFn
	t.Cleanup(func() {
		searchYouTubeFn = origSearch
		embedBatchFn = origEmbed
		youtubeEnabledFn = origEnabled
		embedderAvailableFn = origAvail
	})

	youtubeEnabledFn = func() bool { return true }
	embedderAvailableFn = func() bool { return true }
	searchYouTubeFn = func(ctx context.Context, q, lang string, lim int) ([]engine.YouTubeVideo, error) {
		return []engine.YouTubeVideo{{ID: "a"}, {ID: "b"}, {ID: "c"}}, nil
	}

	var embedCalled bool
	embedBatchFn = func(ctx context.Context, texts []string) ([][]float32, error) {
		embedCalled = true
		return nil, errors.New("stop early")
	}

	_ = fetchYouTubeSources(context.Background(), "q", "en", "", &engine.YouTubeOpts{VideoLimit: 3, ProcessLimit: 3})
	if !embedCalled {
		t.Fatalf("rerank must run even when len(videos) == processLimit")
	}
}

// --- filterByTimeRange tests ---

func TestFilterByTimeRange_EmptyTimeRange_PassesAll(t *testing.T) {
	// Empty time range → all videos pass regardless of UploadedAt.
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	videos := []engine.YouTubeVideo{
		{ID: "a", UploadedAt: now.AddDate(-5, 0, 0)},
		{ID: "b", UploadedAt: now},
	}
	got := filterByTimeRange(videos, "", now)
	if len(got) != 2 {
		t.Fatalf("empty time range must pass all, got %d", len(got))
	}
}

func TestFilterByTimeRange_DayCutoff(t *testing.T) {
	// "day" → keep only videos uploaded within the last 24h.
	now := time.Date(2026, 6, 26, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-6 * time.Hour) // 6h ago → within day
	old := now.AddDate(0, 0, -2)      // 2 days ago → outside day
	videos := []engine.YouTubeVideo{
		{ID: "a", UploadedAt: recent},
		{ID: "b", UploadedAt: old},
	}
	got := filterByTimeRange(videos, "day", now)
	if len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("day filter must keep only recent video, got %v", got)
	}
}

func TestFilterByTimeRange_MonthCutoff(t *testing.T) {
	// "month" → keep only videos uploaded within the last month.
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	recent := now.AddDate(0, 0, -15) // 15 days ago → within month
	old := now.AddDate(0, -2, 0)     // 2 months ago → outside month
	videos := []engine.YouTubeVideo{
		{ID: "a", UploadedAt: recent},
		{ID: "b", UploadedAt: old},
	}
	got := filterByTimeRange(videos, "month", now)
	if len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("month filter must keep only recent video, got %v", got)
	}
}

func TestFilterByTimeRange_YearCutoff(t *testing.T) {
	// "year" → keep only videos uploaded within the last year.
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	recent := now.AddDate(0, -6, 0) // 6 months ago → within year
	old := now.AddDate(-2, 0, 0)    // 2 years ago → outside year
	videos := []engine.YouTubeVideo{
		{ID: "a", UploadedAt: recent},
		{ID: "b", UploadedAt: old},
	}
	got := filterByTimeRange(videos, "year", now)
	if len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("year filter must keep only recent video, got %v", got)
	}
}

func TestFilterByTimeRange_ZeroUploadedAt_Kept(t *testing.T) {
	// Video with zero UploadedAt is kept (graceful — unknown date → don't filter).
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	videos := []engine.YouTubeVideo{
		{ID: "a", UploadedAt: time.Time{}}, // zero → kept
	}
	got := filterByTimeRange(videos, "month", now)
	if len(got) != 1 {
		t.Fatalf("zero UploadedAt must be kept (graceful), got %d", len(got))
	}
}

func TestFilterByTimeRange_UnknownRange_PassesAll(t *testing.T) {
	// Unknown/unsupported time range → no filter (passes all).
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	videos := []engine.YouTubeVideo{
		{ID: "a", UploadedAt: now.AddDate(-5, 0, 0)},
	}
	got := filterByTimeRange(videos, "week", now) // "week" not in YT path
	if len(got) != 1 {
		t.Fatalf("unknown time range must pass all, got %d", len(got))
	}
}

func TestMinChunkScoreForLang(t *testing.T) {
	cases := []struct {
		lang string
		want float32
	}{
		{"en", 0.30},
		{"ru", 0.50},
		{"zh", 0.45},
		{"es", 0.35},
		{"", 0.30},
		{"all", 0.30},
		{"RU", 0.50},
	}
	for _, c := range cases {
		if got := minChunkScoreForLang(c.lang); got != c.want {
			t.Errorf("lang=%q want %.2f got %.2f", c.lang, c.want, got)
		}
	}
}

// apiFanoutFakeTransport intercepts the public API endpoints used by the
// source fan-outs. Endpoints not given a success fixture receive HTTP 400,
// which makes their source fail fast without network access or retry delay.
type apiFanoutFakeTransport struct {
	mu       sync.Mutex
	requests []string
}

func fakeAPIResponse(status int, body string) *http.Response {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	rec.WriteHeader(status)
	_, _ = rec.WriteString(body)
	return rec.Result()
}

func (f *apiFanoutFakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	key := req.URL.Scheme + "://" + req.URL.Host + req.URL.Path
	f.mu.Lock()
	f.requests = append(f.requests, key)
	f.mu.Unlock()

	status := http.StatusBadRequest
	body := `{}`
	switch {
	case req.URL.Host == "api.stackexchange.com" && req.URL.Query().Get("site") == "askubuntu":
		status = http.StatusOK
		body = `{"items":[{"title":"AskUbuntu fixture","link":"https://askubuntu.com/questions/2/fixture","score":7,"answer_count":2,"tags":["ubuntu"],"is_answered":true}],"quota_remaining":99}`
	case req.URL.Host == "api.stackexchange.com":
		status = http.StatusOK
		body = `{"items":[{"title":"SO fixture","link":"https://stackoverflow.com/questions/1/fixture","score":7,"answer_count":2,"tags":["go"],"is_answered":true}],"quota_remaining":99}`
	case req.URL.Host == "export.arxiv.org":
		status = http.StatusOK
		body = `<?xml version="1.0" encoding="UTF-8"?><feed><entry><title>arxiv fixture</title><id>https://arxiv.org/abs/1234.5678</id><summary>arxiv summary</summary><author><name>Ada Lovelace</name></author></entry></feed>`
	case req.URL.Host == "api.github.com" && req.URL.Path == "/search/code":
		status = http.StatusOK
		body = `{"total_count":1,"incomplete_results":false,"items":[{"name":"main.go","path":"main.go","html_url":"https://github.com/owner/repo/blob/main/main.go","repository":{"full_name":"owner/repo"},"text_matches":[{"fragment":"func main"}]}]}`
	case req.URL.Host == "api.github.com" && req.URL.Path == "/search/repositories":
		status = http.StatusOK
		body = `{"total_count":1,"items":[{"full_name":"owner/repo","description":"fixture repo","stargazers_count":42,"language":"Go","html_url":"https://github.com/owner/repo"}]}`
	case req.URL.Host == "crates.io":
		status = http.StatusOK
		body = `{"crates":[{"name":"serde","description":"fixture crate","max_version":"1.0.0","downloads":10}],"meta":{"total":1}}`
	case req.URL.Host == "gitlab.com":
		status = http.StatusOK
		body = `[{"id":1,"name":"repo","name_with_namespace":"owner/repo","description":"fixture gitlab","web_url":"https://gitlab.com/owner/repo","star_count":5,"visibility":"public"}]`
	case req.URL.Host == "kudago.com":
		status = http.StatusOK
		body = `{"count":1,"results":[{"id":1,"slug":"fixture","title":"KudaGo fixture","description":"fixture description","item_url":"https://kudago.com/test/place/fixture/","ctype":"place","location":"test"}]}`
	}
	return fakeAPIResponse(status, body), nil
}

func (f *apiFanoutFakeTransport) hasRequest(want string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, got := range f.requests {
		if got == want {
			return true
		}
	}
	return false
}

func useAPIFanoutFakeTransport(t *testing.T) *apiFanoutFakeTransport {
	t.Helper()
	initTestEngine(t)
	ft := &apiFanoutFakeTransport{}

	engineClient := engine.HTTPClient()
	origEngineTransport := engineClient.Transport
	engineClient.Transport = ft
	origDefaultTransport := http.DefaultTransport
	http.DefaultTransport = ft
	t.Cleanup(func() {
		engineClient.Transport = origEngineTransport
		http.DefaultTransport = origDefaultTransport
	})
	return ft
}

func resultURLs(results []engine.SearxngResult) []string {
	urls := make([]string, 0, len(results))
	for _, r := range results {
		urls = append(urls, r.URL)
	}
	return urls
}

func assertResultURLs(t *testing.T, results []engine.SearxngResult, want []string) {
	t.Helper()
	got := resultURLs(results)
	if len(got) != len(want) {
		t.Fatalf("result URLs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("result URLs = %v, want %v", got, want)
		}
	}
}

// TestFetchAPISources_CodeFanoutPreservesSlotOrderAndDropsFailures pins the
// current source=code contract: every source runs independently, failures are
// dropped, and successful slots flatten in their fixed registration order.
func TestFetchAPISources_CodeFanoutPreservesSlotOrderAndDropsFailures(t *testing.T) {
	ft := useAPIFanoutFakeTransport(t)
	out := fetchAPISources(context.Background(), engine.SmartSearchInput{
		Query:  "zz-no-lib-match-smart",
		Source: "code",
	})
	assertResultURLs(t, out, []string{
		"https://stackoverflow.com/questions/1/fixture",
		"https://askubuntu.com/questions/2/fixture",
		"https://github.com/owner/repo/blob/main/main.go",
		"https://crates.io/crates/serde",
		"https://gitlab.com/owner/repo",
	})
	if !ft.hasRequest("https://api.github.com/search/code") {
		t.Fatal("research source=code must use GitHub code search")
	}
	if ft.hasRequest("https://api.github.com/search/repositories") {
		t.Fatal("research source=code must not use GitHub repository search")
	}
}

// TestFetchRawAPISources_CodeUsesRepoSearchPreservesSlotOrder pins the raw
// divergence from research: GitHub repository search replaces code-fragment
// search, while the surrounding fan-out order and failure isolation stay same.
func TestFetchRawAPISources_CodeUsesRepoSearchPreservesSlotOrder(t *testing.T) {
	ft := useAPIFanoutFakeTransport(t)
	out := fetchRawAPISources(context.Background(), engine.SmartSearchInput{
		Query:  "zz-no-lib-match-raw",
		Source: "code",
	})
	assertResultURLs(t, out, []string{
		"https://stackoverflow.com/questions/1/fixture",
		"https://askubuntu.com/questions/2/fixture",
		"https://github.com/owner/repo",
		"https://crates.io/crates/serde",
		"https://gitlab.com/owner/repo",
	})
	if !ft.hasRequest("https://api.github.com/search/repositories") {
		t.Fatal("raw source=code must use GitHub repository search")
	}
	if ft.hasRequest("https://api.github.com/search/code") {
		t.Fatal("raw source=code must not use GitHub code search")
	}
}

// TestFetchRawAPISources_AcademicMatchesResearchSource pins the delegation
// contract for non-code sources: raw and research produce the same academic
// API result shape.
func TestFetchRawAPISources_AcademicMatchesResearchSource(t *testing.T) {
	useAPIFanoutFakeTransport(t)
	input := engine.SmartSearchInput{Query: "arxiv fixture", Source: "academic"}
	smart := fetchAPISources(context.Background(), input)
	raw := fetchRawAPISources(context.Background(), input)
	if len(smart) != 1 || len(raw) != 1 {
		t.Fatalf("academic result counts smart/raw = %d/%d, want 1/1", len(smart), len(raw))
	}
	if smart[0].URL != "https://arxiv.org/abs/1234.5678" || raw[0].URL != smart[0].URL {
		t.Fatalf("academic URLs smart/raw = %q/%q", smart[0].URL, raw[0].URL)
	}
	if raw[0].Title != smart[0].Title || raw[0].Content != smart[0].Content {
		t.Fatalf("raw academic result must match research shape, smart=%+v raw=%+v", smart[0], raw[0])
	}
}

// TestFetchAPISources_VerticalIncludesKudaGo pins the shared vertical
// enrichment path for both research and raw routing. Render sites are
// unconfigured in tests, so the observable pinned result is the KudaGo leg.
func TestFetchAPISources_VerticalIncludesKudaGo(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	useAPIFanoutFakeTransport(t)
	input := engine.SmartSearchInput{Query: "concert", Source: "example-region"}
	smart := fetchAPISources(context.Background(), input)
	raw := fetchRawAPISources(context.Background(), input)
	for name, got := range map[string][]engine.SearxngResult{"smart": smart, "raw": raw} {
		if len(got) != 1 || got[0].URL != "https://kudago.com/test/place/fixture/" {
			t.Fatalf("%s vertical results = %+v, want one KudaGo fixture", name, got)
		}
	}
}

// TestFetchAPISources_TwitterWithoutSocialClientReturnsEmpty pins the disabled
// Twitter path: no configured social pool means no results and no panic.
func TestFetchAPISources_TwitterWithoutSocialClientReturnsEmpty(t *testing.T) {
	initTestEngine(t)
	if got := fetchAPISources(context.Background(), engine.SmartSearchInput{Query: "golang", Source: "twitter"}); len(got) != 0 {
		t.Fatalf("twitter without social client must return no results, got %+v", got)
	}
}

func stubYouTubeSearch(t *testing.T, fn func(context.Context, string, string, int) ([]engine.YouTubeVideo, error)) {
	t.Helper()
	orig := searchYouTubeFn
	searchYouTubeFn = fn
	t.Cleanup(func() { searchYouTubeFn = orig })
}

func enableYouTubeResearch(t *testing.T) {
	t.Helper()
	origEnabled := youtubeEnabledFn
	youtubeEnabledFn = func() bool { return true }
	t.Cleanup(func() { youtubeEnabledFn = origEnabled })
}

func disableEmbedderSeam(t *testing.T) {
	t.Helper()
	orig := embedderAvailableFn
	embedderAvailableFn = func() bool { return false }
	t.Cleanup(func() { embedderAvailableFn = orig })
}

func TestFetchYouTubeSources_DisabledSkipsSearch(t *testing.T) {
	origEnabled := youtubeEnabledFn
	youtubeEnabledFn = func() bool { return false }
	t.Cleanup(func() { youtubeEnabledFn = origEnabled })
	stubYouTubeSearch(t, func(context.Context, string, string, int) ([]engine.YouTubeVideo, error) {
		t.Fatal("YouTube search must not run when transcripts are disabled")
		return nil, nil
	})
	if got := fetchYouTubeSources(context.Background(), "q", "en", "", nil); got != nil {
		t.Fatalf("disabled YouTube source must return nil, got %+v", got)
	}
}

func TestFetchYouTubeSources_SearchErrorReturnsNil(t *testing.T) {
	enableYouTubeResearch(t)
	stubYouTubeSearch(t, func(context.Context, string, string, int) ([]engine.YouTubeVideo, error) {
		return nil, errors.New("search backend down")
	})
	if got := fetchYouTubeSources(context.Background(), "q", "en", "", nil); got != nil {
		t.Fatalf("search error must return nil, got %+v", got)
	}
}

func TestFetchYouTubeSources_LanguageSelection(t *testing.T) {
	enableYouTubeResearch(t)
	cases := []struct {
		name string
		lang string
		want string
	}{
		{name: "empty_defaults_english", lang: "", want: "en"},
		{name: "explicit_preserved", lang: "ru", want: "ru"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotLang string
			stubYouTubeSearch(t, func(_ context.Context, _, lang string, _ int) ([]engine.YouTubeVideo, error) {
				gotLang = lang
				return nil, nil
			})
			_ = fetchYouTubeSources(context.Background(), "q", tc.lang, "", nil)
			if gotLang != tc.want {
				t.Fatalf("search language = %q, want %q", gotLang, tc.want)
			}
		})
	}
}

func TestFetchYouTubeSources_TimeRangeAllFilteredReturnsNil(t *testing.T) {
	initTestEngine(t)
	enableYouTubeResearch(t)
	disableEmbedderSeam(t)
	stubYouTubeSearch(t, func(context.Context, string, string, int) ([]engine.YouTubeVideo, error) {
		return []engine.YouTubeVideo{{
			ID:         "old-video",
			Title:      "old",
			URL:        "https://youtu.be/old-video",
			UploadedAt: time.Now().AddDate(0, 0, -3),
		}}, nil
	})
	if got := fetchYouTubeSources(context.Background(), "q", "en", "day", nil); got != nil {
		t.Fatalf("fully filtered result set must return nil, got %+v", got)
	}
}

// TestFetchYouTubeSources_TranscriptFailureFallsBackToSnippets pins the
// no-chunks fallback: snippets are returned in search-result order, including
// videos outside the processed transcript subset.
func TestFetchYouTubeSources_TranscriptFailureFallsBackToSnippets(t *testing.T) {
	initTestEngine(t)
	enableYouTubeResearch(t)
	disableEmbedderSeam(t)
	stubYouTubeSearch(t, func(context.Context, string, string, int) ([]engine.YouTubeVideo, error) {
		return []engine.YouTubeVideo{
			{ID: "fail-a", Title: "First", URL: "https://youtu.be/fail-a", Snippet: "first snippet"},
			{ID: "fail-b", Title: "Second", URL: "https://youtu.be/fail-b", Snippet: "second snippet"},
		}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := fetchYouTubeSources(ctx, "q", "en", "", nil)
	if len(got) != 2 {
		t.Fatalf("snippet fallback count = %d, want 2: %+v", len(got), got)
	}
	if got[0].Title != "[YouTube] First" || got[0].URL != "https://youtu.be/fail-a" || got[0].Content != "first snippet" {
		t.Fatalf("first fallback mismatch: %+v", got[0])
	}
	if got[1].Title != "[YouTube] Second" || got[1].URL != "https://youtu.be/fail-b" || got[1].Content != "second snippet" {
		t.Fatalf("second fallback mismatch: %+v", got[1])
	}
}

// installFakeYTDLP puts a deterministic yt-dlp double first in PATH. It writes
// the VTT file at the exact -o/--sub-lang location used by runYtDlpOnce, so the
// real FetchYouTubeTranscript implementation can succeed without network.
func installFakeYTDLP(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
out=""
lang=""
while [ $# -gt 0 ]; do
	case "$1" in
		-o) shift; out="$1" ;;
		--sub-lang) shift; lang="$1" ;;
	esac
	shift
done
if [ -z "$out" ] || [ -z "$lang" ]; then
	exit 1
fi
cat > "${out}.${lang}.vtt" <<'VTT'
WEBVTT

00:00:00.000 --> 00:00:04.000
alpha transcript line one about semantic search systems

00:00:04.000 --> 00:00:08.000
beta transcript line two explains indexing and retrieval

00:00:08.000 --> 00:00:12.000
gamma transcript line three covers ranking quality signals

00:00:12.000 --> 00:00:16.000
delta transcript line four finishes the deterministic fixture
VTT
`
	path := filepath.Join(dir, "yt-dlp")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake yt-dlp: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestFetchYouTubeSources_SuccessfulTranscriptBuildsChunks drives the full
// transcript fan-out through a deterministic yt-dlp double and pins the final
// result shape produced from relevant transcript chunks.
func TestFetchYouTubeSources_SuccessfulTranscriptBuildsChunks(t *testing.T) {
	initTestEngine(t)
	installFakeYTDLP(t)
	enableYouTubeResearch(t)
	disableEmbedderSeam(t)
	stubYouTubeSearch(t, func(context.Context, string, string, int) ([]engine.YouTubeVideo, error) {
		return []engine.YouTubeVideo{{
			ID:      "transcript-fixture",
			Title:   "Fixture Video",
			URL:     "https://youtu.be/transcript-fixture",
			Snippet: "unused snippet",
		}}, nil
	})
	got := fetchYouTubeSources(context.Background(), "semantic search", "en", "", nil)
	if len(got) == 0 {
		t.Fatal("successful transcript must produce chunk results")
	}
	first := got[0]
	if first.Title != "[YouTube] Fixture Video (part 1)" {
		t.Fatalf("chunk title = %q, want part 1 title", first.Title)
	}
	if first.URL != "https://youtu.be/transcript-fixture" {
		t.Fatalf("chunk URL = %q", first.URL)
	}
	if !strings.Contains(first.Content, "alpha transcript line one") || !strings.Contains(first.Content, "delta transcript line four") {
		t.Fatalf("chunk content does not contain deterministic transcript text: %q", first.Content)
	}
	if strings.Contains(first.Content, "WEBVTT") || strings.Contains(first.Content, "-->") {
		t.Fatalf("chunk content must not contain VTT markup: %q", first.Content)
	}
}
