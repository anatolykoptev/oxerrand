package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"time"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"

	"github.com/anatolykoptev/go-engine/metrics"
	"github.com/anatolykoptev/go-engine/queryclass"
	"github.com/anatolykoptev/go-engine/sources"
)

// MarginaliaCache stores raw Marginalia responses across calls and restarts.
// The consuming repo injects a Redis-backed implementation (same shape as
// MarginaliaBudgetGate); this package carries no Redis dependency.
//
// Fail-open contract, the opposite of the budget gate: when the store cannot
// answer, Get returns (nil, false) and Set is a no-op. A cache outage costs one
// budgeted upstream request, it never blocks a search and never spends more
// than the budget allows.
type MarginaliaCache interface {
	// Get returns the bytes stored under key, or (nil, false) on a miss or any
	// store error.
	Get(ctx context.Context, key string) ([]byte, bool)
	// Set stores val under key for ttl. Errors are swallowed by the
	// implementation.
	Set(ctx context.Context, key string, val []byte, ttl time.Duration)
}

// metricMarginaliaRoutedSkip counts queries kept away from Marginalia by the
// routing decision, labelled by the avoided tag that fired
// (reason=news|shopping|local|navigational).
const metricMarginaliaRoutedSkip = "marginalia_routed_skip"

// marginaliaCacheKey builds the cache key from the normalised query (lowercase,
// whitespace collapsed) plus every parameter that changes the upstream result:
// the result count and the page. The query enters the key as its SHA-256 hex
// digest, never as text, so the key length is bounded however long the query
// is. Marginalia's search API takes no language parameter, so none is part of
// the key (adding one would only fragment it). The API key is never part of
// the key.
func marginaliaCacheKey(query string) string {
	q := strings.Join(strings.Fields(strings.ToLower(query)), " ")
	sum := sha256.Sum256([]byte(q))
	return "marginalia:resp:v2:count=" + strconv.Itoa(marginaliaResultCount) + ":page=1:q=" + hex.EncodeToString(sum[:])
}

// marginaliaCacheGet returns a cached response, counting the hit or miss.
func marginaliaCacheGet(ctx context.Context, c MarginaliaCache, key string, m *metrics.Registry) ([]sources.Result, bool) {
	if raw, ok := c.Get(ctx, key); ok {
		var res []sources.Result
		if err := json.Unmarshal(raw, &res); err == nil && len(res) > 0 {
			if m != nil {
				m.Incr(MetricMarginaliaCacheHits)
			}
			return res, true
		}
		slog.Warn("marginalia: undecodable cache entry, treating as miss")
	}
	if m != nil {
		m.Incr(MetricMarginaliaCacheMisses)
	}
	return nil, false
}

// marginaliaCacheSet stores a response. Empty results are not cached: a 429 is
// reported as (nil, nil) by searchMarginaliaDirect and must not be pinned for
// 24 h as "no results".
func marginaliaCacheSet(ctx context.Context, c MarginaliaCache, key string, res []sources.Result) {
	if len(res) == 0 {
		return
	}
	raw, err := json.Marshal(res)
	if err != nil {
		slog.Warn("marginalia: cache encode failed", slog.Any("error", err))
		return
	}
	c.Set(ctx, key, raw, MarginaliaCacheTTL)
}

// marginaliaSourceID is the queryclass descriptor ID for the Marginalia leg.
const marginaliaSourceID = "marginalia"

// directSourceDescriptors is the queryclass registry used by the direct
// fan-out. Marginalia is a default leg except for the intents its
// independent-web index cannot serve. Avoids keeps the pre-queryclass
// first-match order so a query carrying several avoided intents keeps the same
// marginalia_routed_skip reason.
var directSourceDescriptors = []queryclass.Descriptor{
	{
		ID: marginaliaSourceID,
		Avoids: []queryclass.Tag{
			queryclass.TagNavigational,
			queryclass.TagNews,
			queryclass.TagShopping,
			queryclass.TagLocal,
		},
		Default: true,
	},
}

// marginaliaRouteAllows reports whether Marginalia should run for query and
// counts a skip under the avoided queryclass tag. A classification already in
// ctx wins; a standalone caller gets the rules-only classifier (no embedder).
func marginaliaRouteAllows(ctx context.Context, query string, m *metrics.Registry) bool {
	r, ok := queryclass.FromContext(ctx)
	if !ok {
		r = queryclass.Classify(ctx, queryclass.Query{Text: query})
	}
	_, skipped := queryclass.Select(directSourceDescriptors, r)
	for _, skip := range skipped {
		if skip.ID != marginaliaSourceID {
			continue
		}
		if m != nil {
			m.Incr(kitmetrics.Label(metricMarginaliaRoutedSkip, "reason", skip.Reason))
		}
		return false
	}
	return true
}
