package engine

import (
	"testing"
	"time"
)

// Tests for authorityBoost and the extended CompositeScore (P1 authority signal).
//
// CompositeScore P1 signature: CompositeScore(cosine, uploadedAt, views int64, now)
// multiplicative-neutral: views=0 → authorityBoost=1.0 → composite == P0 recency-only.

func TestAuthorityBoost_ZeroViews_ReturnsNeutral(t *testing.T) {
	// views=0 → 1.0 (neutral). Graceful: no views data must not penalise.
	got := authorityBoost(0)
	if got != 1.0 {
		t.Fatalf("views=0 must return 1.0 (neutral), got %v", got)
	}
}

func TestAuthorityBoost_GrowsWithViews(t *testing.T) {
	b100k := authorityBoost(100_000)
	b1M := authorityBoost(1_000_000)
	if b100k >= b1M {
		t.Fatalf("boost must grow monotonically with views: 100k=%v 1M=%v", b100k, b1M)
	}
}

func TestAuthorityBoost_ClampBelowMax(t *testing.T) {
	// Far above refViews: must stay clamped at 1.0+authorityMaxBoost.
	got := authorityBoost(1_000_000_000)
	max := float32(1.0 + authorityMaxBoost)
	if got > max+1e-6 {
		t.Fatalf("boost must not exceed 1+authorityMaxBoost=%v, got %v", max, got)
	}
}

func TestAuthorityBoost_OneMillion_NearMaxBoost(t *testing.T) {
	// 1M views = authorityRefViews → log1p(1M)/log1p(1M)=1 → clamp=1 → boost=1+authorityMaxBoost.
	got := authorityBoost(authorityRefViews)
	max := float32(1.0 + authorityMaxBoost)
	if got < max-0.01 {
		t.Fatalf("refViews (%d) should yield near-max boost %v, got %v", authorityRefViews, max, got)
	}
}

func TestCompositeScore_WithAuthority_ZeroViews_BitIdenticalToP0(t *testing.T) {
	// views=0 → authorityBoost=1.0 → composite must equal P0 recency-only formula bit-for-bit.
	// Guards multiplicative-neutral contract: authority signal must not change existing ranking.
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	old := now.AddDate(-2, 0, 0)
	const cosine = float32(0.70)
	p1got := CompositeScore(cosine, old, 0, now)
	p0expected := cosine * recencyBoost(old, now)
	if p1got != p0expected {
		t.Fatalf("views=0 must be bit-identical to recency-only P0: got=%v want=%v", p1got, p0expected)
	}
}

func TestCompositeScore_WithAuthority_RelevanceDominates(t *testing.T) {
	// Off-topic (cosine=0.30) + fresh (1 week) + 10M views must NOT outrank
	// on-topic (cosine=0.85) + old (2 years) + 100 views.
	//
	// Calculation: 0.30 × ~1.30 × 1.20 ≈ 0.468  <  0.85 × ~1.00 × ~1.00 ≈ 0.85
	// Proves cosine (relevance) dominates both recency and authority.
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	fresh := now.AddDate(0, 0, -7) // 1 week old
	old := now.AddDate(-2, 0, 0)   // 2 years old
	offTopicHighViews := CompositeScore(0.30, fresh, 10_000_000, now)
	onTopicLowViews := CompositeScore(0.85, old, 100, now)
	if offTopicHighViews >= onTopicLowViews {
		t.Fatalf("relevance must dominate: off-topic+10Mviews=%v must be < on-topic+100views=%v",
			offTopicHighViews, onTopicLowViews)
	}
}
