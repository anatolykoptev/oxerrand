package engine

// fetch_ssrf_classes_test.go — SSRF coverage for every tool path that fetches a
// caller-supplied URL (web_url_read -> FetchURLContent / FetchRawContent, and
// ProxyRequest for response-derived URLs), one class at a time (#423).
//
// Falsification (each reverts one go-search call site; all go RED):
//   - TestFetchEntry_RefusesEveryClass: delete guardFetchURL from
//     FetchRawContent (fetch_raw.go) or FetchURLContent (fetch.go).
//   - TestFetchRedirect_*: delete `stealth.WithRedirectGuard(...)` from
//     go-engine fetch/guard.go (vendored; the hop guard is unconditional
//     inside go-engine, there is no go-search line to revert).
//   - TestProxyRequestRedirect_*: make proxyRequestDirect send with the shared
//     httpClient instead of proxyDirectClient.
//   - TestProxyDirect_DNSRebind_RefusedAtDial: make newProxyDirectClient
//     return a plain http.Client (or drop `opts...`).

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	kithttputil "github.com/anatolykoptev/go-kit/httputil"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

type ssrfClass struct{ class, host string }

// ssrfPredicateClasses covers the classes go-kit's netip.Addr predicates
// reject before its explicit blockedPrefixes list is consulted. The /24 rows
// are an RFC1918 private range that must be rejected before the explicit
// prefix list is consulted. Prefix-list rows are not repeated here: ssrfClasses derives those from the vendored go-kit source.
// The CGNAT rows below are written out on purpose, as independent assertions
// that do not follow go-kit's blockedPrefixes list.
var ssrfPredicateClasses = []ssrfClass{
	{"loopback v4", "127.0.0.1"},
	{"loopback v4 other", "127.8.8.8"},
	{"rfc1918 10/8", "10.0.0.5"},
	{"rfc1918 172.16/12", "172.16.0.1"},
	{"rfc1918 192.168/16", "192.168.1.1"},
	{"private /24 .10", "10.0.0.10"},
	{"private /24 .1", "10.0.0.1"},
	{"cloud metadata", "169.254.169.254"},
	{"link-local v4", "169.254.1.1"},
	{"multicast v4", "224.0.0.1"},
	{"cgnat low edge", "100.64.0.1"},
	{"cgnat high edge", "100.127.255.254"},
	{"loopback v6", "[::1]"},
	{"unspecified v6", "[::]"},
	{"ula fc00", "[fc00::1]"},
	{"ula fd00", "[fd00::1]"},
	{"link-local v6", "[fe80::1]"},
	{"multicast v6", "[ff02::1]"},
	{"v4-mapped loopback", "[::ffff:127.0.0.1]"},
	{"v4-mapped private /24 .10", "[::ffff:10.0.0.10]"},
	{"v4-mapped metadata", "[::ffff:169.254.169.254]"},
}

// ssrfClasses returns the predicate rows plus one representative literal for
// every CIDR in go-kit's blockedPrefixes. The prefixes are read from the
// vendored production guard source rather than copied into this test, so a
// newly blocked prefix automatically joins every class loop below.
func ssrfClasses(t *testing.T) []ssrfClass {
	t.Helper()
	out := append([]ssrfClass{}, ssrfPredicateClasses...)
	for _, prefix := range goKitBlockedPrefixes(t) {
		addr := firstHostBit(prefix)
		if !prefix.Contains(addr) {
			t.Fatalf("representative %s is outside %s", addr, prefix)
		}
		out = append(out, ssrfClass{"go-kit " + prefix.String(), urlHostLiteral(addr)})
	}
	return out
}

// goKitBlockedPrefixes extracts the string arguments of the blockedPrefixes
// initializer in vendor/github.com/anatolykoptev/go-kit/httputil/ssrf.go. The
// variable is unexported, so parsing the vendored source is the one way for a
// consumer test to use exactly the production list instead of a copy of it.
func goKitBlockedPrefixes(t *testing.T) []netip.Prefix {
	t.Helper()
	const path = "../../vendor/github.com/anatolykoptev/go-kit/httputil/ssrf.go"
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatalf("parse vendored go-kit ssrf.go: %v", err)
	}
	var cidrs []string
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if name.Name != "blockedPrefixes" || i >= len(vs.Values) {
					continue
				}
				call, ok := vs.Values[i].(*ast.CallExpr)
				if !ok {
					t.Fatalf("blockedPrefixes initializer is %T, want a call", vs.Values[i])
				}
				for _, arg := range call.Args {
					lit, ok := arg.(*ast.BasicLit)
					if !ok {
						t.Fatalf("blockedPrefixes argument is %T, want a string literal", arg)
					}
					cidr, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatalf("unquote blockedPrefixes argument %s: %v", lit.Value, err)
					}
					cidrs = append(cidrs, cidr)
				}
			}
		}
	}
	if len(cidrs) == 0 {
		t.Fatal("no blockedPrefixes CIDRs found in vendored go-kit ssrf.go")
	}
	prefixes := make([]netip.Prefix, 0, len(cidrs))
	for _, cidr := range cidrs {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			t.Fatalf("parse go-kit blocked prefix %q: %v", cidr, err)
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes
}

// firstHostBit returns an address inside prefix by setting the first host bit.
// Using the network address itself would often collide with a predicate-covered
// class (for example :: inside ::/96) and stop proving the explicit prefix row
// is present.
func firstHostBit(prefix netip.Prefix) netip.Addr {
	addr, bits := prefix.Addr(), prefix.Bits()
	if bits == addr.BitLen() {
		return addr
	}
	if addr.Is4() {
		b := addr.As4()
		b[bits/8] |= 1 << (7 - bits%8)
		return netip.AddrFrom4(b)
	}
	b := addr.As16()
	b[bits/8] |= 1 << (7 - bits%8)
	return netip.AddrFrom16(b)
}

func urlHostLiteral(addr netip.Addr) string {
	if addr.Is4() {
		return addr.String()
	}
	return "[" + addr.String() + "]"
}

func withFetchGuardProd(t *testing.T) {
	t.Helper()
	origReg, origGuard, origCfg, origCache := reg, fetchURLGuard, cfg, cacheInst
	t.Cleanup(func() { reg, fetchURLGuard, cfg, cacheInst = origReg, origGuard, origCfg, origCache })
	reg = kitmetrics.NewRegistry()
	fetchURLGuard = checkFetchURL // the production guard, not the TestMain no-op
	cacheInst = nil
	cfg.OxBrowserURL = ""
	cfg.FetchTimeout = 5 * time.Second
}

// Every class is refused at the fetch entry by BOTH shared entries, with the
// typed ErrUnsafeURL, and counted.
func TestFetchEntry_RefusesEveryClass(t *testing.T) {
	withFetchGuardProd(t)
	entries := map[string]func(string) error{
		"FetchURLContent": func(u string) error { _, _, err := FetchURLContent(context.Background(), u); return err },
		"FetchRawContent": func(u string) error { _, err := FetchRawContent(context.Background(), u); return err },
	}
	n := 0
	for _, c := range ssrfClasses(t) {
		for name, fn := range entries {
			n++
			t.Run(name+"/"+c.class, func(t *testing.T) {
				if err := fn("http://" + c.host + ":8890/mcp"); !errors.Is(err, ErrUnsafeURL) {
					t.Fatalf("%s(%s) = %v, want ErrUnsafeURL", name, c.host, err)
				}
			})
		}
	}
	for _, u := range []string{"file:///etc/passwd", "gopher://example.com/", "ftp://example.com/x"} {
		if err := entries["FetchURLContent"](u); !errors.Is(err, ErrUnsafeURL) {
			t.Errorf("scheme %q = %v, want ErrUnsafeURL", u, err)
		}
		n++
	}
	if got := GetMetrics()[MetricFetchURLBlocked]; int(got) != n {
		t.Errorf("%s = %d, want %d", MetricFetchURLBlocked, got, n)
	}
}

// redirectFixture answers /hop with 302 -> target and /final with 200, counting
// hits. It listens on loopback; the fetcher reaches it through
// fetch.WithTestNetwork under the public-looking fixtureHost, so hop 0 passes
// the guard and only the redirect hop can refuse (a loopback URL would be
// refused at hop 0 and prove nothing about the hop guard).
type redirectFixture struct {
	srv    *httptest.Server
	hits   atomic.Int32
	mu     sync.Mutex
	target string
}

func newRedirectFixture(t *testing.T) *redirectFixture {
	t.Helper()
	f := &redirectFixture{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		if r.URL.Path == "/final" {
			_, _ = w.Write([]byte("final body"))
			return
		}
		f.mu.Lock()
		to := f.target
		f.mu.Unlock()
		http.Redirect(w, r, to, http.StatusFound)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *redirectFixture) setTarget(u string) { f.mu.Lock(); f.target = u; f.mu.Unlock() }

func TestFetchRedirect_IntoInternalClasses_Refused(t *testing.T) {
	origDirect, origProxy := fetcherDirect, fetcherProxy
	t.Cleanup(func() { fetcherDirect, fetcherProxy = origDirect, origProxy })
	origReg, origCfg, origCache := reg, cfg, cacheInst
	t.Cleanup(func() { reg, cfg, cacheInst = origReg, origCfg, origCache })
	reg = kitmetrics.NewRegistry()
	cacheInst = nil
	cfg.OxBrowserURL = ""
	cfg.FetchTimeout = 5 * time.Second
	cfg.MaxContentChars = 6000

	fx := newRedirectFixture(t)
	opt := fetch.WithTestNetwork(t, fx.srv.Listener.Addr().String())
	fetcherDirect = fetch.New(fetch.WithTimeout(5*time.Second), opt)
	fetcherProxy = fetcherDirect

	start := "http://" + fixtureHost + "/hop"

	// Control: a redirect to a public name IS followed, so a refusal below is the
	// hop guard and not "this client never follows redirects".
	fx.setTarget("http://" + fixtureHost + "/final")
	got, err := FetchRawContent(context.Background(), start)
	if err != nil || got != "final body" {
		t.Fatalf("control: public redirect = %q, %v; want the final body", got, err)
	}

	for _, c := range ssrfClasses(t) {
		t.Run(c.class, func(t *testing.T) {
			fx.hits.Store(0)
			fx.setTarget("http://" + c.host + ":8890/mcp")
			_, err := FetchRawContent(context.Background(), start)
			if !errors.Is(err, fetch.ErrSSRFBlocked) {
				t.Fatalf("redirect to %s: err = %v, want errors.Is ErrSSRFBlocked", c.host, err)
			}
			// Exactly hop 0 reached the fixture: the guard refused the hop, it
			// was not retried and did not loop.
			if h := fx.hits.Load(); h != 1 {
				t.Fatalf("fixture hits = %d, want 1 (hop 0 only)", h)
			}
		})
	}
}

// publicIPResolver answers every lookup with a public address, so the URL
// fixture.test passes the pre-request guard while fixedAddrRoundTripper routes
// the connection back to the test's loopback listener.
type publicIPResolver struct{}

func (publicIPResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
}

// fixedAddrRoundTripper connects every request to addr, whatever host the URL
// names. It is the stdlib-client equivalent of go-engine fetch.WithTestNetwork:
// the address is fixed by the test, never taken from the caller-supplied URL.
type fixedAddrRoundTripper struct{ addr string }

func (rt fixedAddrRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	d := net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, rt.addr)
		},
		DisableKeepAlives: true,
	}
	return tr.RoundTrip(req)
}

// ProxyRequest's no-proxy fallback must apply the destination guard on every
// redirect hop, not only on the first URL. The fixture is reached through a
// public-looking name while the custom RoundTripper connects back to loopback;
// only the redirect target is attacker-controlled in this test.
func TestProxyRequestRedirect_IntoInternalClasses_Refused(t *testing.T) {
	origProxy, origClient, origHTTP := fetcherProxy, proxyDirectClient, httpClient
	t.Cleanup(func() { fetcherProxy, proxyDirectClient, httpClient = origProxy, origClient, origHTTP })
	fetcherProxy = fetch.New() // no proxy pool: BrowserClient() is nil
	if fetcherProxy.BrowserClient() != nil {
		t.Fatal("setup: want no proxy-backed client")
	}

	fx := newRedirectFixture(t)
	transport := fixedAddrRoundTripper{addr: fx.srv.Listener.Addr().String()}
	// A mutant that sends the request with the shared httpClient instead of
	// proxyDirectClient gets a working but unguarded client here, so the test
	// proves the guarded-client call site rather than failing on test setup.
	httpClient = &http.Client{Timeout: 5 * time.Second, Transport: transport}
	proxyDirectClient = kithttputil.NewSSRFGuardedClient(&http.Client{
		Timeout:   5 * time.Second,
		Transport: transport,
	}, kithttputil.WithResolver(publicIPResolver{}))

	start := "http://" + fixtureHost + "/hop"

	fx.setTarget("http://" + fixtureHost + "/final")
	got, err := ProxyRequest(context.Background(), http.MethodGet, start, nil, nil)
	if err != nil || string(got) != "final body" {
		t.Fatalf("control: public redirect = %q, %v; want the final body", got, err)
	}

	for _, c := range ssrfClasses(t) {
		t.Run(c.class, func(t *testing.T) {
			fx.hits.Store(0)
			fx.setTarget("http://" + c.host + ":8890/mcp")
			_, err := ProxyRequest(context.Background(), http.MethodGet, start, nil, nil)
			if !errors.Is(err, kithttputil.ErrSSRFBlocked) {
				t.Fatalf("redirect to %s: err = %v, want errors.Is ErrSSRFBlocked", c.host, err)
			}
			if h := fx.hits.Load(); h != 1 {
				t.Fatalf("fixture hits = %d, want 1 (hop 0 only)", h)
			}
		})
	}
}

// The production dial tier: no resolver, the dialer resolves natively and its
// ControlContext hook (go-kit DenyBlockedAddress) vets the address actually
// being connected to, which is what defeats DNS rebinding in production. A
// request-level client would refuse "localhost" at its pre-request check first
// and hide this tier, so the dial function is driven directly; it is the
// function NewSSRFGuardedClient installs when no resolver is given. The only
// listener is a loopback socket owned by the test, so a regression cannot reach
// anything else; the assertion is that it never sees a connection.
func TestProxyDirect_ControlHook_RefusesResolvedLoopback(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var accepted atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			_ = c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	dial := kithttputil.GuardedDialContext(nil)

	for _, host := range []string{"127.0.0.1", "localhost"} { // literal, and a name the dialer resolves itself
		addr := net.JoinHostPort(host, strconv.Itoa(port))
		conn, err := dial(context.Background(), "tcp", addr)
		if conn != nil {
			_ = conn.Close()
		}
		if !errors.Is(err, kithttputil.ErrSSRFBlocked) {
			t.Fatalf("dial %s: err = %v, want errors.Is ErrSSRFBlocked", addr, err)
		}
	}
	time.Sleep(100 * time.Millisecond) // let a leaked connection reach Accept
	if n := accepted.Load(); n != 0 {
		t.Fatalf("listener saw %d connection(s), want 0", n)
	}
}

// A name that resolves to a public address at check time and to an internal one
// at dial time (DNS rebinding) is refused at the dial tier — the resolver branch
// (a test seam; production has no resolver, see the Control-hook test above). The resolver is
// asked twice (pre-request check, then dial) and the dial answer is the
// internal one, so only the connect-time tier can produce the refusal.
func TestProxyDirect_DNSRebind_RefusedAtDial(t *testing.T) {
	for _, c := range ssrfClasses(t) {
		t.Run(c.class, func(t *testing.T) {
			internal := net.ParseIP(trimBrackets(c.host))
			res := &rebindResolver{public: net.ParseIP("93.184.216.34"), internal: internal}
			client := newProxyDirectClient(kithttputil.WithResolver(res))

			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://rebind.test:8890/x", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if !errors.Is(err, kithttputil.ErrSSRFBlocked) {
				t.Fatalf("rebind to %s: err = %v, want errors.Is ErrSSRFBlocked", c.host, err)
			}
			if n := res.calls.Load(); n != 2 {
				t.Fatalf("resolver calls = %d, want 2 (check, then dial): the refusal did not come from the dial tier", n)
			}
		})
	}
}

func trimBrackets(h string) string {
	if len(h) > 1 && h[0] == '[' {
		return h[1 : len(h)-1]
	}
	return h
}

// rebindResolver answers public first, internal after.
type rebindResolver struct {
	public, internal net.IP
	calls            atomic.Int32
}

func (r *rebindResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	if r.calls.Add(1) == 1 {
		return []net.IPAddr{{IP: r.public}}, nil
	}
	return []net.IPAddr{{IP: r.internal}}, nil
}
