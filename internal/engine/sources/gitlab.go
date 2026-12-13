package sources

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

const (
	// gitlabAPIBase is the public GitLab.com REST API root. Self-hosted
	// GitLab instances are not supported (the public gitlab.com covers the
	// overwhelming majority of open-source GitLab projects).
	gitlabAPIBase = "https://gitlab.com/api/v4"
	// gitlabPerPage is the per-request result cap for the /projects endpoint.
	// 5 keeps the merged source=code payload balanced across the 10 code sources.
	gitlabPerPage = 5
	// Score assignment for GitLab project results: top project gets
	// gitlabTopScore, declining by gitlabScoreStep per position, floored at
	// gitlabMinScore. GitLab projects rank just below GitHub repos (0.5→0.1)
	// because gitlab.com has fewer open-source projects and the average
	// relevance for a code search is lower, but above package registries
	// (0.45→0.15) since a repo page is more useful for exploration than a
	// registry page.
	gitlabTopScore  = 0.40
	gitlabScoreStep = 0.03
	gitlabMinScore  = 0.10
)

// gitlabProject is a single project in the GitLab /projects response.
type gitlabProject struct {
	ID                int    `json:"id"`
	Name              string `json:"name"`
	NameWithNamespace string `json:"name_with_namespace"`
	Description       string `json:"description"`
	WebURL            string `json:"web_url"`
	StarCount         int    `json:"star_count"`
	ForksCount        int    `json:"forks_count"`
	LastActivityAt    string `json:"last_activity_at"`
	Visibility        string `json:"visibility"`
}

// SearchGitLabProjects queries the GitLab.com REST API for public projects
// matching the query. Returns results as engine.SearxngResult for merging into
// the source=code pipeline. No API key required for public projects (60
// req/min rate limit without a token; 600 req/min with a Personal Access
// Token configured via engine.Cfg.GitLabToken).
func SearchGitLabProjects(ctx context.Context, query string) ([]engine.SearxngResult, error) {
	values := url.Values{
		"search":   {query},
		"per_page": {strconv.Itoa(gitlabPerPage)},
		"order_by": {"star_count"},
		"sort":     {"desc"},
		"simple":   {"true"},
	}
	u := fmt.Sprintf("%s/projects?%s", gitlabAPIBase, values.Encode())

	pageCtx, cancel := context.WithTimeout(ctx, engine.Cfg.FetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(pageCtx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", engine.UserAgentBot)
	req.Header.Set("Accept", "application/json")
	// Optional: attach a Personal Access Token for higher rate limits.
	// Public project search works without auth; the token is a courtesy.
	if engine.Cfg.GitLabToken != "" {
		req.Header.Set("PRIVATE-TOKEN", engine.Cfg.GitLabToken)
	}

	resp, err := engine.HTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("gitlab search: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("gitlab search: HTTP %d: %s", resp.StatusCode, body)
	}

	var projects []gitlabProject
	if err := json.NewDecoder(resp.Body).Decode(&projects); err != nil {
		return nil, fmt.Errorf("gitlab search: decode: %w", err)
	}

	results := make([]engine.SearxngResult, 0, len(projects))
	for i, proj := range projects {
		if proj.WebURL == "" {
			continue
		}
		title := proj.NameWithNamespace
		if title == "" {
			title = proj.Name
		}
		content := proj.Description
		if content == "" {
			content = "GitLab project"
		}
		score := gitlabTopScore - float64(i)*gitlabScoreStep
		if score < gitlabMinScore {
			score = gitlabMinScore
		}
		results = append(results, engine.SearxngResult{
			Title:   title,
			URL:     proj.WebURL,
			Content: content,
			Score:   score,
			Metadata: map[string]string{
				"source": "gitlab_projects",
				"stars":  strconv.Itoa(proj.StarCount),
				"forks":  strconv.Itoa(proj.ForksCount),
			},
		})
	}
	return results, nil
}
