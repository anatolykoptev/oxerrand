package engine

// init_reddit_test.go — RED→GREEN tests for Reddit OAuth token manager wiring
// in Init() (Phase 4).
//
// TestInitRedditOAuthWiredWhenCredsPresent  — valid creds → manager non-nil in directSearchConfig.
// TestInitRedditOAuthNilWhenNoCreds         — no env vars → manager nil (DORMANCY invariant).
// TestInitRedditOAuthNilWhenInvalidUA       — invalid UA → manager nil (fail-safe).
// TestInitRedditOAuthNilWhenPartialCreds    — only CLIENT_ID → manager nil.

import (
	"testing"

	"github.com/anatolykoptev/go-engine/fetch"
)

// setupTestFetchers prepares fetcherDirect with WithDirectFirst(true) so
// directSearchConfig() can call DirectClient() without panic. Restores
// the previous fetchers on t.Cleanup.
func setupTestFetchers(t *testing.T) {
	t.Helper()
	origDirect := fetcherDirect
	origProxy := fetcherProxy
	t.Cleanup(func() {
		fetcherDirect = origDirect
		fetcherProxy = origProxy
	})
	fetcherDirect = fetch.New(
		fetch.WithTimeout(0),
		fetch.WithDirectFirst(true),
	)
	fetcherProxy = fetch.New(fetch.WithTimeout(0))
}

// TestInitRedditOAuthWiredWhenCredsPresent verifies that when all three required
// credentials (CLIENT_ID, CLIENT_SECRET, valid UA) are present in the Config,
// directSearchConfig() returns a DirectConfig with RedditTokenManager != nil.
//
// Falsification: remove the `if cfg.RedditClientID != "" && ...` gate in init.go
// and the manager is never constructed → redditTokenManagerInst package-var stays nil
// → directSearchConfig() returns nil manager → this test goes RED.
func TestInitRedditOAuthWiredWhenCredsPresent(t *testing.T) {
	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })

	cfg.RedditClientID = "test-client-id"
	cfg.RedditClientSecret = "test-client-secret"
	cfg.RedditUserAgent = "linux:go-search:test:v1.0 (by /u/testaccount)"

	setupTestFetchers(t)

	// Wire the manager (the production path called by Init).
	initRedditOAuth()

	dcfg := directSearchConfig()
	if dcfg.RedditTokenManager == nil {
		t.Fatal("RedditTokenManager: want non-nil when all creds present, got nil")
	}
	if dcfg.RedditUserAgent != "linux:go-search:test:v1.0 (by /u/testaccount)" {
		t.Errorf("RedditUserAgent: want %q, got %q",
			"linux:go-search:test:v1.0 (by /u/testaccount)", dcfg.RedditUserAgent)
	}
}

// TestInitRedditOAuthNilWhenNoCreds is the DORMANCY test: when no Reddit env
// vars are set (default deploy), the token manager must stay nil so the legacy
// direct-scrape path is unchanged.
//
// Falsification: remove the credential gate in initRedditOAuth() and the manager
// is always constructed → this test goes RED (manager != nil despite no creds).
func TestInitRedditOAuthNilWhenNoCreds(t *testing.T) {
	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })

	cfg.RedditClientID = ""
	cfg.RedditClientSecret = ""
	cfg.RedditUserAgent = ""

	setupTestFetchers(t)

	initRedditOAuth()

	dcfg := directSearchConfig()
	if dcfg.RedditTokenManager != nil {
		t.Fatal("DORMANCY VIOLATED: RedditTokenManager must be nil when no creds configured; legacy path must be unchanged")
	}
}

// TestInitRedditOAuthNilWhenInvalidUA verifies the fail-safe: even with a
// CLIENT_ID and CLIENT_SECRET set, if the UA fails validation the manager
// stays nil and Init does not crash.
//
// Falsification: remove the UA validation check in initRedditOAuth() and the
// manager is constructed for an invalid UA → this test goes RED.
func TestInitRedditOAuthNilWhenInvalidUA(t *testing.T) {
	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })

	cfg.RedditClientID = "test-client-id"
	cfg.RedditClientSecret = "test-client-secret"
	cfg.RedditUserAgent = "" // invalid: empty

	setupTestFetchers(t)

	initRedditOAuth()

	dcfg := directSearchConfig()
	if dcfg.RedditTokenManager != nil {
		t.Error("fail-safe violated: RedditTokenManager must be nil when UA is invalid (empty)")
	}
}

// TestInitRedditOAuthNilWhenPartialCreds verifies that only CLIENT_ID (missing
// CLIENT_SECRET) results in manager = nil. Partial creds must not construct the
// manager — that would cause a token fetch with empty credentials.
//
// Falsification: remove the CLIENT_SECRET check in initRedditOAuth() and the
// manager is constructed with an empty SECRET → this test goes RED.
func TestInitRedditOAuthNilWhenPartialCreds(t *testing.T) {
	origCfg := cfg
	t.Cleanup(func() { cfg = origCfg })

	cfg.RedditClientID = "test-client-id"
	cfg.RedditClientSecret = "" // missing
	cfg.RedditUserAgent = "linux:go-search:test:v1.0 (by /u/testaccount)"

	setupTestFetchers(t)

	initRedditOAuth()

	dcfg := directSearchConfig()
	if dcfg.RedditTokenManager != nil {
		t.Error("RedditTokenManager must be nil when CLIENT_SECRET is missing (partial creds)")
	}
}

// TestValidateRedditUserAgent is a table-driven test for the redditUAValid helper
// in config.go. Tests cover the full validation matrix:
//   - Empty UA -> rejected
//   - Missing "(by /u/" marker -> rejected
//   - Placeholder tokens (changeme, your-app, placeholder, <scaffold>) -> rejected
//   - "example.com" literal -> rejected (NIT-1 narrower check)
//   - Legit "(by /u/examples)" account -> accepted (NIT-1 regression guard)
//   - Valid canonical format -> accepted
func TestValidateRedditUserAgent(t *testing.T) {
	cases := []struct {
		name  string
		ua    string
		valid bool
	}{
		{name: "empty", ua: "", valid: false},
		{name: "missing_by_u_marker", ua: "MyApp/1.0", valid: false},
		{name: "placeholder_changeme", ua: "MyApp/1.0 (by /u/changeme)", valid: false},
		{name: "placeholder_your_app", ua: "your-app/1.0 (by /u/user)", valid: false},
		{name: "placeholder_angle_bracket", ua: "<appname>/1.0 (by /u/user)", valid: false},
		{name: "placeholder_placeholder", ua: "MyApp/1.0 (by /u/placeholder)", valid: false},
		{name: "reject_example_com", ua: "example.com/1.0 (by /u/user)", valid: false},
		{name: "accept_by_u_examples_account", ua: "MyApp/1.0 (by /u/examples)", valid: true},
		{name: "valid_canonical", ua: "linux:go-search:v1.0 (by /u/testaccount)", valid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := redditUAValid(tc.ua)
			if got != tc.valid {
				t.Errorf("redditUAValid(%q) = %v, want %v", tc.ua, got, tc.valid)
			}
		})
	}
}
