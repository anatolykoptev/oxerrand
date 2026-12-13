package engine

import (
	"regexp"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-stealth/proxypool"
)

// TestIdentityUserAgentAgreesWithProfile pins the invariant that the UA
// go-search sends through the proxied (Chrome-TLS) transport is the one paired
// with the BrowserClient's TLS fingerprint by go-stealth's BuiltinProfiles —
// not a hardcoded literal that can drift from the JA3. The Chrome major of the
// sent UA must equal the Chrome major of the profile presenting it.
//
// Falsification: revert IdentityUserAgent to return UserAgentChrome and this
// goes RED — UserAgentChrome is the Linux-OS variant, while Identity() resolves
// the first BuiltinProfiles entry (Windows), so the strings differ even when
// the Chrome majors coincide.
func TestIdentityUserAgentAgreesWithProfile(t *testing.T) {
	origProxy := fetcherProxy
	t.Cleanup(func() { fetcherProxy = origProxy })

	// Build a fetcher with a non-nil proxy pool so BrowserClient() is non-nil
	// (same construction path as prod fetcherProxy — bare default profile, no
	// explicit WithProfile). The pool's proxy need not be reachable; the
	// BrowserClient is built in fetch.New regardless.
	pool := proxypool.NewStatic("http://user:pass@proxy.example:8080")
	fetcherProxy = fetch.New(
		fetch.WithTimeout(5*time.Second),
		fetch.WithProxyPool(pool),
	)
	bc := fetcherProxy.BrowserClient()
	if bc == nil {
		t.Fatal("test setup: fetcherProxy.BrowserClient() is nil despite a static pool")
	}

	id := bc.Identity()
	if id.UserAgent == "" {
		t.Fatal("identity UA empty — UserAgentForProfile missing for the default profile?")
	}

	got := IdentityUserAgent()
	if got != id.UserAgent {
		t.Fatalf("IdentityUserAgent() = %q, want identity-paired UA %q (must derive from BrowserClient.Identity, not a hardcoded literal)",
			got, id.UserAgent)
	}
	if got == UserAgentChrome {
		t.Fatalf("IdentityUserAgent() returned the hardcoded UserAgentChrome %q — the Linux-OS variant, not the identity-paired UA %q",
			got, id.UserAgent)
	}
	// Invariant: Chrome major of the sent UA == Chrome major of the TLS profile.
	sentMajor := chromeMajorFromUA(t, got)
	profileMajor := chromeMajorFromProfile(t, string(id.TLSProfile))
	if sentMajor != profileMajor {
		t.Fatalf("sent UA Chrome major %q != profile %q major %q — UA/JA3 mismatch",
			sentMajor, id.TLSProfile, profileMajor)
	}
}

// TestIdentityUserAgentFallsBackWhenNoBrowserClient pins the judgment call:
// when no BrowserClient is configured (direct fallback transport, plain
// net/http whose TLS fingerprint we do not control), IdentityUserAgent keeps
// the UserAgentChrome literal rather than presenting a Chrome UA on a
// non-Chrome TLS transport — that would relocate the mismatch one layer down.
func TestIdentityUserAgentFallsBackWhenNoBrowserClient(t *testing.T) {
	origProxy := fetcherProxy
	t.Cleanup(func() { fetcherProxy = origProxy })

	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second)) // no pool → BrowserClient nil
	if fetcherProxy.BrowserClient() != nil {
		t.Fatal("test setup: expected nil BrowserClient (no proxy pool)")
	}
	if got := IdentityUserAgent(); got != UserAgentChrome {
		t.Fatalf("IdentityUserAgent() with no BrowserClient = %q, want UserAgentChrome %q (direct-fallback transport whose TLS we do not control)",
			got, UserAgentChrome)
	}
}

func chromeMajorFromUA(t *testing.T, ua string) string {
	t.Helper()
	m := regexp.MustCompile(`Chrome/(\d+)`).FindStringSubmatch(ua)
	if m == nil {
		t.Fatalf("no Chrome major in UA %q", ua)
	}
	return m[1]
}

func chromeMajorFromProfile(t *testing.T, p string) string {
	t.Helper()
	m := regexp.MustCompile(`chrome_(\d+)`).FindStringSubmatch(p)
	if m == nil {
		t.Fatalf("no Chrome major in profile %q", p)
	}
	return m[1]
}
