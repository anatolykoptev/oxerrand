package engine

// marginalia_budget_test.go — Marginalia daily-budget gate (key granted for 50-100 queries/day).
//
// Falsification contracts:
//   TestMarginaliaBudgetAtLimit:          cap check removed → 3rd call allowed → RED
//   TestMarginaliaBudgetRedisNil:         nil guard removed → panic / allowed → RED
//   TestMarginaliaBudgetRedisDown:        error handling removed → allowed while Redis is down → RED
//   TestMarginaliaBudgetNonPositiveLimit: fallback removed → limit 0 allows nothing (or everything) → RED
//   TestMarginaliaBudgetKeyUTCDay:        non-UTC bucket → quota counted per local day → RED
//   TestDirectSearchConfig_MarginaliaBudget: assignment in directSearchConfig removed → RED

import (
	"context"
	"io"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-engine/search"
)

func TestMarginaliaBudgetUnderLimit(t *testing.T) {
	_, cleanup := setupMiniRedis(t)
	defer cleanup()

	if !MarginaliaCheckAndIncrement(context.Background(), 2) {
		t.Fatal("first call under limit must be allowed")
	}
	val, err := braveAPIRedisClient.Get(context.Background(), marginaliaBudgetKey(time.Now())).Int64()
	if err != nil || val != 1 {
		t.Fatalf("counter = %d, err = %v; want 1", val, err)
	}
	if ttl := braveAPIRedisClient.TTL(context.Background(), marginaliaBudgetKey(time.Now())).Val(); ttl <= 0 {
		t.Errorf("first INCR must set a TTL, got %v", ttl)
	}
}

func TestMarginaliaBudgetAtLimit(t *testing.T) {
	_, cleanup := setupMiniRedis(t)
	defer cleanup()

	for i := 0; i < 2; i++ {
		if !MarginaliaCheckAndIncrement(context.Background(), 2) {
			t.Fatalf("call %d within limit must be allowed", i+1)
		}
	}
	if MarginaliaCheckAndIncrement(context.Background(), 2) {
		t.Fatal("call past the daily limit must be denied")
	}
}

func TestMarginaliaBudgetRedisNil(t *testing.T) {
	orig := braveAPIRedisClient
	braveAPIRedisClient = nil
	defer func() { braveAPIRedisClient = orig }()

	if MarginaliaCheckAndIncrement(context.Background(), 80) {
		t.Fatal("nil Redis client must fail closed")
	}
}

func TestMarginaliaBudgetRedisDown(t *testing.T) {
	mr, cleanup := setupMiniRedis(t)
	defer cleanup()
	mr.Close()

	if MarginaliaCheckAndIncrement(context.Background(), 80) {
		t.Fatal("Redis outage must fail closed")
	}
}

func TestMarginaliaBudgetNonPositiveLimit(t *testing.T) {
	mr, cleanup := setupMiniRedis(t)
	defer cleanup()

	// A non-positive limit means the default budget, never unlimited.
	_ = mr.Set(marginaliaBudgetKey(time.Now()), strconv.Itoa(search.DefaultMarginaliaDailyBudget))
	if MarginaliaCheckAndIncrement(context.Background(), 0) {
		t.Fatal("limit 0 must fall back to the default budget, not unlimited")
	}
	_ = mr.Set(marginaliaBudgetKey(time.Now()), "10")
	if !MarginaliaCheckAndIncrement(context.Background(), -1) {
		t.Fatal("limit -1 with 10 spent must be allowed under the default budget")
	}
}

func TestMarginaliaBudgetKeyUTCDay(t *testing.T) {
	// 2026-12-04 23:30 in UTC-8 is 2026-12-05 07:30 UTC → UTC bucket.
	loc := time.FixedZone("PST", -8*3600)
	got := marginaliaBudgetKey(time.Date(2026, 12, 4, 23, 30, 0, 0, loc))
	if want := "marginalia:api:count:2026-12-05"; got != want {
		t.Errorf("key = %q, want %q", got, want)
	}
}

// TestDirectSearchConfig_MarginaliaBudget: the gate must be on the DirectConfig the
// engine actually runs, and it must be the Redis-backed one (fail-closed without Redis).
func TestDirectSearchConfig_MarginaliaBudget(t *testing.T) {
	origDirect, origProxy, origCfg, origRedis := fetcherDirect, fetcherProxy, cfg, braveAPIRedisClient
	t.Cleanup(func() {
		fetcherDirect, fetcherProxy, cfg, braveAPIRedisClient = origDirect, origProxy, origCfg, origRedis
	})
	fetcherDirect = fetch.New(fetch.WithTimeout(5*time.Second), fetch.WithDirectFirst(true))
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))
	cfg.DirectFallbackBrowser = false
	cfg.MarginaliaDailyBudget = 1

	dcfg := directSearchConfig()
	if dcfg.MarginaliaBudget == nil {
		t.Fatal("DirectConfig.MarginaliaBudget not wired")
	}

	braveAPIRedisClient = nil
	if dcfg.MarginaliaBudget.Acquire() {
		t.Fatal("budget gate must fail closed without Redis")
	}

	_, cleanup := setupMiniRedis(t)
	defer cleanup()
	if !dcfg.MarginaliaBudget.Acquire() {
		t.Fatal("first Acquire under limit 1 must pass")
	}
	if dcfg.MarginaliaBudget.Acquire() {
		t.Fatal("second Acquire must be denied by the configured limit of 1")
	}
}

// TestMarginaliaBudgetDefaultBoundary pins the default itself: the last admission of a
// non-positive-limit gate passes and the next is denied.
func TestMarginaliaBudgetDefaultBoundary(t *testing.T) {
	_, cleanup := setupMiniRedis(t)
	defer cleanup()

	for i := 1; i <= search.DefaultMarginaliaDailyBudget; i++ {
		if !MarginaliaCheckAndIncrement(context.Background(), 0) {
			t.Fatalf("admission %d must pass under the default budget", i)
		}
	}
	if MarginaliaCheckAndIncrement(context.Background(), 0) {
		t.Fatalf("admission %d must be denied", search.DefaultMarginaliaDailyBudget+1)
	}
}

// countingDoer counts upstream Marginalia requests.
type countingDoer struct{ n atomic.Int32 }

func (d *countingDoer) Do(string, string, map[string]string, io.Reader) ([]byte, map[string]string, int, error) {
	d.n.Add(1)
	return []byte(`{"license":"CC","results":[{"url":"https://a.example/x","title":"A","description":"d"}]}`),
		nil, 200, nil
}

// TestDirectSearchConfig_MarginaliaCache drives the config directSearchConfig really
// builds (Redis cache + Redis budget) through go-engine's SearchDirect: two identical
// queries must cost one upstream request and one budget count.
// RED-ON-REVERT: remove MarginaliaCache from directSearchConfig → 2 requests, count 2.
func TestDirectSearchConfig_MarginaliaCache(t *testing.T) {
	origDirect, origProxy, origCfg := fetcherDirect, fetcherProxy, cfg
	t.Cleanup(func() { fetcherDirect, fetcherProxy, cfg = origDirect, origProxy, origCfg })
	fetcherDirect = fetch.New(fetch.WithTimeout(5*time.Second), fetch.WithDirectFirst(true))
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))
	cfg.DirectFallbackBrowser = false
	cfg.DirectMarginalia = true
	cfg.MarginaliaDailyBudget = search.DefaultMarginaliaDailyBudget

	_, cleanup := setupMiniRedis(t)
	defer cleanup()

	dcfg := directSearchConfig()
	doer := &countingDoer{}
	dcfg.MarginaliaDoer = doer
	dcfg.DDG, dcfg.Startpage, dcfg.Brave, dcfg.Reddit, dcfg.Bing = false, false, false, false, false
	dcfg.Yep, dcfg.Wikipedia, dcfg.Mojeek, dcfg.Yandex.APIKey = false, false, false, ""

	for i := 0; i < 2; i++ {
		res, _ := search.SearchDirect(context.Background(), dcfg, "indieweb blog about zettelkasten", "en")
		if len(res) != 1 {
			t.Fatalf("query %d: got %d results, want 1", i+1, len(res))
		}
	}
	if got := doer.n.Load(); got != 1 {
		t.Errorf("upstream requests = %d, want 1", got)
	}
	count, err := braveAPIRedisClient.Get(context.Background(), marginaliaBudgetKey(time.Now())).Int64()
	if err != nil || count != 1 {
		t.Errorf("budget count = %d (err %v), want 1", count, err)
	}
}

// TestMarginaliaCache_FailOpen: a Redis outage must read as a miss and drop writes,
// never an error or a panic (the budget gate is the fail-closed part).
func TestMarginaliaCache_FailOpen(t *testing.T) {
	c := marginaliaCache{}
	orig := braveAPIRedisClient
	braveAPIRedisClient = nil
	if _, ok := c.Get(context.Background(), "k"); ok {
		t.Error("nil client: Get must miss")
	}
	c.Set(context.Background(), "k", []byte("v"), time.Hour)
	braveAPIRedisClient = orig

	mr, cleanup := setupMiniRedis(t)
	defer cleanup()
	c.Set(context.Background(), "k", []byte("v"), time.Hour)
	if v, ok := c.Get(context.Background(), "k"); !ok || string(v) != "v" {
		t.Fatalf("round trip: got %q %v", v, ok)
	}
	if ttl := mr.TTL("k"); ttl != time.Hour {
		t.Errorf("TTL = %v, want 1h", ttl)
	}
	mr.Close()
	if _, ok := c.Get(context.Background(), "k"); ok {
		t.Error("Redis down: Get must miss")
	}
	c.Set(context.Background(), "k2", []byte("v"), time.Hour)
}
