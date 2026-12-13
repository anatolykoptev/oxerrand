package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"time"
	"unicode/utf8"
)

// Case statuses.
const (
	statusJudged     = "JUDGED"
	statusJudgeError = "JUDGE_ERROR"
	statusFetchError = "FETCH_ERROR"
)

// Gate outcomes.
const (
	gatePass         = "PASS"
	gateFail         = "FAIL"
	gateInconclusive = "INCONCLUSIVE"

	exitFail         = 1
	exitUsage        = 2
	exitInconclusive = 3

	// maxJudgeErrorRate: above this share of judge errors the run says
	// nothing about quality and is INCONCLUSIVE.
	maxJudgeErrorRate = 0.2

	reportAnswerBytes = 4096
)

// pointVerdict is one rubric point's verdict, in golden-set order.
type pointVerdict struct {
	Point   string `json:"point"`
	Covered bool   `json:"covered"`
}

// caseResult is the per-query record.
type caseResult struct {
	ID          string         `json:"id"`
	Query       string         `json:"query"`
	Status      string         `json:"status"`
	AllPoints   bool           `json:"all_points"` // informational: every point covered and min sources met
	Covered     []string       `json:"covered"`
	Missing     []string       `json:"missing"`
	Points      []pointVerdict `json:"points"`
	PointsTotal int            `json:"points_total"` // len(expect); the coverage denominator unit
	Sources     int            `json:"sources"`
	SourceURLs  []string       `json:"source_urls"`
	Answer      string         `json:"answer"`
	JudgeRaw    string         `json:"judge_raw,omitempty"` // raw output of the last judge attempt
	Attempts    int            `json:"judge_attempts"`
	JudgeError  string         `json:"judge_error,omitempty"`
	FetchError  string         `json:"fetch_error,omitempty"`
	DurationMS  int64          `json:"duration_ms"`
}

// report is the JSON artifact written to --output.
type report struct {
	GeneratedAt    time.Time    `json:"generated_at"`
	TargetURL      string       `json:"target_url"`
	JudgeModel     string       `json:"judge_model"`
	Total          int          `json:"total"`
	Judged         int          `json:"judged"`
	JudgeErrors    int          `json:"judge_errors"`
	FetchErrors    int          `json:"fetch_errors"`
	JudgeErrorRate float64      `json:"judge_error_rate"`
	CoveredPoints  int          `json:"covered_points"`
	TotalPoints    int          `json:"total_points"`
	PointCoverage  float64      `json:"point_coverage"`
	Baseline       float64      `json:"baseline"`
	Tolerance      float64      `json:"tolerance"`
	Floor          float64      `json:"floor"`
	AllPointsCases int          `json:"all_points_cases"` // informational only, not gated
	Gate           string       `json:"gate"`
	Reason         string       `json:"reason"`
	Cases          []caseResult `json:"cases"`
}

// baselineFile is cmd/eval/baseline.json: the ratchet.
type baselineFile struct {
	PointCoverage float64 `json:"point_coverage"`
	Tolerance     float64 `json:"tolerance"`
	MeasuredAt    string  `json:"measured_at"`
	SourceRuns    int     `json:"source_runs"`
	Note          string  `json:"note"`
}

func loadBaseline(path string) (*baselineFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var b baselineFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if b.PointCoverage <= 0 || b.PointCoverage > 1 {
		return nil, fmt.Errorf("%s: point_coverage %v out of (0,1]", path, b.PointCoverage)
	}
	if b.Tolerance < 0 || b.Tolerance >= b.PointCoverage {
		return nil, fmt.Errorf("%s: tolerance %v must be in [0, point_coverage)", path, b.Tolerance)
	}
	return &b, nil
}

// summarize fills the aggregate fields from rep.Cases. Only cases that
// produced a verdict (JUDGED) or that prod failed to answer (FETCH_ERROR:
// every point uncovered) count toward point coverage; JUDGE_ERROR cases are
// excluded from the denominator because they measure the judge, not prod.
func summarize(rep *report) {
	rep.Total = len(rep.Cases)
	rep.Judged, rep.JudgeErrors, rep.FetchErrors = 0, 0, 0
	rep.CoveredPoints, rep.TotalPoints, rep.AllPointsCases = 0, 0, 0
	for _, c := range rep.Cases {
		switch c.Status {
		case statusJudgeError:
			rep.JudgeErrors++
			continue
		case statusFetchError:
			rep.FetchErrors++
		case statusJudged:
			rep.Judged++
		}
		rep.TotalPoints += c.PointsTotal
		for _, p := range c.Points {
			if p.Covered {
				rep.CoveredPoints++
			}
		}
		if c.AllPoints {
			rep.AllPointsCases++
		}
	}
	rep.JudgeErrorRate = 0
	if reached := rep.Judged + rep.JudgeErrors; reached > 0 {
		rep.JudgeErrorRate = float64(rep.JudgeErrors) / float64(reached)
	}
	rep.PointCoverage = 0
	if rep.TotalPoints > 0 {
		rep.PointCoverage = float64(rep.CoveredPoints) / float64(rep.TotalPoints)
	}
}

// coverageBelowFloor is the ratchet comparison: the gate fails when coverage
// is strictly below baseline - tolerance.
func coverageBelowFloor(coverage, baseline, tolerance float64) bool {
	return coverage < baseline-tolerance
}

// decideGate turns a summarized report into PASS | FAIL | INCONCLUSIVE.
// INCONCLUSIVE (too many judge errors, or nothing measurable) is never a
// pass and is reported distinctly from a quality failure.
func decideGate(rep *report, b *baselineFile) (gate, reason string) {
	rep.Baseline, rep.Tolerance, rep.Floor = b.PointCoverage, b.Tolerance, b.PointCoverage-b.Tolerance
	switch {
	case rep.JudgeErrorRate > maxJudgeErrorRate:
		return gateInconclusive, fmt.Sprintf("judge_error_rate %.0f%% exceeds %.0f%%: the judge, not the engine, failed; no quality verdict",
			rep.JudgeErrorRate*100, maxJudgeErrorRate*100)
	case rep.TotalPoints == 0:
		return gateInconclusive, "no case produced a measurable verdict"
	case coverageBelowFloor(rep.PointCoverage, b.PointCoverage, b.Tolerance):
		return gateFail, fmt.Sprintf("point_coverage %.3f below floor %.3f (baseline %.3f - tolerance %.3f)",
			rep.PointCoverage, rep.Floor, b.PointCoverage, b.Tolerance)
	}
	return gatePass, fmt.Sprintf("point_coverage %.3f >= floor %.3f (baseline %.3f - tolerance %.3f)",
		rep.PointCoverage, rep.Floor, b.PointCoverage, b.Tolerance)
}

// exitCode maps a gate outcome to the process exit status.
func exitCode(gate string) int {
	switch gate {
	case gatePass:
		return 0
	case gateInconclusive:
		return exitInconclusive
	default:
		return exitFail
	}
}

// truncUTF8 cuts s to at most n bytes without splitting a rune.
func truncUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
