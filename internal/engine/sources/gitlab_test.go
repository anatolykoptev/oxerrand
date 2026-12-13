package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
	"math"
)

func TestSearchGitLabProjects_BasicAndScore(t *testing.T) {
	var gotSearch, gotOrderBy string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotSearch = req.URL.Query().Get("search")
		gotOrderBy = req.URL.Query().Get("order_by")
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`[
			{"id":7065105,"name":"cargo_toml","name_with_namespace":"lib.rs / cargo_toml","description":"Serde definition of Cargo.toml structure","web_url":"https://gitlab.com/lib.rs/cargo_toml","star_count":14,"forks_count":24,"visibility":"public"},
			{"id":16789558,"name":"http-serde","name_with_namespace":"Kornel / http-serde","description":"","web_url":"https://gitlab.com/kornelski/http-serde","star_count":8,"forks_count":3,"visibility":"public"}
		]`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchGitLabProjects(context.Background(), "serde")
	if err != nil {
		t.Fatalf("SearchGitLabProjects: %v", err)
	}
	if gotSearch != "serde" {
		t.Errorf("search = %q, want serde", gotSearch)
	}
	if gotOrderBy != "star_count" {
		t.Errorf("order_by = %q, want star_count", gotOrderBy)
	}
	if len(results) != 2 {
		t.Fatalf("got %d results, want 2", len(results))
	}
	if results[0].Title != "lib.rs / cargo_toml" {
		t.Errorf("title[0] = %q, want lib.rs / cargo_toml", results[0].Title)
	}
	if results[0].URL != "https://gitlab.com/lib.rs/cargo_toml" {
		t.Errorf("url[0] = %q", results[0].URL)
	}
	if results[0].Score != gitlabTopScore {
		t.Errorf("score[0] = %f, want %f", results[0].Score, gitlabTopScore)
	}
	if math.Abs(results[1].Score-(gitlabTopScore-gitlabScoreStep)) > 1e-9 {
		t.Errorf("score[1] = %f, want %f", results[1].Score, gitlabTopScore-gitlabScoreStep)
	}
	if results[0].Metadata["source"] != "gitlab_projects" {
		t.Errorf("metadata source = %q, want gitlab_projects", results[0].Metadata["source"])
	}
	// Empty description should fall back to default.
	if results[1].Content != "GitLab project" {
		t.Errorf("content[1] = %q, want GitLab project", results[1].Content)
	}
}

func TestSearchGitLabProjects_EmptyResults(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.WriteString(`[]`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	results, err := SearchGitLabProjects(context.Background(), "nonexistent")
	if err != nil {
		t.Fatalf("SearchGitLabProjects: %v", err)
	}
	if len(results) != 0 {
		t.Fatalf("got %d results, want 0", len(results))
	}
}

func TestSearchGitLabProjects_HTTPError(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusTooManyRequests)
		_, _ = rec.WriteString(`{"message":"429 Too Many Requests"}`)
		return rec.Result(), nil
	})

	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = rt
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })

	_, err := SearchGitLabProjects(context.Background(), "serde")
	if err == nil {
		t.Fatal("expected error for HTTP 429, got nil")
	}
}
