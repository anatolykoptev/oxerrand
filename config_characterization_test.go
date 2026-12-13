package main

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/anatolykoptev/go-engine/search"
	"github.com/anatolykoptev/go-stealth/proxypool"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// TestInitEngineCharacterization pins what initEngine derives from the
// environment for the optional subsystems it constructs: proxy pool, account service
// and go-threads clients.
func TestInitEngineCharacterization(t *testing.T) {
	clearEnv := func(t *testing.T) {
		for _, k := range []string{
			"WEBSHARE_PROXY_PASSWORD", "WEBSHARE_PROXY_USERNAME", "WEBSHARE_API_KEY",
			"GO_SOCIAL_URL", "GO_SOCIAL_TOKEN", "THREADS_WOWA_URL", "REDIS_URL",
			"LIBRARY_ENC_KEY", "BRAVE_API_KEY", "YOUTUBE_API_KEY", "LLM_MODEL",
			"MARGINALIA_API_KEY", "GO_WOWA_RENDER_URL", "LLM_API_BASE",
		} {
			t.Setenv(k, "")
		}
	}

	t.Run("nothing configured leaves optional clients nil", func(t *testing.T) {
		clearEnv(t)
		c := initEngine(context.Background())
		if c.ProxyPool != nil || c.SocialClient != nil || c.Threads != nil {
			t.Fatalf("pool=%v social=%v threads=%v, want all nil", c.ProxyPool, c.SocialClient, c.Threads)
		}
		if c.LLMModel != "gemini-3.1-flash-lite-preview" {
			t.Fatalf("LLMModel default = %q", c.LLMModel)
		}
		if c.GoWowaRenderURL != "" {
			t.Errorf("GoWowaRenderURL default = %q, want empty (render escalation disabled)", c.GoWowaRenderURL)
		}
		const wantLLMAPIBase = "https://generativelanguage.googleapis.com/v1beta/openai"
		if c.LLMAPIBase != wantLLMAPIBase {
			t.Errorf("LLMAPIBase default = %q, want %q", c.LLMAPIBase, wantLLMAPIBase)
		}
	})
	t.Run("account service URL builds the social client", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("GO_SOCIAL_URL", "http://127.0.0.1:1")
		if c := initEngine(context.Background()); c.SocialClient == nil {
			t.Fatal("SocialClient = nil, want a client")
		}
	})
	t.Run("webshare rotating password builds a pool", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("WEBSHARE_PROXY_PASSWORD", "x")
		t.Setenv("WEBSHARE_PROXY_USERNAME", "user")
		c := initEngine(context.Background())
		_, initPool := resolveFetchMode(fetchDirectFirst)
		if (c.ProxyPool != nil) != initPool {
			t.Fatalf("pool=%v initPool=%v: the pool must exist exactly when the fetch mode allows it", c.ProxyPool, initPool)
		}
	})
	t.Run("threads wowa URL builds the threads client", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("THREADS_WOWA_URL", "http://127.0.0.1:1")
		c := initEngine(context.Background())
		if (c.Threads == nil) != (threadsInitErr != nil) {
			t.Fatalf("threads=%v err=%v: exactly one of client/error must be set", c.Threads, threadsInitErr)
		}
	})
	t.Run("internal service secret wires into renderer auth", func(t *testing.T) {
		clearEnv(t)
		const secret = "internal-secret-under-test"
		t.Setenv("INTERNAL_SERVICE_SECRET", secret)
		c := initEngine(context.Background())
		if c.GoWowaInternalSecret != secret {
			t.Fatalf("GoWowaInternalSecret = %q, want INTERNAL_SERVICE_SECRET value", c.GoWowaInternalSecret)
		}
	})
	t.Run("MARGINALIA_API_KEY wires into MarginaliaAPIKey", func(t *testing.T) {
		clearEnv(t)
		t.Setenv("MARGINALIA_API_KEY", "test-marginalia-key")
		c := initEngine(context.Background())
		if c.MarginaliaAPIKey != "test-marginalia-key" {
			t.Fatalf("MarginaliaAPIKey = %q, want test-marginalia-key", c.MarginaliaAPIKey)
		}
	})
	t.Run("MARGINALIA_DAILY_BUDGET clamps to the granted cap", func(t *testing.T) {
		for _, tc := range []struct {
			env  string
			want int
		}{
			{"", search.DefaultMarginaliaDailyBudget},
			{"40", 40},
			{strconv.Itoa(search.DefaultMarginaliaDailyBudget), search.DefaultMarginaliaDailyBudget},
			{strconv.Itoa(search.DefaultMarginaliaDailyBudget + 1), search.DefaultMarginaliaDailyBudget},
		} {
			clearEnv(t)
			if tc.env != "" {
				t.Setenv("MARGINALIA_DAILY_BUDGET", tc.env)
			}
			if c := initEngine(context.Background()); c.MarginaliaDailyBudget != tc.want {
				t.Fatalf("MARGINALIA_DAILY_BUDGET=%q: MarginaliaDailyBudget = %d, want %d", tc.env, c.MarginaliaDailyBudget, tc.want)
			}
		}
	})
	t.Run("MARGINALIA_API_KEY unset leaves MarginaliaAPIKey empty", func(t *testing.T) {
		clearEnv(t)
		c := initEngine(context.Background())
		if c.MarginaliaAPIKey != "" {
			t.Fatalf("MarginaliaAPIKey = %q, want empty", c.MarginaliaAPIKey)
		}
	})
}

func TestInitProxyPoolFallsBackToAPIPoolWhenUsernameMissing(t *testing.T) {
	t.Setenv("WEBSHARE_PROXY_PASSWORD", "pw")
	t.Setenv("WEBSHARE_PROXY_USERNAME", "")
	t.Setenv("WEBSHARE_API_KEY", "api-key")

	wantPool, err := proxypool.NewWebshareRotating("api-pool-marker", "pw", "US")
	if err != nil {
		t.Fatalf("build marker pool: %v", err)
	}
	origNewAPIPool := newWebshareAPIPoolFn
	t.Cleanup(func() { newWebshareAPIPoolFn = origNewAPIPool })
	newWebshareAPIPoolFn = func(apiKey string) proxypool.ProxyPool {
		if apiKey != "api-key" {
			t.Errorf("API pool key = %q, want %q", apiKey, "api-key")
		}
		return wantPool
	}

	if got := initProxyPool(true); got != wantPool {
		t.Fatalf("initProxyPool with incomplete rotating credentials and an API key = %v, want API pool %v", got, wantPool)
	}
}

func TestInitEngineReportsIncompleteRotatingCredentialsInDirectMode(t *testing.T) {
	t.Setenv("WEBSHARE_PROXY_PASSWORD", "pw")
	t.Setenv("WEBSHARE_PROXY_USERNAME", "")
	t.Setenv("WEBSHARE_API_KEY", "")

	origMode := fetchDirectFirst
	fetchDirectFirst = "direct"
	t.Cleanup(func() { fetchDirectFirst = origMode })

	var buf bytes.Buffer
	prevLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prevLog) })

	initEngine(context.Background())

	const warning = "WEBSHARE_PROXY_USERNAME is required when WEBSHARE_PROXY_PASSWORD is set"
	if got := strings.Count(buf.String(), warning); got != 1 {
		t.Fatalf("incomplete rotating-credential warning count = %d, want 1; logs:\n%s", got, buf.String())
	}
}

func TestInitProxyPoolRequiresUsername(t *testing.T) {
	t.Setenv("WEBSHARE_PROXY_PASSWORD", "pw")
	t.Setenv("WEBSHARE_PROXY_USERNAME", "")
	t.Setenv("WEBSHARE_API_KEY", "")
	if got := initProxyPool(true); got != nil {
		t.Fatal("initProxyPool with password but no username returned a pool, want nil")
	}
}

// TestInitEngineMarginaliaGateUsesRedis drives initEngine itself: with Marginalia on and
// both sibling keys empty, the shared Redis client must still be initialised, or the
// fail-closed gate would silently shed every Marginalia query.
func TestInitEngineMarginaliaGateUsesRedis(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mr.Close)

	for _, k := range []string{"BRAVE_API_KEY", "YOUTUBE_API_KEY", "LIBRARY_ENC_KEY", "LLM_MODEL"} {
		t.Setenv(k, "")
	}
	t.Setenv("REDIS_URL", "redis://"+mr.Addr()+"/0")
	orig := directMarginalia
	directMarginalia = true
	t.Cleanup(func() { directMarginalia = orig })

	initEngine(context.Background())

	if !engine.MarginaliaCheckAndIncrement(context.Background(), 5) {
		t.Fatal("Marginalia budget gate denied a query: the Redis client was not initialised for a Marginalia-only deployment")
	}
}

func TestNeedsSpendCapRedis(t *testing.T) {
	cases := []struct {
		name string
		c    engine.Config
		want bool
	}{
		{"nothing configured", engine.Config{}, false},
		{"brave key", engine.Config{BraveAPIKey: "k"}, true},
		{"youtube key", engine.Config{YouTubeAPIKey: "k"}, true},
		{"marginalia direct on", engine.Config{DirectMarginalia: true}, true},
	}
	for _, tc := range cases {
		if got := needsSpendCapRedis(tc.c); got != tc.want {
			t.Errorf("%s: needsSpendCapRedis = %v, want %v", tc.name, got, tc.want)
		}
	}
}
