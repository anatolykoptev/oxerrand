package engine

import (
	"math"
	"testing"
	"time"
)

// Tests for CompositeScore and recencyBoost (youtube_ranking.go).
// Plan P0 requirements: recency-boost grows for fresh; ZeroUploadedAt → composite==cosine
// bit-identical; clamp works; relevance dominates over freshness.

func TestCompositeScore_ZeroUploadAt_EqualsCosineBitIdentical(t *testing.T) {
	// uploadedAt.IsZero() + views=0 → recencyBoost=1.0, authorityBoost=1.0 → composite≡cosine (bit-identical).
	// Guards the graceful structural degradation contract (both P0 and P1 neutral paths).
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	const cosine = float32(0.75)
	got := CompositeScore(cosine, time.Time{}, 0, now)
	if got != cosine {
		t.Fatalf("zero uploadedAt+views=0 must yield composite==cosine bit-identical, want %v got %v", cosine, got)
	}
}

func TestCompositeScore_FreshVideoHigherBoost(t *testing.T) {
	// Monotonic: fresh video scores higher than old video at identical cosine and views.
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	fresh := now.AddDate(0, 0, -7) // 1 week old
	old := now.AddDate(-2, 0, 0)   // 2 years old
	const cosine = float32(0.70)
	freshScore := CompositeScore(cosine, fresh, 0, now)
	oldScore := CompositeScore(cosine, old, 0, now)
	if freshScore <= oldScore {
		t.Fatalf("fresh video must score higher than old: fresh=%v old=%v", freshScore, oldScore)
	}
}

func TestCompositeScore_Clamp(t *testing.T) {
	// Score must stay within [cosine, cosine*(1+recencyMaxBoost)*(1+authorityMaxBoost)] with views=0.
	// With views=0 authority is neutral (×1.0), so upper bound is cosine*(1+recencyMaxBoost).
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	const cosine = float32(0.80)
	// age=0, views=0 → maximum recency boost, neutral authority
	got := CompositeScore(cosine, now, 0, now)
	maxAllowed := cosine * (1 + recencyMaxBoost)
	if got > maxAllowed+1e-6 {
		t.Fatalf("composite must not exceed cosine*(1+recencyMaxBoost)=%v, got %v", maxAllowed, got)
	}
	if got < cosine-1e-6 {
		t.Fatalf("composite must be >= cosine=%v, got %v", cosine, got)
	}
}

func TestCompositeScore_RelevanceDominance(t *testing.T) {
	// Off-topic fresh MUST NOT outrank on-topic old (views=0 for both, testing recency-only dominance).
	// Cosine is the dominant factor; freshness is a bounded tie-breaker only.
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	fresh := now.AddDate(0, 0, -7) // 1 week old
	old := now.AddDate(-2, 0, 0)   // 2 years old
	offTopicFresh := CompositeScore(0.30, fresh, 0, now)
	onTopicOld := CompositeScore(0.85, old, 0, now)
	if offTopicFresh >= onTopicOld {
		t.Fatalf("relevance must dominate: off-topic-fresh=%v must be < on-topic-old=%v", offTopicFresh, onTopicOld)
	}
}

func TestCompositeScore_FutureTimestamp_ClampsToMaxBoost(t *testing.T) {
	// Future upload date → age clamped to 0 → identical boost as age=0. views=0 (authority neutral).
	now := time.Date(2026, 6, 26, 0, 0, 0, 0, time.UTC)
	future := now.Add(24 * time.Hour)
	const cosine = float32(0.50)
	got := CompositeScore(cosine, future, 0, now)
	atNow := CompositeScore(cosine, now, 0, now)
	if math.Abs(float64(got-atNow)) > 1e-6 {
		t.Fatalf("future timestamp must clamp to same boost as now: got=%v atNow=%v", got, atNow)
	}
}
