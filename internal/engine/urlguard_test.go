package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

func TestValidateResultURL(t *testing.T) {
	cases := []struct {
		name string
		url  string
		ok   bool
	}{
		// allowed
		{"https public host", "https://example.com/a?b=1", true},
		{"http public host", "http://sub.example.co.uk:8080/x", true},
		{"public IPv4 literal", "https://8.8.8.8/", true},
		{"public IPv6 literal", "https://[2606:4700:4700::1111]/", true},
		{"uppercase scheme", "HTTPS://example.com/", true},
		{"idn punycode", "https://xn--e1afmkfd.xn--p1ai/", true},
		{"trailing dot public", "https://example.com./", true},
		// scheme
		{"file", "file:///etc/passwd", false},
		{"gopher", "gopher://example.com/", false},
		{"ftp", "ftp://example.com/", false},
		{"javascript", "javascript:alert(1)", false},
		{"no scheme", "//127.0.0.1/", false},
		{"bare host", "example.com/path", false},
		{"empty", "", false},
		// userinfo
		{"userinfo", "https://user:pw@example.com/", false},
		{"userinfo user only", "https://user@example.com/", false},
		{"backslash userinfo trick", `http://example.com\@127.0.0.1/`, false},
		// IPv4 loopback / private / link-local / CGNAT / unspecified / multicast
		{"loopback", "http://127.0.0.1/", false},
		{"loopback other", "http://127.8.8.8:9000/", false},
		{"rfc1918 10", "http://10.0.0.5/", false},
		{"rfc1918 172", "http://172.16.0.1/", false},
		{"rfc1918 192", "http://192.168.1.1/", false},
		{"metadata", "http://169.254.169.254/latest/meta-data/", false},
		{"cgnat", "http://100.64.0.1/", false},
		{"unspecified", "http://0.0.0.0/", false},
		{"multicast", "http://224.0.0.1/", false},
		// IPv6
		{"v6 loopback", "http://[::1]/", false},
		{"v6 unspecified", "http://[::]/", false},
		{"v6 ula", "http://[fd00::1]/", false},
		{"v6 link-local", "http://[fe80::1]/", false},
		{"v6 multicast", "http://[ff02::1]/", false},
		{"v6 zone", "http://[fe80::1%25eth0]/", false},
		{"v4-mapped loopback", "http://[::ffff:127.0.0.1]/", false},
		{"v4-mapped loopback hex", "http://[::ffff:7f00:1]/", false},
		{"v4-mapped metadata", "http://[::ffff:169.254.169.254]/", false},
		{"v4-mapped private", "http://[::ffff:10.0.0.1]/", false},
		{"nat64", "http://[64:ff9b::7f00:1]/", false},
		{"6to4", "http://[2002:7f00:1::]/", false},
		// alternate encodings
		{"decimal ip", "http://2130706433/", false},
		{"hex ip", "http://0x7f000001/", false},
		{"hex dotted", "http://0x7f.0.0.1/", false},
		{"hex last label", "http://127.0.0.0x1/", false},
		{"octal dotted", "http://0177.0.0.1/", false},
		{"octal leading zero", "http://017700000001/", false},
		{"short form", "http://127.1/", false},
		{"short form 3", "http://127.0.1/", false},
		{"percent-encoded host", "http://%31%32%37.0.0.1/", false},
		// trailing dots
		{"loopback trailing dot", "http://127.0.0.1./", false},
		{"localhost trailing dot", "http://localhost./", false},
		{"loopback many dots", "http://127.0.0.1.../", false},
		// names
		{"localhost", "http://localhost/", false},
		{"localhost upper", "http://LOCALHOST:8080/", false},
		{"localhost subdomain", "http://foo.localhost/", false},
		{"single label", "http://intranet/", false},
		{"single label docker", "http://redis:6379/", false},
		{"single label https", "https://metadata/", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateResultURL(tc.url)
			if tc.ok && err != nil {
				t.Fatalf("ValidateResultURL(%q) = %v, want nil", tc.url, err)
			}
			if !tc.ok {
				if err == nil {
					t.Fatalf("ValidateResultURL(%q) = nil, want ErrUnsafeURL", tc.url)
				}
				if !errors.Is(err, ErrUnsafeURL) {
					t.Fatalf("ValidateResultURL(%q) = %v, want errors.Is ErrUnsafeURL", tc.url, err)
				}
			}
		})
	}
}

// Ingest wiring: an engine result with an internal URL is dropped at the merge
// sink and counted; the public result survives.
func TestFuseRRF_DropsUnsafeResultURLs(t *testing.T) {
	orig := reg
	t.Cleanup(func() { reg = orig })
	reg = kitmetrics.NewRegistry()

	sets := [][]SearxngResult{
		{{URL: "http://127.0.0.1:8901/health", Title: "bad"}, {URL: "https://example.com/a", Title: "ok"}},
		{{URL: "http://169.254.169.254/latest/", Title: "bad2"}, {URL: "file:///etc/passwd"}},
	}
	got := fuseRRF(sets)
	if len(got) != 1 || got[0].URL != "https://example.com/a" {
		t.Fatalf("fuseRRF kept %+v, want only https://example.com/a", got)
	}
	if n := GetMetrics()[MetricResultURLDropped]; n != 3 {
		t.Fatalf("%s = %d, want 3", MetricResultURLDropped, n)
	}
}

// Fetch wiring: an engine result with an internal URL reaches neither the
// ox-browser /read leg nor the direct fetcher doer.
func TestFetchContents_InternalURLNeverReachesFetchers(t *testing.T) {
	origCirc, origCfg, origReg := oxCirc, cfg, reg
	origProxy, origExtractor, origCache, origGuard := fetcherProxy, extractorInst, cacheInst, fetchURLGuard
	t.Cleanup(func() {
		oxCirc, cfg, reg = origCirc, origCfg, origReg
		fetcherProxy, extractorInst, cacheInst, fetchURLGuard = origProxy, origExtractor, origCache, origGuard
	})
	reg = kitmetrics.NewRegistry()
	cacheInst = nil
	fetchURLGuard = checkFetchURL // the production guard, not the TestMain no-op

	var directHits, oxHits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		_, _ = w.Write([]byte("<html><body><article><p>secret internal page</p></article></body></html>"))
	}))
	defer internal.Close()
	ox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oxHits.Add(1)
		_, _ = w.Write([]byte(`{"content":"x"}`))
	}))
	defer ox.Close()

	cfg.OxBrowserURL = ox.URL
	cfg.FetchTimeout = 5 * time.Second
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))

	results := []SearxngResult{{URL: internal.URL + "/admin"}, {URL: "http://169.254.169.254/latest/meta-data/"}}
	if got := fetchContentsParallel(context.Background(), results); len(got) != 0 {
		t.Fatalf("fetchContentsParallel returned content for internal URLs: %v", got)
	}
	if directHits.Load() != 0 || oxHits.Load() != 0 {
		t.Fatalf("internal URL reached a fetcher: direct=%d ox=%d, want 0/0", directHits.Load(), oxHits.Load())
	}
	if n := GetMetrics()[MetricFetchURLBlocked]; n != 2 {
		t.Fatalf("%s = %d, want 2", MetricFetchURLBlocked, n)
	}
	if _, err := FetchRawContent(context.Background(), internal.URL+"/raw"); !errors.Is(err, ErrUnsafeURL) {
		t.Fatalf("FetchRawContent(loopback) err = %v, want ErrUnsafeURL", err)
	}
	if directHits.Load() != 0 {
		t.Fatalf("FetchRawContent reached the fetcher doer: %d hits", directHits.Load())
	}
}
