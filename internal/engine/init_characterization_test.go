package engine

import (
	"testing"
	"time"

	engmetrics "github.com/anatolykoptev/go-engine/metrics"
	"golang.org/x/time/rate"
)

// TestInitCharacterization pins the defaults the real Init() wires per subsystem.
func TestInitCharacterization(t *testing.T) {
	snap := snapshotEngine()
	origSem, origBlock, origPacer, origExtra := oxSearchSem, oxBlockCache, scraperPacer, extraClient
	origStart, origBrave, origYahoo, origKeen := startpageLimiter, braveLimiter, yahooLimiter, keenableLimiter
	t.Cleanup(func() {
		restoreEngine(snap)
		oxSearchSem, oxBlockCache, scraperPacer, extraClient = origSem, origBlock, origPacer, origExtra
		startpageLimiter, braveLimiter, yahooLimiter, keenableLimiter = origStart, origBrave, origYahoo, origKeen
	})

	run := func(c Config) {
		reg = engmetrics.New() // avoid duplicate Prometheus registration across Init calls
		extraClient = nil
		Init(c)
	}

	t.Run("minimal config uses documented defaults", func(t *testing.T) {
		run(Config{FetchTimeout: 3 * time.Second, MaxContentChars: 500, ResearchDomainBlacklist: []string{"blocked.example"}})
		if cap(oxSearchSem) != 2 {
			t.Errorf("oxSearchSem cap = %d, want 2 when OxBrowserConcurrency is unset", cap(oxSearchSem))
		}
		if embedInst != nil || searxngInst != nil {
			t.Errorf("embedInst=%v searxngInst=%v, want both nil without URLs", embedInst, searxngInst)
		}
		if httpClient == nil || httpClient.Timeout != 15*time.Second {
			t.Errorf("httpClient = %+v, want 15s timeout", httpClient)
		}
		if fetcherProxy == nil || fetcherDirect == nil || extractorInst == nil || scraperPacer == nil || oxBlockCache == nil || extraClient == nil {
			t.Error("a core subsystem was left unset")
		}
		if lim := ddgLimiter; lim.Limit() != rate.Limit(2) || lim.Burst() != 3 {
			t.Errorf("ddgLimiter = %v/%d, want 2/3", lim.Limit(), lim.Burst())
		}
		for name, lim := range map[string]*rate.Limiter{"startpage": startpageLimiter, "brave": braveLimiter, "yahoo": yahooLimiter, "keenable": keenableLimiter} {
			if lim.Limit() != rate.Limit(1) || lim.Burst() != 2 {
				t.Errorf("%s limiter = %v/%d, want 1/2", name, lim.Limit(), lim.Burst())
			}
		}
		if Cfg != &cfg {
			t.Error("Cfg does not point at cfg")
		}
		kept := FilterByDomain([]SearxngResult{{URL: "https://blocked.example/x"}, {URL: "https://ok.example/y"}}, cfg.ResearchDomainFilter)
		if len(kept) != 1 || kept[0].URL != "https://ok.example/y" {
			t.Errorf("compiled ResearchDomainFilter kept %v", kept)
		}
	})
	t.Run("urls and concurrency switch the optional subsystems on", func(t *testing.T) {
		run(Config{
			FetchTimeout:         3 * time.Second,
			MaxContentChars:      500,
			OxBrowserConcurrency: 5,
			SearxngURL:           "http://127.0.0.1:1",
			EmbedURL:             "http://127.0.0.1:1",
		})
		if cap(oxSearchSem) != 5 {
			t.Errorf("oxSearchSem cap = %d, want 5", cap(oxSearchSem))
		}
		if searxngInst == nil || embedInst == nil {
			t.Errorf("searxngInst=%v embedInst=%v, want both set", searxngInst, embedInst)
		}
	})
}
