package engine

import (
	"encoding/json"
	"testing"
)

func i64p(n int64) *int64 { return &n }

// --- T2: even-n median must average the two middle values, not the upper one ---
//
// RED mutation: in medianInt64, `return s[n/2]` (upper middle only).
func TestScoreAccount_EvenNMedianAverages(t *testing.T) {
	posts := []ShortPost{
		{ID: "a", Value: i64p(10)},
		{ID: "b", Value: i64p(20)},
		{ID: "c", Value: i64p(30)},
		{ID: "d", Value: i64p(40)},
	}
	_, median, _ := ScoreAccount(posts)
	if median == nil {
		t.Fatal("median is nil, want 25")
	}
	// True median of [10,20,30,40] is (20+30)/2 = 25. The mutant `s[n/2]`
	// (index 2 of the sorted slice) returns 30.
	if *median != 25 {
		t.Errorf("median: got %v, want 25", *median)
	}
}

// --- T3: label band edges are >= (inclusive), not > ---
//
// RED mutation: `>=` -> `>` in the label switch inside liftLabel.
func TestLiftLabel_BandEdges(t *testing.T) {
	cases := []struct {
		lift float64
		want string
	}{
		{1.49, ""},
		{1.5, LabelMild},
		{1.99, LabelMild},
		{2.0, LabelStrong},
		{4.99, LabelStrong},
		{5.0, LabelHuge},
		{10.0, LabelHuge},
	}
	for _, tc := range cases {
		if got := liftLabel(tc.lift); got != tc.want {
			t.Errorf("liftLabel(%v): got %q, want %q", tc.lift, got, tc.want)
		}
	}
}

// --- T4: baselines must never mix across accounts ---
//
// This is a ScoreAccount-level falsification of the invariant the tool
// handler must uphold: each account's posts are scored against ONLY that
// account's own slice. Calling ScoreAccount twice with disjoint slices (the
// handler's actual behaviour) must yield two independent medians even though
// one account's values dwarf the other's. A mutant that accumulates posts
// into one shared slice before scoring (in the handler, not here) would make
// both accounts share the same inflated median — this test pins the
// per-call contract ScoreAccount promises so that a fix at the call site is
// verifiable.
func TestScoreAccount_PerAccountBaselineIndependence(t *testing.T) {
	bigAccount := []ShortPost{
		{ID: "a1", Value: i64p(900_000)},
		{ID: "a2", Value: i64p(1_000_000)},
		{ID: "a3", Value: i64p(1_100_000)},
	}
	smallAccount := []ShortPost{
		{ID: "b1", Value: i64p(900)},
		{ID: "b2", Value: i64p(1_000)},
		{ID: "b3", Value: i64p(1_100)},
	}

	_, bigMedian, _ := ScoreAccount(bigAccount)
	_, smallMedian, _ := ScoreAccount(smallAccount)

	if bigMedian == nil || smallMedian == nil {
		t.Fatalf("medians must not be nil: big=%v small=%v", bigMedian, smallMedian)
	}
	if *bigMedian != 1_000_000 {
		t.Errorf("big account median: got %v, want 1000000 (contaminated by small account?)", *bigMedian)
	}
	if *smallMedian != 1_000 {
		t.Errorf("small account median: got %v, want 1000 (contaminated by big account?)", *smallMedian)
	}
}

// --- T5: median 0 must not produce +Inf lift, which breaks json.Marshal ---
//
// RED mutation: remove the `m != 0` guard before computing lift.
func TestScoreAccount_ZeroMedianYieldsNilLiftNotInf(t *testing.T) {
	posts := []ShortPost{
		{ID: "a", Value: i64p(0)},
		{ID: "b", Value: i64p(0)},
		{ID: "c", Value: i64p(5)}, // odd-n median = 0
	}
	n, median, scored := ScoreAccount(posts)
	if n != 3 {
		t.Fatalf("n: got %d, want 3", n)
	}
	if median == nil || *median != 0 {
		t.Fatalf("median: got %v, want 0", median)
	}
	for _, sp := range scored {
		if sp.Lift != nil {
			t.Errorf("post %s: Lift = %v, want nil when median is 0 (would be +Inf)", sp.Post.ID, *sp.Lift)
		}
	}
	// The real falsification: json.Marshal must succeed. +Inf/-Inf fail to
	// marshal ("json: unsupported value: +Inf"), which would silently kill
	// the whole tool response for every account in the same call.
	if _, err := json.Marshal(scored); err != nil {
		t.Fatalf("json.Marshal(scored) failed (Inf lift?): %v", err)
	}
}

// --- median must not truncate to an integer ---
//
// RED mutation: medianFloat64's even-length branch reverts to integer
// division, e.g. `return float64((s[mid-1] + s[mid]) / 2)` (division before
// the float64 cast) instead of `float64(s[mid-1]+s[mid]) / 2`.
func TestScoreAccount_MedianIsNotTruncatedToInteger(t *testing.T) {
	// Sorted: [10, 20, 31, 40]. True median = (20+31)/2 = 25.5.
	// Integer division would silently give 25.
	posts := []ShortPost{
		{ID: "a", Value: i64p(10)},
		{ID: "b", Value: i64p(40)},
		{ID: "c", Value: i64p(31)},
		{ID: "d", Value: i64p(20)},
	}
	_, median, _ := ScoreAccount(posts)
	if median == nil {
		t.Fatal("median is nil, want 25.5")
	}
	if *median != 25.5 {
		t.Errorf("median: got %v, want 25.5 (integer division would truncate to 25)", *median)
	}
}

// --- label must be classified from the UNROUNDED lift, not the rounded one ---
//
// A post with Value=299 against a median of 200 has raw lift 1.495 — below
// the 1.5 "mild" threshold. Rounding to 2dp FIRST (math.Round(149.5)/100,
// which rounds half away from zero) produces 1.50, which crosses the
// threshold if the label is classified from the rounded value instead of
// the raw one.
//
// RED mutation: classify sp.Label from the rounded lift instead of rawLift
// (i.e. swap the two lines in ScoreAccount's per-post loop).
func TestScoreAccount_LabelFromUnroundedLift(t *testing.T) {
	posts := []ShortPost{
		{ID: "baseline1", Value: i64p(200)},
		{ID: "baseline2", Value: i64p(200)},
		{ID: "x", Value: i64p(299)}, // median = 200 (odd n=3) -> raw lift = 1.495
	}
	_, median, scored := ScoreAccount(posts)
	if median == nil || *median != 200 {
		t.Fatalf("median: got %v, want 200", median)
	}
	var x ScoredPost
	for _, sp := range scored {
		if sp.Post.ID == "x" {
			x = sp
		}
	}
	if x.Lift == nil {
		t.Fatal("x.Lift is nil")
	}
	if *x.Lift != 1.5 {
		t.Errorf("x.Lift (rounded, for display): got %v, want 1.5", *x.Lift)
	}
	if x.Label != "" {
		t.Errorf("x.Label: got %q, want \"\" — raw lift 1.495 is below the 1.5 mild threshold "+
			"even though it rounds to 1.50 for display", x.Label)
	}
}
