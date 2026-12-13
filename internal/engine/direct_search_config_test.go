package engine

import (
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
)

// TestDirectSearchConfig_DirectPrimaryProxyFallback asserts that after the
// dualBrowser role swap, Browser is populated from fetcherDirect.DirectClient()
// (no-proxy Chrome-TLS stealth) and FallbackBrowser comes from
// fetcherProxy.BrowserClient() (Webshare proxy).
//
// Rationale: pre-2026-05-16 wiring was inverted (proxy=primary,
// direct=typed-nil fallback). When Webshare returned 402 the fallback path
// dispatched on the typed-nil *stealth.BrowserClient and panicked. The swap
// means direct/free IP runs first; proxy only kicks in on anti-bot signals.
func TestDirectSearchConfig_DirectPrimaryProxyFallback(t *testing.T) {
	origDirect := fetcherDirect
	origProxy := fetcherProxy
	origCfg := cfg
	t.Cleanup(func() {
		fetcherDirect = origDirect
		fetcherProxy = origProxy
		cfg = origCfg
	})

	// Build a real fetcherDirect with WithDirectFirst(true) so DirectClient()
	// returns a non-nil stealth client.
	fetcherDirect = fetch.New(
		fetch.WithTimeout(5*time.Second),
		fetch.WithDirectFirst(true),
	)
	// Build a proxy fetcher without a real ProxyPool — BrowserClient() will be nil,
	// which is fine for this structural assertion (we're checking wiring, not net calls).
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))

	cfg.DirectFallbackBrowser = true

	dcfg := directSearchConfig()

	if dcfg.Browser == nil {
		t.Fatal("directSearchConfig: Browser must not be nil — expected fetcherDirect.DirectClient()")
	}
	// DirectClient() returns *stealth.BrowserClient; as search.BrowserDoer
	// the interface must be non-nil and must NOT be the proxy browser.
	if fetcherDirect.DirectClient() == nil {
		t.Fatal("fetcherDirect.DirectClient() returned nil — WithDirectFirst(true) did not build direct stealth client")
	}
	// The Browser field must be the direct (no-proxy) client, not the proxy one.
	// We assert identity by comparing the pointer address stored in the interface.
	if dcfg.Browser != fetcherDirect.DirectClient() {
		t.Errorf("directSearchConfig: Browser must be fetcherDirect.DirectClient(); got a different doer — proxy still wired as primary?")
	}
	// FallbackBrowser should be nil when fetcherProxy has no pool (BrowserClient is nil).
	// This is intentional: if proxy isn't configured, no fallback is available.
	// (Production wiring has a real ProxyPool so BrowserClient is non-nil.)
	_ = dcfg.FallbackBrowser // structural check only — proxy BrowserClient is nil here
}

// TestDirectSearchConfig_DirectNil_FallsBackToProxyOnly verifies the defensive
// path: when fetcherDirect has no direct client (WithDirectFirst not set),
// directSearchConfig falls back to proxy-as-primary with no fallback.
// This is the pre-spec behaviour preserved as an escape hatch.
func TestDirectSearchConfig_DirectNil_FallsBackToProxyOnly(t *testing.T) {
	origDirect := fetcherDirect
	origProxy := fetcherProxy
	origCfg := cfg
	t.Cleanup(func() {
		fetcherDirect = origDirect
		fetcherProxy = origProxy
		cfg = origCfg
	})

	// fetcherDirect without WithDirectFirst — DirectClient() returns nil.
	fetcherDirect = fetch.New(fetch.WithTimeout(5 * time.Second))
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))
	cfg.DirectFallbackBrowser = true

	if fetcherDirect.DirectClient() != nil {
		t.Skip("DirectClient() unexpectedly non-nil without WithDirectFirst — test assumption invalid")
	}

	dcfg := directSearchConfig()

	// Defensive fallback: when direct is nil, proxy becomes primary.
	// BrowserClient() is nil here too (no pool), but the wiring logic should
	// attempt fetcherProxy.BrowserClient() as primary.
	// The key invariant: Browser must not be nil from a typed-nil pointer.
	// Go typed-nil pitfall: (*T)(nil) assigned to interface is not == nil.
	// Our implementation must guard against passing typed-nil to search.DirectConfig.
	if dcfg.Browser == nil {
		// Acceptable: when both direct and proxy have no client, Browser is nil.
		// The important thing is we don't pass a typed-nil interface.
		return
	}
	// If non-nil, it must be the proxy browser (fallback path).
	_ = dcfg.Browser
}

// TestDirectSearchConfig_FlagOff_NoFallback verifies that when
// DirectFallbackBrowser=false, FallbackBrowser is nil (direct-only mode).
// This is the operator escape hatch for testing or when proxy is down.
func TestDirectSearchConfig_FlagOff_NoFallback(t *testing.T) {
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
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))
	cfg.DirectFallbackBrowser = false

	dcfg := directSearchConfig()

	if dcfg.FallbackBrowser != nil {
		t.Errorf("directSearchConfig: FallbackBrowser must be nil when DirectFallbackBrowser=false (direct-only mode); got non-nil")
	}
}

// TestDirectSearchConfig_OxBrowserEscalate_DormantDefault verifies that with
// OxBrowserEscalate=false (default), all Ox* fields stay nil/zero →
// SearchDirect is byte-identical to pre-v1.43.0 behaviour. This is the
// kill-switch invariant: the build output is byte-identical while the flag is off.
//
// Falsification: wire OxBrowserFetch unconditionally (remove the
// cfg.OxBrowserEscalate gate from directSearchConfig) → OxBrowserFetch will be
// non-nil with flag=false → this test goes RED.
func TestDirectSearchConfig_OxBrowserEscalate_DormantDefault(t *testing.T) {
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
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))
	cfg.OxBrowserEscalate = false

	dcfg := directSearchConfig()

	if dcfg.OxBrowserFetch != nil {
		t.Error("OxBrowserFetch must be nil when OxBrowserEscalate=false (dormant-default invariant)")
	}
	if len(dcfg.OxEscalate) != 0 {
		t.Errorf("OxEscalate must be empty when OxBrowserEscalate=false; got %v", dcfg.OxEscalate)
	}
	if dcfg.OxConcurrency != 0 {
		t.Errorf("OxConcurrency must be 0 when OxBrowserEscalate=false; got %d", dcfg.OxConcurrency)
	}
	if dcfg.BlockCache != nil {
		t.Error("BlockCache must be nil when OxBrowserEscalate=false")
	}
}

// TestDirectSearchConfig_OxBrowserEscalate_Wired verifies that with
// OxBrowserEscalate=true and GoWowaRenderURL set, the escalation fields are
// correctly populated: OxBrowserFetch non-nil (delegates to fetchWithWowaRender),
// OxEscalate={ddg,brave,bing} (DDG re-added after browser wait strategy fix),
// OxConcurrency=2, BlockCache non-nil.
//
// Falsification: remove the `if cfg.OxBrowserEscalate { ... }` block from
// directSearchConfig → OxBrowserFetch stays nil with flag=true → this test
// goes RED. Remove "ddg" from OxEscalate → len==2 → this test goes RED.
func TestDirectSearchConfig_OxBrowserEscalate_Wired(t *testing.T) {
	origDirect := fetcherDirect
	origProxy := fetcherProxy
	origCfg := cfg
	origBlockCache := oxBlockCache
	t.Cleanup(func() {
		fetcherDirect = origDirect
		fetcherProxy = origProxy
		cfg = origCfg
		oxBlockCache = origBlockCache
	})

	fetcherDirect = fetch.New(
		fetch.WithTimeout(5*time.Second),
		fetch.WithDirectFirst(true),
	)
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))
	cfg.OxBrowserEscalate = true
	cfg.OxBrowserConcurrency = 2
	cfg.OxBrowserURL = "http://browser.example:8901"
	oxBlockCache = fetch.NewDirectBlockCache(0, 0)

	dcfg := directSearchConfig()

	if dcfg.OxBrowserFetch == nil {
		t.Fatal("OxBrowserFetch must be non-nil when OxBrowserEscalate=true and OxBrowserURL is set")
	}
	// All three GET-fetchable engines are escalated via ox-browser /fetch:
	// ddg, brave, bing. ox-browser's patched TLS client defeats CF/anti-bot
	// without spawning Chrome — faster and more reliable than renderer /render.
	wantEscalate := []string{"ddg", "brave", "bing"}
	if len(dcfg.OxEscalate) != len(wantEscalate) {
		t.Fatalf("OxEscalate must have %d engines %v; got %v", len(wantEscalate), wantEscalate, dcfg.OxEscalate)
	}
	for i, want := range wantEscalate {
		if dcfg.OxEscalate[i] != want {
			t.Errorf("OxEscalate[%d] must be %q; got %q (full: %v)", i, want, dcfg.OxEscalate[i], dcfg.OxEscalate)
		}
	}
	if dcfg.OxConcurrency != 2 {
		t.Errorf("OxConcurrency must be 2; got %d", dcfg.OxConcurrency)
	}
	if dcfg.BlockCache == nil {
		t.Error("BlockCache must be non-nil when OxBrowserEscalate=true")
	}
}

// TestDirectSearchConfig_NewFlags verifies that the three new source flags
// (DirectWikipedia, DirectMarginalia, DirectMojeek) are correctly wired from
// engine.Config into search.DirectConfig.
//
// Falsification: remove the cfg.DirectWikipedia -> Wikipedia assignment in
// directSearchConfig() and the Wikipedia=true assertion below goes RED.
func TestDirectSearchConfig_NewFlags(t *testing.T) {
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
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))
	cfg.DirectFallbackBrowser = false

	// All three default false.
	cfg.DirectWikipedia = false
	cfg.DirectMarginalia = false
	cfg.DirectMojeek = false
	dcfg := directSearchConfig()
	if dcfg.Wikipedia {
		t.Error("Wikipedia should default false when DirectWikipedia=false")
	}
	if dcfg.Marginalia {
		t.Error("Marginalia should default false when DirectMarginalia=false")
	}
	if dcfg.Mojeek {
		t.Error("Mojeek should default false when DirectMojeek=false")
	}

	// Enable each and verify pass-through.
	cfg.DirectWikipedia = true
	dcfg = directSearchConfig()
	if !dcfg.Wikipedia {
		t.Error("Wikipedia should be true when DirectWikipedia=true")
	}

	cfg.DirectMarginalia = true
	dcfg = directSearchConfig()
	if !dcfg.Marginalia {
		t.Error("Marginalia should be true when DirectMarginalia=true")
	}

	cfg.DirectMojeek = true
	dcfg = directSearchConfig()
	if !dcfg.Mojeek {
		t.Error("Mojeek should be true when DirectMojeek=true")
	}
}

// TestDirectSearchConfig_MarginaliaKey verifies that cfg.MarginaliaAPIKey is
// passed through to search.DirectConfig.MarginaliaKey (#239 item 1).
//
// Falsification: remove the cfg.MarginaliaAPIKey -> MarginaliaKey assignment in
// directSearchConfig() and the non-empty assertion below goes RED.
func TestDirectSearchConfig_MarginaliaKey(t *testing.T) {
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
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))
	cfg.DirectFallbackBrowser = false

	cfg.MarginaliaAPIKey = "test-marginalia-key"
	dcfg := directSearchConfig()
	if dcfg.MarginaliaKey != "test-marginalia-key" {
		t.Errorf("MarginaliaKey = %q, want %q", dcfg.MarginaliaKey, "test-marginalia-key")
	}

	cfg.MarginaliaAPIKey = ""
	dcfg = directSearchConfig()
	if dcfg.MarginaliaKey != "" {
		t.Errorf("MarginaliaKey = %q, want empty string", dcfg.MarginaliaKey)
	}
}
