package engine

import (
	"math"
	"time"
)

// Recency ranking constants — multiplicative boost applied on top of cosine similarity.
// initial values; tune against held-out eval set.
const (
	// recencyTau is the e-folding time τ in the exponential recency decay:
	// boost = 1 + recencyMaxBoost * exp(−age/τ).
	// At age=τ the boost is ~1 + recencyMaxBoost/e ≈ 1.11 (for maxBoost=0.30).
	// (Not a half-life; half-life would be τ·ln2 ≈ 125 days.)
	// initial, tune against held-out eval set.
	recencyTau = 180 * 24 * time.Hour

	// recencyMaxBoost is the maximum multiplicative recency bonus (newest videos get ×1+recencyMaxBoost).
	// At age=0: boost=1.30; decays toward 1.0 as video ages.
	// initial, tune against held-out eval set.
	recencyMaxBoost = float32(0.30)
)

// Authority ranking constants — log1p reference-normalised boost (P1).
// initial values; tune against held-out eval set.
const (
	// authorityMaxBoost is the maximum multiplicative authority bonus.
	// ×1.20 at saturated view count; authority is a bounded tie-breaker, not a relevance override.
	// initial, tune against held-out eval set.
	authorityMaxBoost = float32(0.20)

	// authorityRefViews is the reference view count that yields ~maximum authority boost.
	// Videos at or above 1M views are treated as "well-established"; beyond 1M the boost
	// saturates via clamp and additional views add nothing.
	// initial, tune against held-out eval set.
	authorityRefViews = int64(1_000_000)
)

// CompositeScore combines cosine similarity with bounded exponential recency and log1p authority boosts.
//
// Formula: composite = cosine × recencyBoost(uploadedAt, now) × authorityBoost(views)
//
// Multiplicative-neutral invariants:
//   - uploadedAt.IsZero() → recencyBoost=1.0 → composite unaffected by recency
//   - views=0            → authorityBoost=1.0 → composite equals P0 recency-only formula bit-identical
//
// P0 compatibility: passing views=0 yields identical output to the P0 3-arg call.
func CompositeScore(cosine float32, uploadedAt time.Time, views int64, now time.Time) float32 {
	return cosine * recencyBoost(uploadedAt, now) * authorityBoost(views)
}

// recencyBoost returns a multiplicative factor in [1.0, 1.0+recencyMaxBoost].
//
// Formula: boost = 1 + recencyMaxBoost * exp(−age/τ)
// where τ = recencyTau (180 days).
//
//   - age < 0 (future timestamp) → clamped to 0 → same as age=0 (max boost).
//   - uploadedAt.IsZero() → returns 1.0 (neutral; composite equals cosine).
func recencyBoost(uploadedAt, now time.Time) float32 {
	if uploadedAt.IsZero() {
		return 1.0
	}
	age := now.Sub(uploadedAt)
	if age < 0 {
		age = 0 // future publish date: clamp to zero age (max boost)
	}
	decay := math.Exp(-float64(age) / float64(recencyTau))
	return float32(1.0 + float64(recencyMaxBoost)*decay)
}

// authorityBoost returns a multiplicative factor in [1.0, 1.0+authorityMaxBoost].
//
// Formula: boost = 1 + authorityMaxBoost × clamp(log1p(views)/log1p(authorityRefViews), 0, 1)
//
//   - views ≤ 0 → returns 1.0 (neutral; missing/zero view count does not penalise).
//   - views ≥ authorityRefViews → saturates at 1.0+authorityMaxBoost (×1.20 at 1M views).
//
// log1p normalisation avoids min-max batch dependency (council M4: on N=5 results,
// min-max is noise amplification, not ranking). Reference-normalised to a single
// well-known anchor instead.
func authorityBoost(views int64) float32 {
	if views <= 0 {
		return 1.0
	}
	norm := math.Log1p(float64(views)) / math.Log1p(float64(authorityRefViews))
	if norm > 1.0 {
		norm = 1.0 // clamp: saturate at refViews
	}
	return float32(1.0 + float64(authorityMaxBoost)*norm)
}
