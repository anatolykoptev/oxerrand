package engine

import (
	"math"
	"sort"
)

// Lift band thresholds (inclusive lower bound). No pre-existing shared
// threshold-band helper exists in this repo for a 3-tier lift scale.
const (
	outlierLiftMild   = 1.5
	outlierLiftStrong = 2.0
	outlierLiftHuge   = 5.0

	outlierLiftRoundFactor = 100 // round lift to 2 decimal places
)

// Lift band labels.
const (
	LabelMild   = "mild"
	LabelStrong = "strong"
	LabelHuge   = "huge"
)

// ScoredPost pairs a ShortPost with its lift against the account's baseline
// median. Lift and Label are unset (nil / "") when the post has no Value
// (out of baseline) or the baseline median is 0.
type ScoredPost struct {
	Post ShortPost
	// Lift is rounded to 2 dp for output; RawLift is the unrounded value
	// that labels and min_lift filtering must use (1.495 must not pass 1.5).
	Lift    *float64
	RawLift *float64
	Label   string
}

// ScoreAccount computes one account's baseline (the median of Value over
// posts where Value != nil) and each post's lift + label against it.
//
// The baseline is strictly per-call: callers must never accumulate posts
// from more than one account into a single ScoreAccount call, or the
// accounts' medians will contaminate each other.
//
// median is nil when no post carries a Value (n == 0). It is a float64, not
// an integer: the median of an even-count set of integers is frequently a
// .5 value (e.g. median([10,20,31,40]) == 25.5), and integer division would
// silently truncate that to 25 — a real, if small, distortion of the
// baseline every even-n account hits.
//
// A median of exactly 0 yields Lift=nil for every post — never +Inf, which
// would fail json.Marshal and drop the whole account (and the rest of the
// call's response, if marshaled together) silently.
//
// The label is classified from the UNROUNDED lift, then the lift itself is
// rounded to 2dp only for the returned value — rounding first would let a
// borderline lift (e.g. 1.495, which rounds to 1.50) cross a band edge it
// never actually reached.
func ScoreAccount(posts []ShortPost) (n int, median *float64, scored []ScoredPost) {
	values := make([]int64, 0, len(posts))
	for _, p := range posts {
		if p.Value != nil {
			values = append(values, *p.Value)
		}
	}
	n = len(values)
	scored = make([]ScoredPost, len(posts))
	if n == 0 {
		for i, p := range posts {
			scored[i] = ScoredPost{Post: p}
		}
		return n, nil, scored
	}

	m := medianFloat64(values)
	median = &m

	for i, p := range posts {
		sp := ScoredPost{Post: p}
		if p.Value != nil && m != 0 {
			rawLift := float64(*p.Value) / m
			sp.Label = liftLabel(rawLift)
			roundedLift := math.Round(rawLift*outlierLiftRoundFactor) / outlierLiftRoundFactor
			sp.Lift = &roundedLift
			sp.RawLift = &rawLift
		}
		scored[i] = sp
	}
	return n, median, scored
}

// liftLabel classifies a lift value into mild/strong/huge, or "" below mild.
// Band edges are inclusive lower bounds: exactly 1.5 is "mild", not below it.
func liftLabel(lift float64) string {
	switch {
	case lift >= outlierLiftHuge:
		return LabelHuge
	case lift >= outlierLiftStrong:
		return LabelStrong
	case lift >= outlierLiftMild:
		return LabelMild
	default:
		return ""
	}
}

// medianFloat64 computes the median of a non-empty int64 slice as a float64,
// without mutating the caller's slice. Even-length inputs average the two
// middle elements as floats — a plain integer average would silently
// truncate a genuine .5 median (e.g. (20+31)/2 = 25.5, not 25). This repo has
// no shared median helper, so this is its own implementation.
func medianFloat64(vals []int64) float64 {
	s := append([]int64(nil), vals...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	mid := len(s) / 2
	if len(s)%2 == 1 {
		return float64(s[mid])
	}
	return float64(s[mid-1]+s[mid]) / 2
}
