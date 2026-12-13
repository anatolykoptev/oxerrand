package engine

// User-Agent strings used across HTTP clients.
const (
	UserAgentBot    = "GoSearch/1.0"
	UserAgentChrome = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
)

// IdentityUserAgent returns the User-Agent paired with the proxy
// BrowserClient's TLS fingerprint via go-stealth's BuiltinProfiles, so the UA
// a target sees agrees with the JA3 it measures instead of a hardcoded literal
// that can drift from the fingerprint. Returns UserAgentChrome when no
// BrowserClient is configured — the direct fallback transport (plain net/http)
// whose TLS fingerprint we do not control, where presenting a Chrome UA would
// relocate the mismatch one layer down rather than remove it.
func IdentityUserAgent() string {
	if bc := fetcherProxy.BrowserClient(); bc != nil {
		return bc.Identity().UserAgent
	}
	return UserAgentChrome
}
