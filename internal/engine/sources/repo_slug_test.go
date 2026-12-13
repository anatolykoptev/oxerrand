package sources

import (
	"strings"
	"testing"
)

func TestNormalizeGitHubRepo(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "bare owner/repo", input: "owner/repo", want: "owner/repo"},
		{name: "bare with .git", input: "owner/repo.git", want: "owner/repo"},
		{name: "bare trailing slash", input: "owner/repo/", want: "owner/repo"},
		{name: "host prefix", input: "github.com/owner/repo", want: "owner/repo"},
		{name: "host prefix with .git", input: "github.com/owner/repo.git", want: "owner/repo"},
		{name: "host prefix trailing slash", input: "github.com/owner/repo/", want: "owner/repo"},
		{name: "https github", input: "https://github.com/owner/repo", want: "owner/repo"},
		{name: "https github with .git", input: "https://github.com/owner/repo.git", want: "owner/repo"},
		{name: "http github", input: "http://github.com/owner/repo", want: "owner/repo"},
		{name: "ssh github", input: "git@github.com:owner/repo.git", want: "owner/repo"},
		{name: "ssh github no .git", input: "git@github.com:owner/repo", want: "owner/repo"},
		{name: "with whitespace", input: "  https://github.com/owner/repo  ", want: "owner/repo"},

		// Rejection cases.
		{name: "empty", input: "", wantErr: true},
		{name: "single segment", input: "owner", wantErr: true},
		{name: "too many segments", input: "owner/repo/extra", wantErr: true},
		{name: "double .git suffix", input: "owner/repo.git.git", wantErr: true},
		{name: "absolute path", input: "/srv/repo", wantErr: true},
		{name: "relative path ./", input: "./repo", wantErr: true},
		{name: "relative path ../", input: "../repo", wantErr: true},
		{name: "non-github host", input: "https://bitbucket.org/foo/bar", wantErr: true},
		{name: "ssh unknown host", input: "git@evil.com:foo/bar.git", wantErr: true},
		{name: "ssh missing colon", input: "git@github.com", wantErr: true},
		{name: "invalid segment chars", input: "owner/repo name", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeGitHubRepo(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NormalizeGitHubRepo(%q) = %q, want error", tc.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeGitHubRepo(%q) unexpected error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("NormalizeGitHubRepo(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestHasRepoQualifier(t *testing.T) {
	tests := []struct {
		query string
		repo  string
		want  bool
	}{
		{query: "func main repo:owner/repo", repo: "owner/repo", want: true},
		{query: "func main repo:owner/repo path:foo", repo: "owner/repo", want: true},
		{query: "func main repo:owner/repo repo:other/repo", repo: "owner/repo", want: true},
		{query: "func main repo:other/repo", repo: "owner/repo", want: false},
		{query: "func main REPO:owner/repo", repo: "owner/repo", want: true},
		{query: "func main repo:\"owner/repo\"", repo: "owner/repo", want: true},
		{query: "func main repo: owner/repo", repo: "owner/repo", want: true},
		{query: "func main", repo: "owner/repo", want: false},
		{query: "notrepo:owner/repo", repo: "owner/repo", want: false},
		{query: "func main repo:OWNER/REPO", repo: "owner/repo", want: true},
	}

	for _, tc := range tests {
		t.Run(tc.query+"_"+tc.repo, func(t *testing.T) {
			if got := hasRepoQualifier(tc.query, tc.repo); got != tc.want {
				t.Fatalf("hasRepoQualifier(%q, %q) = %v, want %v", tc.query, tc.repo, got, tc.want)
			}
		})
	}
}

func TestHasRepoQualifier_CountsMultiple(t *testing.T) {
	query := "repo:owner/repo func repo:other/repo path:bar"
	if !hasRepoQualifier(query, "owner/repo") {
		t.Fatal("expected to find owner/repo")
	}
	if !hasRepoQualifier(query, "other/repo") {
		t.Fatal("expected to find other/repo")
	}
	if hasRepoQualifier(query, "third/repo") {
		t.Fatal("did not expect third/repo")
	}
	count := strings.Count(query, "repo:")
	if count != 2 {
		t.Fatalf("query repo: count = %d, want 2", count)
	}
}

func TestHasLanguageQualifier(t *testing.T) {
	tests := []struct {
		query    string
		language string
		want     bool
	}{
		{query: "func main language:go", language: "go", want: true},
		{query: "func main language:python path:src", language: "python", want: true},
		{query: "func main LANGUAGE:GO", language: "go", want: true},
		{query: "func main language:\"go\"", language: "go", want: true},
		{query: "func main", language: "go", want: false},
		{query: "func main language:go", language: "python", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.query+"_"+tc.language, func(t *testing.T) {
			if got := hasLanguageQualifier(tc.query, tc.language); got != tc.want {
				t.Fatalf("hasLanguageQualifier(%q, %q) = %v, want %v", tc.query, tc.language, got, tc.want)
			}
		})
	}
}
