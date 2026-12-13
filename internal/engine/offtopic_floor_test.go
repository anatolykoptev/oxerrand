package engine

import (
	"fmt"
	"math"
	"testing"
)

// offTopicState builds a pipelineState with one ceRanked page per score
// (URL https://pN.example), best-first, and a non-empty passages map so
// onTopicSources sees a real CE signal.
func offTopicState(t *testing.T, scores ...float32) *pipelineState {
	t.Helper()
	snapshotCfg(t)
	cfg.CEDeepFetchMin = 0.20
	cfg.CEOffTopicMin = 0.35
	s := &pipelineState{passages: map[string]string{"x": "y"}}
	for i, sc := range scores {
		r := SearxngResult{Title: fmt.Sprintf("p%d", i), URL: fmt.Sprintf("https://p%d.example", i)}
		s.ceRanked = append(s.ceRanked, ScoredResult{SearxngResult: r, CEScore: sc})
	}
	return s
}

func hasURL(rs []SearxngResult, u string) bool {
	for _, r := range rs {
		if r.URL == u {
			return true
		}
	}
	return false
}

// A page at 0.30 is dropped, one at 0.40 is kept (three better pages clear the
// floor, so the min-pages refill does not apply).
// Mutation: pipeline_state.go onTopicSources `soft := cfg.CEOffTopicMin` —
// use cfg.CEDeepFetchMin instead (the old 0.20 floor).
func TestOnTopicSources_SoftFloor(t *testing.T) {
	s := offTopicState(t, 0.9, 0.8, 0.7, 0.40, 0.30)
	got := s.onTopicSources()
	if !hasURL(got, "https://p3.example") {
		t.Errorf("page at 0.40 must be kept: %+v", got)
	}
	if hasURL(got, "https://p4.example") {
		t.Errorf("page at 0.30 must be dropped: %+v", got)
	}
}

// All pages below the soft floor: the top 3 by score survive (those above the
// hard floor), the rest go. Input is deliberately not sorted.
// Mutation: pipeline_state.go onTopicSources — delete the refill loop
// (`for _, r := range ranked { if len(keptSet) >= extractiveMinPages ...`).
func TestOnTopicSources_MinPagesRefill(t *testing.T) {
	s := offTopicState(t, 0.25, 0.30, 0.22, 0.33, 0.28)
	got := s.onTopicSources()
	if len(got) != extractiveMinPages {
		t.Fatalf("want %d pages, got %d: %+v", extractiveMinPages, len(got), got)
	}
	for _, want := range []string{"https://p3.example", "https://p1.example", "https://p4.example"} {
		if !hasURL(got, want) {
			t.Errorf("top-by-score page %s missing: %+v", want, got)
		}
	}
}

// The refill never re-admits a page below the hard floor.
// Mutation: pipeline_state.go onTopicSources refill — drop the
// `if r.CEScore >= hard` guard.
func TestOnTopicSources_RefillRespectsHardFloor(t *testing.T) {
	s := offTopicState(t, 0.9, 0.05, 0.03)
	got := s.onTopicSources()
	if len(got) != 1 || !hasURL(got, "https://p0.example") {
		t.Fatalf("pages below the hard floor must stay dropped: %+v", got)
	}
}

// The best page survives even when it is under the hard floor.
// Mutation: pipeline_state.go onTopicSources — delete the `len(keptSet) == 0` fallback.
func TestOnTopicSources_BestPageAlwaysKept(t *testing.T) {
	s := offTopicState(t, 0.10, 0.05)
	got := s.onTopicSources()
	if len(got) != 1 || !hasURL(got, "https://p0.example") {
		t.Fatalf("best page must survive: %+v", got)
	}
}

func TestOnTopicSources_NoCESignalNoop(t *testing.T) {
	s := offTopicState(t, 0.01, 0.02)
	s.passages = nil
	s.top = []SearxngResult{{URL: "https://t.example"}}
	if got := s.onTopicSources(); len(got) != 1 || got[0].URL != "https://t.example" {
		t.Fatalf("no CE signal must return s.top unchanged: %+v", got)
	}
}

// A NaN CE score ranks last: with nobody clearing the hard floor, the best
// finite page survives, not the NaN one; and a NaN page is dropped even when
// a better page and a mid page clear the floor.
// Mutation: pipeline_state.go onTopicSources, rank by raw CEScore again (drop the NaN -> -Inf mapping) -> the first case keeps the NaN page.
func TestOnTopicSources_NaNRanksLast(t *testing.T) {
	s := offTopicState(t, float32(math.NaN()), 0.15, 0.05)
	cfg.CEDeepFetchMin = 0.20
	cfg.CEOffTopicMin = 0.20
	got := s.onTopicSources()
	if len(got) != 1 || !hasURL(got, "https://p1.example") {
		t.Fatalf("NaN page must not be kept; 0.15 page must survive: %+v", got)
	}

	s2 := offTopicState(t, 0.9, float32(math.NaN()), 0.3)
	cfg.CEDeepFetchMin = 0.20
	cfg.CEOffTopicMin = 0.20
	got2 := s2.onTopicSources()
	if hasURL(got2, "https://p1.example") {
		t.Errorf("NaN page must be dropped: %+v", got2)
	}
	if !hasURL(got2, "https://p0.example") || !hasURL(got2, "https://p2.example") {
		t.Errorf("0.9 and 0.3 pages must be kept: %+v", got2)
	}
}
