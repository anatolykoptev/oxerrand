package engine

// marginalia_budget.go — Redis-backed daily cap for the Marginalia search API.
//
// The Marginalia maintainer granted a personal key on an expectation of 50-100
// queries/day. go-engine's default in-memory budget resets on every restart, so
// this gate is injected as DirectConfig.MarginaliaBudget and survives restarts.
//
// Invariants (same shape as youtube_search_cap.go, ADR-001):
//  1. The check runs BEFORE the HTTP call (go-engine runMarginalia calls Acquire first).
//  2. Redis down or client nil → fail-closed (Acquire returns false). An outage
//     must never amplify spend.
//  3. INCR-first (atomic): the counter is incremented unconditionally and the gate
//     allows only newVal <= limit, so there is no false-allow window.
//  4. The limit is never "unlimited": a non-positive limit falls back to
//     search.DefaultMarginaliaDailyBudget.
//  5. The bucket is the UTC calendar day; the key expires after 48h.
//
// Redis client: shares braveAPIRedisClient (same Redis db as the other spend caps).
// initEngine calls InitBraveAPIRedis when DirectMarginalia is on.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/anatolykoptev/go-engine/search"
)

const (
	// marginaliaBudgetTimeout bounds the Redis round trip inside Acquire, which
	// has no context of its own.
	marginaliaBudgetTimeout = 2 * time.Second

	// marginaliaBudgetKeyTTL outlives the UTC day it counts, so the key vanishes on its own.
	marginaliaBudgetKeyTTL = 48 * time.Hour
)

// marginaliaBudgetKey returns the Redis key for the UTC calendar day of now.
// Format: marginalia:api:count:YYYY-MM-DD
func marginaliaBudgetKey(now time.Time) string {
	d := now.UTC()
	return fmt.Sprintf("marginalia:api:count:%d-%02d-%02d", d.Year(), int(d.Month()), d.Day())
}

// MarginaliaCheckAndIncrement spends one query of the daily budget. It returns
// true when the call is within budget (the counter was incremented) and false
// when the budget is spent or Redis cannot count (fail-closed).
func MarginaliaCheckAndIncrement(ctx context.Context, dailyLimit int) bool {
	if dailyLimit <= 0 {
		dailyLimit = search.DefaultMarginaliaDailyBudget
	}
	if braveAPIRedisClient == nil {
		slog.Debug("marginalia_budget: Redis nil, fail-closed")
		return false
	}

	key := marginaliaBudgetKey(time.Now())
	newVal, err := braveAPIRedisClient.Incr(ctx, key).Result()
	if err != nil {
		slog.Warn("marginalia_budget: Redis INCR error, fail-closed", slog.Any("error", err))
		return false
	}
	if newVal == 1 {
		if expErr := braveAPIRedisClient.Expire(ctx, key, marginaliaBudgetKeyTTL).Err(); expErr != nil {
			slog.Warn("marginalia_budget: Redis EXPIRE error (non-fatal)", slog.Any("error", expErr))
		}
	}

	remaining := int64(dailyLimit) - newVal
	if remaining < 0 {
		remaining = 0
	}
	if reg != nil {
		reg.Gauge(search.MetricMarginaliaBudgetRemaining).Set(float64(remaining))
	}

	if newVal > int64(dailyLimit) {
		slog.Info("marginalia_budget: daily cap reached, skip",
			slog.Int64("count", newVal), slog.Int("limit", dailyLimit))
		return false
	}
	return true
}

// marginaliaBudget implements go-engine's search.MarginaliaBudgetGate on top of
// MarginaliaCheckAndIncrement.
type marginaliaBudget struct{ limit int }

// Acquire reports whether one more Marginalia query is allowed today.
func (b marginaliaBudget) Acquire() bool {
	ctx, cancel := context.WithTimeout(context.Background(), marginaliaBudgetTimeout)
	defer cancel()
	return MarginaliaCheckAndIncrement(ctx, b.limit)
}

// ClampMarginaliaDailyBudget caps an operator-set daily limit at go-engine's
// search.DefaultMarginaliaDailyBudget, the daily cap the key was granted. A
// non-positive limit is returned unchanged: the gate already maps it to the
// default, never to unlimited.
func ClampMarginaliaDailyBudget(limit int) int {
	if limit > search.DefaultMarginaliaDailyBudget {
		slog.Warn("marginalia_budget: MARGINALIA_DAILY_BUDGET above the granted daily cap, clamping",
			slog.Int("requested", limit), slog.Int("clamped_to", search.DefaultMarginaliaDailyBudget))
		return search.DefaultMarginaliaDailyBudget
	}
	return limit
}
