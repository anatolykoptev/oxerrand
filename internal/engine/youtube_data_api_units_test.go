package engine

// youtube_data_api_units_test.go — unit tests for IncrYouTubeDataAPIUnits.
//
// Verifies that each call to IncrYouTubeDataAPIUnits adds 100 quota units to
// the correct labelled bucket (key=primary or key=fallback) in the registry
// snapshot.
//
// RED guarantee: if IncrYouTubeDataAPIUnits is deleted or the label key
// changes, reg.Snapshot() will not contain the expected bucket keys and
// the assertions below will read 0 instead of the expected values.
// If the per-call delta changes from 100, the cumulative assertions fail.

import (
	"testing"

	engmetrics "github.com/anatolykoptev/go-engine/metrics"
)

// getYTDataAPIUnitsBucket returns the youtube_data_api_units_total counter
// value for the given key label (primary|fallback). Returns 0 when the
// bucket has not been incremented yet.
func getYTDataAPIUnitsBucket(keyLabel string) int64 {
	if reg == nil {
		return 0
	}
	key := MetricYouTubeDataAPIUnits + "{key=" + keyLabel + "}"
	return reg.Snapshot()[key]
}

// TestIncrYouTubeDataAPIUnits verifies that:
//   - two "primary" calls accumulate 200 units
//   - one "fallback" call accumulates 100 units
//   - the buckets are independent (primary does not pollute fallback and vice versa)
func TestIncrYouTubeDataAPIUnits(t *testing.T) {
	// Isolate from shared registry state.
	prevReg := reg
	reg = engmetrics.New()
	defer func() { reg = prevReg }()

	IncrYouTubeDataAPIUnits("primary")
	IncrYouTubeDataAPIUnits("primary")
	IncrYouTubeDataAPIUnits("fallback")

	if got := getYTDataAPIUnitsBucket("primary"); got != 200 {
		t.Errorf("youtube_data_api_units_total{key=primary} = %d, want 200 (2 calls × 100 units)", got)
	}
	if got := getYTDataAPIUnitsBucket("fallback"); got != 100 {
		t.Errorf("youtube_data_api_units_total{key=fallback} = %d, want 100 (1 call × 100 units)", got)
	}
}

// TestIncrYouTubeDataAPIUnits_IndependentBuckets verifies that the primary and
// fallback buckets do not share state: incrementing only the fallback must leave
// the primary bucket at zero.
func TestIncrYouTubeDataAPIUnits_IndependentBuckets(t *testing.T) {
	prevReg := reg
	reg = engmetrics.New()
	defer func() { reg = prevReg }()

	IncrYouTubeDataAPIUnits("fallback")

	if got := getYTDataAPIUnitsBucket("primary"); got != 0 {
		t.Errorf("primary bucket polluted by fallback increment: got %d, want 0", got)
	}
	if got := getYTDataAPIUnitsBucket("fallback"); got != 100 {
		t.Errorf("youtube_data_api_units_total{key=fallback} = %d, want 100", got)
	}
}

// TestIncrYouTubeDataAPIUnitsN verifies:
//   - IncrYouTubeDataAPIUnitsN("primary", 1) adds exactly 1 unit (videos.list cost)
//   - IncrYouTubeDataAPIUnitsN("primary", 100) adds 100 units (same as search.list)
//   - IncrYouTubeDataAPIUnits("primary") still adds 100 (backward-compat wrapper)
//   - buckets remain independent
//
// RED guarantee: if IncrYouTubeDataAPIUnitsN is removed or its unit parameter is
// ignored, the 1-unit assertion reads 0 or 100 and the test fails.
func TestIncrYouTubeDataAPIUnitsN(t *testing.T) {
	prevReg := reg
	reg = engmetrics.New()
	defer func() { reg = prevReg }()

	// videos.list costs 1 unit per call — must NOT use search.list 100-unit path.
	IncrYouTubeDataAPIUnitsN("primary", 1)
	if got := getYTDataAPIUnitsBucket("primary"); got != 1 {
		t.Errorf("IncrYouTubeDataAPIUnitsN(primary, 1): got %d units, want 1 (100x overcount bug)", got)
	}

	// search.list backward-compat: wrapper must still add 100.
	IncrYouTubeDataAPIUnits("primary")
	if got := getYTDataAPIUnitsBucket("primary"); got != 101 {
		t.Errorf("after IncrYouTubeDataAPIUnits(primary): got %d units, want 101 (1+100)", got)
	}

	// fallback bucket must remain untouched.
	if got := getYTDataAPIUnitsBucket("fallback"); got != 0 {
		t.Errorf("fallback bucket polluted: got %d, want 0", got)
	}
}
