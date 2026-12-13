package engine

import (
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-stealth/proxypool"
)

// TestDirectSearchConfig_MojeekBrowserWiredToProxyWhenEnabled asserts that when
// Mojeek is enabled (DirectMojeek=true, which in production happens only when a
// residential webshare proxy is configured), directSearchConfig() routes Mojeek
// through the PROXY BrowserClient — i.e. dcfg.MojeekBrowser == fetcherProxy.BrowserClient(),
// NOT the direct (no-proxy) client. This is the residential-proxy revival path:
// Mojeek must fetch through cfg.Browser+WithProxyPool, never the direct tlsClientDoer.
//
// Falsification: remove the MojeekBrowser wiring in directSearchConfig() and
// dcfg.MojeekBrowser becomes nil → RED.
func TestDirectSearchConfig_MojeekBrowserWiredToProxyWhenEnabled(t *testing.T) {
	origDirect := fetcherDirect
	origProxy := fetcherProxy
	origCfg := cfg
	t.Cleanup(func() {
		fetcherDirect = origDirect
		fetcherProxy = origProxy
		cfg = origCfg
	})

	fetcherDirect = fetch.New(
		fetch.WithTimeout(5*time.Second),
		fetch.WithDirectFirst(true),
	)
	// Build a proxy fetcher with a REAL (static) pool so BrowserClient() is non-nil.
	pool := proxypool.NewStatic("http://user:pass@proxy.example:8080")
	fetcherProxy = fetch.New(
		fetch.WithTimeout(5*time.Second),
		fetch.WithProxyPool(pool),
	)
	if fetcherProxy.BrowserClient() == nil {
		t.Fatal("test setup: fetcherProxy.BrowserClient() is nil despite a static pool — cannot assert proxy routing")
	}

	cfg.DirectMojeek = true

	dcfg := directSearchConfig()

	if dcfg.MojeekBrowser == nil {
		t.Fatal("directSearchConfig: MojeekBrowser must be non-nil when DirectMojeek=true — Mojeek must route through the proxy doer")
	}
	if dcfg.MojeekBrowser != fetcherProxy.BrowserClient() {
		t.Error("directSearchConfig: MojeekBrowser must be the proxy BrowserClient (residential exit), not the direct client")
	}
	// Mojeek must NOT be wired to the direct client.
	if dcfg.MojeekBrowser == fetcherDirect.DirectClient() {
		t.Error("directSearchConfig: MojeekBrowser must NOT be the direct tlsClientDoer — that egress IP is permanently blocked by Mojeek")
	}
}

// TestDirectSearchConfig_MojeekBrowserNilWhenDisabled asserts that when Mojeek is
// disabled (DirectMojeek=false — no residential proxy), directSearchConfig() leaves
// MojeekBrowser nil so go-engine's runMojeek falls back to the shared direct doer
// (and, since cfg.Mojeek is also false, Mojeek never actually runs).
//
// Falsification: always set MojeekBrowser regardless of DirectMojeek and this goes RED.
func TestDirectSearchConfig_MojeekBrowserNilWhenDisabled(t *testing.T) {
	origDirect := fetcherDirect
	origProxy := fetcherProxy
	origCfg := cfg
	t.Cleanup(func() {
		fetcherDirect = origDirect
		fetcherProxy = origProxy
		cfg = origCfg
	})

	fetcherDirect = fetch.New(
		fetch.WithTimeout(5*time.Second),
		fetch.WithDirectFirst(true),
	)
	pool := proxypool.NewStatic("http://user:pass@proxy.example:8080")
	fetcherProxy = fetch.New(
		fetch.WithTimeout(5*time.Second),
		fetch.WithProxyPool(pool),
	)

	cfg.DirectMojeek = false

	dcfg := directSearchConfig()

	if dcfg.MojeekBrowser != nil {
		t.Error("directSearchConfig: MojeekBrowser must be nil when DirectMojeek=false (no residential proxy → Mojeek off)")
	}
	if dcfg.Mojeek {
		t.Error("directSearchConfig: Mojeek must be false when DirectMojeek=false")
	}
}
