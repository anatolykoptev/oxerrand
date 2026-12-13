package engine

// config_reddit_test.go — RED→GREEN tests for Reddit OAuth config fields and
// UA validation gate (Phase 4).
//
// TestConfigRedditOAuthEnvParsing    — all 4 fields parsed from Config struct.
// TestConfigRedditOAuthEmpty         — zero-value Config → all empty, not enabled.
// TestConfigRedditOAuthUAValidation  — RedditOAuthEnabled() UA gate matrix.

import (
	"testing"
)

// TestConfigRedditOAuthEnvParsing verifies that Config fields for Reddit OAuth
// are correctly stored and retrievable. In production these are set by config.go
// (package main) from env vars; here we set them directly on the struct.
//
// Falsification: remove RedditClientID from Config and this test goes RED on
// the field reference compile error.
func TestConfigRedditOAuthEnvParsing(t *testing.T) {
	c := Config{
		RedditClientID:     "test-client-id",
		RedditClientSecret: "test-client-secret",
		RedditUserAgent:    "linux:go-search:v1.0 (by /u/testaccount)",
		RedditOAuthAccount: "testaccount",
	}

	if c.RedditClientID != "test-client-id" {
		t.Errorf("RedditClientID: want %q, got %q", "test-client-id", c.RedditClientID)
	}
	if c.RedditClientSecret != "test-client-secret" {
		t.Errorf("RedditClientSecret: want %q, got %q", "test-client-secret", c.RedditClientSecret)
	}
	if c.RedditUserAgent != "linux:go-search:v1.0 (by /u/testaccount)" {
		t.Errorf("RedditUserAgent: want %q, got %q", "linux:go-search:v1.0 (by /u/testaccount)", c.RedditUserAgent)
	}
	if c.RedditOAuthAccount != "testaccount" {
		t.Errorf("RedditOAuthAccount: want %q, got %q", "testaccount", c.RedditOAuthAccount)
	}
}

// TestConfigRedditOAuthEmpty verifies that a zero-value Config yields empty
// Reddit fields and RedditOAuthEnabled() returns false.
//
// Falsification: if RedditOAuthEnabled() unconditionally returns true, this
// test goes RED on the false assertion.
func TestConfigRedditOAuthEmpty(t *testing.T) {
	c := Config{}

	if c.RedditClientID != "" {
		t.Errorf("RedditClientID: want empty, got %q", c.RedditClientID)
	}
	if c.RedditClientSecret != "" {
		t.Errorf("RedditClientSecret: want empty, got %q", c.RedditClientSecret)
	}
	if c.RedditUserAgent != "" {
		t.Errorf("RedditUserAgent: want empty, got %q", c.RedditUserAgent)
	}
	if c.RedditOAuthAccount != "" {
		t.Errorf("RedditOAuthAccount: want empty, got %q", c.RedditOAuthAccount)
	}
	if c.RedditOAuthEnabled() {
		t.Error("RedditOAuthEnabled(): want false for zero-value Config, got true")
	}
}

// TestConfigRedditOAuthUAValidation exercises the UA validation gate inside
// RedditOAuthEnabled(). Only a UA containing "(by /u/" and free of placeholder
// tokens enables Reddit OAuth.
//
// Falsification: removing any placeholder rejection from RedditOAuthEnabled()
// causes the "changeme" or "your-app" case to incorrectly return true → RED.
func TestConfigRedditOAuthUAValidation(t *testing.T) {
	const (
		validID     = "test-client-id"
		validSecret = "test-client-secret"
	)

	cases := []struct {
		name   string
		ua     string
		wantOK bool
	}{
		{"empty UA", "", false},
		{"missing (by /u/", "linux:go-search:v1.0", false},
		{"changeme placeholder", "linux:app:v1.0 (by /u/changeme)", false},
		{"your-app placeholder", "linux:your-app:v1.0 (by /u/testaccount)", false},
		{"example_com placeholder rejected", "linux:example.com:v1.0 (by /u/testaccount)", false},
		{"angle bracket placeholder", "linux:go-search:v1.0 (by /u/<username>)", false},
		{"placeholder keyword", "linux:go-search:v1.0 (by /u/placeholder)", false},
		{"valid UA", "linux:go-search:v1.0 (by /u/testaccount)", true},
		{"valid UA alt format", "linux:gosearch:v2.3.1 (by /u/some_reddit_user)", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{
				RedditClientID:     validID,
				RedditClientSecret: validSecret,
				RedditUserAgent:    tc.ua,
			}
			got := c.RedditOAuthEnabled()
			if got != tc.wantOK {
				t.Errorf("RedditOAuthEnabled() with UA=%q: want %v, got %v", tc.ua, tc.wantOK, got)
			}
		})
	}
}
