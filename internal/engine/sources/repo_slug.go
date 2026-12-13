package sources

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ownerRepoSegRe validates a single GitHub owner or repo path segment.
// Segments may contain alphanumerics, dashes, underscores, and dots.
var ownerRepoSegRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// NormalizeGitHubRepo converts a variety of GitHub repository identifier forms
// to the canonical "owner/repo" slug.
//
// Accepted forms:
//   - owner/repo
//   - github.com/owner/repo[.git]
//   - https://github.com/owner/repo[.git]
//   - http://github.com/owner/repo[.git]
//   - git@github.com:owner/repo[.git]
//
// It returns an error for:
//   - empty input
//   - local path prefixes ("/", "./", "../")
//   - non-GitHub hosts
//   - wrong segment count (owner alone, owner/repo/extra)
//   - segments that don't match [A-Za-z0-9._-]+
//   - double .git suffixes (owner/repo.git.git)
func NormalizeGitHubRepo(input string) (string, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return "", errors.New("empty repo identifier")
	}
	if isLocalPath(input) {
		return "", fmt.Errorf("invalid repo identifier: %q is a local path", input)
	}

	// SSH form: git@github.com:owner/repo[.git]
	if strings.HasPrefix(input, "git@") {
		if !strings.HasPrefix(input, "git@github.com:") {
			return "", fmt.Errorf("invalid repo identifier: %q", input)
		}
		s := input[len("git@github.com:"):]
		return normalizeGitHubSlug(s)
	}

	// Strip scheme if present.
	for _, pfx := range []string{"https://", "http://"} {
		if strings.HasPrefix(input, pfx) {
			input = input[len(pfx):]
			break
		}
	}

	// Strip known forge host prefix.
	if strings.HasPrefix(input, "github.com/") {
		input = input[len("github.com/"):]
		return normalizeGitHubSlug(input)
	}

	// Bare owner/repo.
	return normalizeGitHubSlug(input)
}

// normalizeGitHubSlug validates and returns a clean owner/repo slug.
func normalizeGitHubSlug(s string) (string, error) {
	s = strings.Trim(s, "/")
	s = strings.TrimSuffix(s, ".git")
	if strings.HasSuffix(s, ".git") {
		return "", fmt.Errorf("invalid repo slug: %q", s)
	}

	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid repo slug: %q", s)
	}
	for _, p := range parts {
		if !ownerRepoSegRe.MatchString(p) {
			return "", fmt.Errorf("invalid repo slug: %q", s)
		}
	}
	return strings.Join(parts, "/"), nil
}

// isLocalPath reports whether s looks like a local filesystem path.
func isLocalPath(s string) bool {
	return strings.HasPrefix(s, "/") ||
		strings.HasPrefix(s, "./") ||
		strings.HasPrefix(s, "../")
}

// hasQualifier reports whether query already contains a qualifier: value
// for the given qualifier and value (case-insensitive). It does not match
// negated qualifiers (e.g. -repo:foo) as duplicates.
func hasQualifier(query, qualifier, value string) bool {
	pattern := `(?i)(?:^|[^-\w])` + regexp.QuoteMeta(qualifier) + `:\s*"?([^"\s]+)`
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false
	}
	want := strings.ToLower(value)
	for _, m := range re.FindAllStringSubmatch(query, -1) {
		got := strings.Trim(m[1], `"`)
		if strings.ToLower(got) == want {
			return true
		}
	}
	return false
}

// hasRepoQualifier reports whether query already contains a repo: qualifier
// for the given canonical owner/repo (case-insensitive).
func hasRepoQualifier(query, repo string) bool {
	return hasQualifier(query, "repo", repo)
}

// hasLanguageQualifier reports whether query already contains a language:
// qualifier for the given language (case-insensitive).
func hasLanguageQualifier(query, language string) bool {
	return hasQualifier(query, "language", language)
}
