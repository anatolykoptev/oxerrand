package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// TestMain gives the sources test suite a minimal, real engine.Config so
// functions that rely on engine.Cfg / engine.HTTPClient() can run without
// requiring a full main-init cycle. No network traffic leaves the test process.
func TestMain(m *testing.M) {
	engine.Init(engine.Config{FetchTimeout: 5 * time.Second})
	os.Exit(m.Run())
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSearchGitHubCode_PerPagePassed(t *testing.T) {
	var gotPerPage string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotPerPage = req.URL.Query().Get("per_page")
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 42, 0); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if gotPerPage != "42" {
		t.Fatalf("per_page = %q, want 42", gotPerPage)
	}
}

func TestSearchGitHubCode_DefaultPerPage(t *testing.T) {
	var gotPerPage string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotPerPage = req.URL.Query().Get("per_page")
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 0, 0); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if gotPerPage != "10" {
		t.Fatalf("per_page = %q, want default 10", gotPerPage)
	}
}

func TestSearchGitHubCode_PagePassed(t *testing.T) {
	var gotPage string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotPage = req.URL.Query().Get("page")
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 10, 3); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if gotPage != "3" {
		t.Fatalf("page = %q, want 3", gotPage)
	}
}

func TestSearchGitHubCode_PageDefault(t *testing.T) {
	var gotPage string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotPage = req.URL.Query().Get("page")
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 10, 0); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if gotPage != "1" {
		t.Fatalf("page = %q, want default 1", gotPage)
	}
}

func TestSearchGitHubCode_TotalAndIncomplete(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"total_count":42,"incomplete_results":true,"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	resp, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 10, 1)
	if err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if resp.TotalCount != 42 {
		t.Fatalf("TotalCount = %d, want 42", resp.TotalCount)
	}
	if !resp.IncompleteResults {
		t.Fatal("IncompleteResults = false, want true")
	}
}

func TestSearchGitHubCode_Metadata(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"total_count":1,"incomplete_results":false,"items":[{"name":"main.go","path":"cmd/main.go","html_url":"https://github.com/owner/repo/blob/main/cmd/main.go","repository":{"full_name":"owner/repo"},"text_matches":[]}]}
`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	resp, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 10, 1)
	if err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if len(resp.Results) != 1 {
		t.Fatalf("len(Results) = %d, want 1", len(resp.Results))
	}
	if got := resp.Results[0].Metadata["repo"]; got != "owner/repo" {
		t.Fatalf("Metadata[repo] = %q, want owner/repo", got)
	}
	if got := resp.Results[0].Metadata["path"]; got != "cmd/main.go" {
		t.Fatalf("Metadata[path] = %q, want cmd/main.go", got)
	}
	if got := resp.Results[0].URL; got != "https://github.com/owner/repo/blob/main/cmd/main.go" {
		t.Fatalf("URL = %q, want https://github.com/owner/repo/blob/main/cmd/main.go", got)
	}
}

func TestSearchGitHubCode_RateLimitRetryAfterSuccess(t *testing.T) {
	calls := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		rec := httptest.NewRecorder()
		if calls == 1 {
			rec.Header().Set("Retry-After", "1")
			rec.WriteHeader(http.StatusTooManyRequests)
			_, _ = rec.WriteString(`{"message":"rate limit"}`)
			return rec.Result(), nil
		}
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	start := time.Now()
	if _, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 10, 1); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	if elapsed := time.Since(start); elapsed < 1*time.Second {
		t.Fatalf("did not wait for Retry-After: %s", elapsed)
	}
}

func TestSearchGitHubCode_RateLimitFarFuture(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Retry-After", "600")
		rec.WriteHeader(http.StatusTooManyRequests)
		_, _ = rec.WriteString(`{"message":"rate limit"}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	_, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 10, 1)
	if err == nil {
		t.Fatal("expected error for far-future rate limit")
	}
	if !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("error does not mention rate limit: %v", err)
	}
	if !strings.Contains(err.Error(), "retry after 10m0s") {
		t.Fatalf("error does not mention retry after: %v", err)
	}
}

func TestSearchGitHubCode_RateLimitXResetSuccess(t *testing.T) {
	calls := 0
	reset := time.Now().Unix() + 1
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		rec := httptest.NewRecorder()
		if calls == 1 {
			rec.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
			rec.WriteHeader(http.StatusForbidden)
			_, _ = rec.WriteString(`{"message":"rate limit"}`)
			return rec.Result(), nil
		}
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 10, 1); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestSearchGitHubCode_RateLimitXResetFarFuture(t *testing.T) {
	reset := time.Now().Unix() + 600
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
		rec.WriteHeader(http.StatusForbidden)
		_, _ = rec.WriteString(`{"message":"rate limit"}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	_, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 10, 1)
	if err == nil {
		t.Fatal("expected error for far-future rate limit")
	}
	if !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("error does not mention rate limit: %v", err)
	}
}

func TestSearchGitHubCode_RateLimitNoHeaders(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusForbidden)
		_, _ = rec.WriteString(`{"message":"API rate limit exceeded"}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	_, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 10, 1)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "API rate limit exceeded") {
		t.Fatalf("error does not contain body message: %v", err)
	}
}

func TestSearchGitHubCode_ServerErrorRetry(t *testing.T) {
	calls := 0
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		rec := httptest.NewRecorder()
		if calls == 1 {
			rec.WriteHeader(http.StatusInternalServerError)
			_, _ = rec.WriteString(`{}`)
			return rec.Result(), nil
		}
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 10, 1); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestSearchGitHubCode_AcceptHeaders(t *testing.T) {
	var gotAccept string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotAccept = req.Header.Get("Accept")
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "", 10, 1); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if gotAccept != "application/vnd.github.text-match+json" {
		t.Fatalf("Accept = %q, want application/vnd.github.text-match+json", gotAccept)
	}
}

func TestSearchGitHubCode_RepoNormalized(t *testing.T) {
	var gotQuery string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQuery = req.URL.Query().Get("q")
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main", []string{"https://github.com/owner/repo.git"}, "", "", "", 10, 1); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if gotQuery != "func main repo:owner/repo" {
		t.Fatalf("q = %q, want \"func main repo:owner/repo\"", gotQuery)
	}
}

func TestSearchGitHubCode_DuplicateRepoSkipped(t *testing.T) {
	var gotQuery string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQuery = req.URL.Query().Get("q")
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main repo:owner/repo", []string{"owner/repo"}, "", "", "", 10, 1); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if strings.Count(gotQuery, "repo:owner/repo") != 1 {
		t.Fatalf("repo:owner/repo appears multiple times or missing in q = %q", gotQuery)
	}
}

func TestSearchGitHubCode_InvalidRepo(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	_, err := SearchGitHubCode(context.Background(), "func main", []string{"invalid-repo"}, "", "", "", 10, 1)
	if err == nil {
		t.Fatal("expected error for invalid repo")
	}
	if !strings.Contains(err.Error(), "invalid repo") {
		t.Fatalf("error does not mention invalid repo: %v", err)
	}
}

func TestSearchGitHubCode_LanguageInQuery(t *testing.T) {
	var gotQuery string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQuery = req.URL.Query().Get("q")
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main", nil, "", "", "go", 10, 1); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if gotQuery != "func main language:go" {
		t.Fatalf("q = %q, want \"func main language:go\"", gotQuery)
	}
}

func TestSearchGitHubCode_LanguageAlreadyInQuery(t *testing.T) {
	var gotQuery string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQuery = req.URL.Query().Get("q")
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main language:go", nil, "", "", "go", 10, 1); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if strings.Count(gotQuery, "language:go") != 1 {
		t.Fatalf("language:go appears multiple times or missing in q = %q", gotQuery)
	}
}

func TestSearchGitHubCode_SortAndOrder(t *testing.T) {
	var gotSort, gotOrder string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotSort = req.URL.Query().Get("sort")
		gotOrder = req.URL.Query().Get("order")
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	if _, err := SearchGitHubCode(context.Background(), "func main", nil, "indexed", "asc", "", 10, 1); err != nil {
		t.Fatalf("SearchGitHubCode: %v", err)
	}
	if gotSort != "indexed" {
		t.Fatalf("sort = %q, want indexed", gotSort)
	}
	if gotOrder != "asc" {
		t.Fatalf("order = %q, want asc", gotOrder)
	}
}

func TestSearchGitHubCode_SortEmptyOrder(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	_, err := SearchGitHubCode(context.Background(), "func main", nil, "", "asc", "", 10, 1)
	if err == nil {
		t.Fatal("expected error when order is set without sort")
	}
	if !strings.Contains(err.Error(), "order \"asc\" requires sort to be set") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSearchGitHubCode_InvalidSort(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	_, err := SearchGitHubCode(context.Background(), "func main", nil, "stars", "", "", 10, 1)
	if err == nil {
		t.Fatal("expected error for invalid sort")
	}
	if !strings.Contains(err.Error(), "invalid sort") {
		t.Fatalf("unexpected error: %v", err)
	}
}
func TestSearchGitHubRepos(t *testing.T) {
	var gotURL string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotURL = req.URL.String()
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"total_count":2,"items":[` +
			`{"full_name":"owner/repo","description":"A cool repo","stargazers_count":1000,"language":"Go","html_url":"https://github.com/owner/repo"},` +
			`{"full_name":"other/proj","description":"Another project","stargazers_count":50,"language":"Rust","html_url":"https://github.com/other/proj"}` +
			`]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchGitHubRepos(context.Background(), "react hooks", "stars")
	if err != nil {
		t.Fatalf("SearchGitHubRepos: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("len(Results) = %d, want 2", len(results))
	}
	if results[0].Title != "owner/repo" {
		t.Fatalf("results[0].Title = %q, want owner/repo", results[0].Title)
	}
	if results[0].URL != "https://github.com/owner/repo" {
		t.Fatalf("results[0].URL = %q, want https://github.com/owner/repo", results[0].URL)
	}
	if results[0].Content != "A cool repo" {
		t.Fatalf("results[0].Content = %q, want A cool repo", results[0].Content)
	}
	if results[0].Metadata["stars"] != "1000" {
		t.Fatalf("results[0].Metadata[stars] = %q, want 1000", results[0].Metadata["stars"])
	}
	if results[0].Metadata["source"] != "github_repo_search" {
		t.Fatalf("results[0].Metadata[source] = %q, want github_repo_search", results[0].Metadata["source"])
	}
	// Score: top repo gets 0.5, second gets 0.49 — verifies the descending
	// score assignment that lets repos rank above SERP results in raw merge.
	if results[0].Score != 0.5 {
		t.Fatalf("results[0].Score = %v, want 0.5 (top repo)", results[0].Score)
	}
	if results[1].Score != 0.49 {
		t.Fatalf("results[1].Score = %v, want 0.49 (second repo)", results[1].Score)
	}
	// Verify the request hit /search/repositories with sort=stars.
	if !strings.Contains(gotURL, "/search/repositories?") {
		t.Fatalf("request URL = %q, want /search/repositories", gotURL)
	}
	if !strings.Contains(gotURL, "sort=stars") {
		t.Fatalf("request URL = %q, want sort=stars", gotURL)
	}
	if !strings.Contains(gotURL, "q=react+hooks") {
		t.Fatalf("request URL = %q, want q=react+hooks", gotURL)
	}
}

func TestSearchGitHubRepos_Empty(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.WriteString(`{"total_count":0,"items":[]}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchGitHubRepos(context.Background(), "nonexistent query xyz", "")
	if err != nil {
		t.Fatalf("SearchGitHubRepos: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("len(Results) = %d, want 0 for empty response", len(results))
	}
}
