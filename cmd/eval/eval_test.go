package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	enginellm "github.com/anatolykoptev/go-engine/llm"
)

var testExpect = []string{
	"requests are split into frames with stream identifiers",
	"multiple streams share one TCP connection concurrently",
	"header compression via HPACK reduces overhead",
}

func testCase() goldenCase {
	return goldenCase{ID: "c1", Query: "q", Expect: testExpect}
}

func verdictJSON(covered, missing []string) string {
	b, _ := json.Marshal(judgeVerdict{Covered: covered, Missing: missing})
	return string(b)
}

// researchServer serves a fixed research answer on the REST bridge shape.
func researchServer(t *testing.T, answer string, nSources int) *httptest.Server {
	t.Helper()
	srcs := make([]map[string]any, nSources)
	for i := range srcs {
		srcs[i] = map[string]any{"index": i + 1, "title": "t", "url": "https://example.com/" + string(rune('a'+i))}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content":    []any{},
			"structured": map[string]any{"answer": answer, "sources": srcs},
			"is_error":   false,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// fakeJudgeServer is an OpenAI-compatible chat endpoint that answers call n
// with contents[min(n, len-1)] as the assistant message. It returns the
// server and a call counter.
func fakeJudgeServer(t *testing.T, contents ...string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := int(calls.Add(1)) - 1
		if n >= len(contents) {
			n = len(contents) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": contents[n]},
			}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func newTestJudge(srv *httptest.Server) *llmJudge {
	return &llmJudge{
		client: enginellm.New(
			enginellm.WithAPIBase(srv.URL+"/v1"),
			enginellm.WithAPIKey("k"),
			enginellm.WithModel("fake"),
		),
		model: "fake",
	}
}

func testCfg() runConfig {
	return runConfig{timeout: 5 * time.Second, retry: retryPolicy{attempts: judgeAttempts, backoff: 0}}
}

// Fail-closed: an empty or partial verdict must never validate.
func TestCanonicalizeVerdict_FailClosed(t *testing.T) {
	cases := []struct {
		name    string
		v       judgeVerdict
		wantErr bool
	}{
		{"empty object", judgeVerdict{}, true},
		{"drops a point", judgeVerdict{Covered: testExpect[:2]}, true},
		{"invented point", judgeVerdict{Covered: append(append([]string{}, testExpect...), "something else")}, true},
		{"point in both lists", judgeVerdict{Covered: testExpect, Missing: testExpect[:1]}, true},
		{"point listed twice", judgeVerdict{Covered: []string{testExpect[0], testExpect[0]}, Missing: testExpect[1:]}, true},
		{"all covered", judgeVerdict{Covered: testExpect}, false},
		{"split", judgeVerdict{Covered: testExpect[:1], Missing: testExpect[1:]}, false},
		{"echo with numbering and case", judgeVerdict{
			Covered: []string{"1. Requests are split into frames  with stream identifiers"},
			Missing: []string{"2) " + strings.ToUpper(testExpect[1]), "3. " + testExpect[2]},
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := canonicalizeVerdict(testExpect, &c.v)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v (verdict %+v)", err, c.wantErr, got)
			}
			if err == nil && len(got.Covered)+len(got.Missing) != len(testExpect) {
				t.Fatalf("canonical verdict does not name every point: %+v", got)
			}
		})
	}
}

func TestCanonicalizeVerdict_UsesGoldenWording(t *testing.T) {
	got, err := canonicalizeVerdict(testExpect, &judgeVerdict{
		Covered: []string{"1. HEADER COMPRESSION via hpack reduces overhead"},
		Missing: []string{testExpect[0], testExpect[1]},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Covered) != 1 || got.Covered[0] != testExpect[2] {
		t.Fatalf("covered = %q, want golden wording %q", got.Covered, testExpect[2])
	}
}

// End to end: a judge that only ever answers {} must yield JUDGE_ERROR and
// never AllPoints/PASS.
func TestRunCase_EmptyVerdictIsJudgeError(t *testing.T) {
	rs := researchServer(t, "answer", 3)
	js, calls := fakeJudgeServer(t, `{}`)
	res := runCase(context.Background(), rs.URL, testCase(), newTestJudge(js), testCfg())
	if res.Status != statusJudgeError {
		t.Fatalf("status = %s, want %s (an empty verdict must not be judged)", res.Status, statusJudgeError)
	}
	if res.AllPoints {
		t.Fatal("AllPoints = true for an empty verdict: fail-open pass rule")
	}
	if res.Attempts != judgeAttempts || int(calls.Load()) != judgeAttempts {
		t.Fatalf("attempts = %d, judge calls = %d, want %d", res.Attempts, calls.Load(), judgeAttempts)
	}
}

func TestRunCase_PartialVerdictIsJudgeError(t *testing.T) {
	rs := researchServer(t, "answer", 3)
	js, _ := fakeJudgeServer(t, verdictJSON(testExpect[:2], nil))
	res := runCase(context.Background(), rs.URL, testCase(), newTestJudge(js), testCfg())
	if res.Status != statusJudgeError || res.AllPoints {
		t.Fatalf("status = %s allPoints = %v, want JUDGE_ERROR/false for a verdict dropping a point", res.Status, res.AllPoints)
	}
}

// Retry: invalid, invalid, valid => a judged case after 3 attempts.
func TestRunCase_RetriesInvalidVerdictThenSucceeds(t *testing.T) {
	rs := researchServer(t, "the answer", 3)
	js, calls := fakeJudgeServer(t,
		`{}`,
		verdictJSON(testExpect[:1], nil),
		"```json\n"+verdictJSON(testExpect[:2], testExpect[2:])+"\n```",
	)
	res := runCase(context.Background(), rs.URL, testCase(), newTestJudge(js), testCfg())
	if res.Status != statusJudged {
		t.Fatalf("status = %s (err %q), want %s after two bad verdicts then a good one", res.Status, res.JudgeError, statusJudged)
	}
	if res.Attempts != 3 || calls.Load() != 3 {
		t.Fatalf("attempts = %d, calls = %d, want 3", res.Attempts, calls.Load())
	}
	if len(res.Covered) != 2 || len(res.Missing) != 1 || res.AllPoints {
		t.Fatalf("covered %d missing %d allPoints %v", len(res.Covered), len(res.Missing), res.AllPoints)
	}
}

// Report artifact fields.
func TestRunCase_ArtifactFields(t *testing.T) {
	long := strings.Repeat("é", 3000) // 6000 bytes
	rs := researchServer(t, long, 3)
	good := verdictJSON(testExpect[:2], testExpect[2:])
	js, _ := fakeJudgeServer(t, good)
	res := runCase(context.Background(), rs.URL, testCase(), newTestJudge(js), testCfg())
	if res.Query != "q" || res.Attempts != 1 || res.JudgeRaw != good {
		t.Fatalf("query %q attempts %d raw %q", res.Query, res.Attempts, res.JudgeRaw)
	}
	if len(res.Answer) > reportAnswerBytes || len(res.Answer) < reportAnswerBytes-1 {
		t.Fatalf("answer len = %d, want <= %d (rune-safe cut)", len(res.Answer), reportAnswerBytes)
	}
	if len(res.SourceURLs) != 3 || res.SourceURLs[0] != "https://example.com/a" {
		t.Fatalf("source urls = %v", res.SourceURLs)
	}
	if len(res.Points) != 3 || !res.Points[0].Covered || res.Points[2].Covered || res.Points[2].Point != testExpect[2] {
		t.Fatalf("points = %+v", res.Points)
	}
}

type errJudge struct{ calls int }

func (e *errJudge) judgeCase(context.Context, goldenCase, *researchOutput, string) (*judgeVerdict, string, error) {
	e.calls++
	return nil, "", errors.New("context deadline exceeded")
}
func (e *errJudge) name() string { return "err" }

func TestJudgeWithRetry_GivesUpAfterAttempts(t *testing.T) {
	j := &errJudge{}
	oc := judgeWithRetry(context.Background(), j, testCase(), &researchOutput{}, retryPolicy{attempts: judgeAttempts})
	if oc.verdict != nil || oc.err == nil || oc.attempts != judgeAttempts || j.calls != judgeAttempts {
		t.Fatalf("outcome %+v calls %d", oc, j.calls)
	}
}

func judgedCase(id string, covered, total int) caseResult {
	pts := make([]pointVerdict, total)
	for i := range pts {
		pts[i] = pointVerdict{Point: "p", Covered: i < covered}
	}
	return caseResult{ID: id, Status: statusJudged, Points: pts, PointsTotal: total}
}

func judgeErrCase(id string) caseResult {
	return caseResult{ID: id, Status: statusJudgeError, PointsTotal: 3}
}

// JUDGE_ERROR cases measure the judge, not prod: they stay out of the
// denominator.
func TestSummarize_ExcludesJudgeErrorsFromDenominator(t *testing.T) {
	rep := &report{Cases: []caseResult{judgedCase("a", 3, 3), judgedCase("b", 1, 3), judgeErrCase("c"), judgeErrCase("d")}}
	summarize(rep)
	if rep.TotalPoints != 6 || rep.CoveredPoints != 4 {
		t.Fatalf("covered/total = %d/%d, want 4/6 (judge errors excluded)", rep.CoveredPoints, rep.TotalPoints)
	}
	if rep.JudgeErrors != 2 || rep.JudgeErrorRate != 0.5 {
		t.Fatalf("judge errors %d rate %v, want 2 / 0.5", rep.JudgeErrors, rep.JudgeErrorRate)
	}
	if rep.AllPointsCases != 0 {
		t.Fatalf("all-points cases = %d (AllPoints unset), want 0", rep.AllPointsCases)
	}
}

// A prod failure is a quality failure: its points stay in the denominator.
func TestSummarize_FetchErrorCountsAsZeroCoverage(t *testing.T) {
	rep := &report{Cases: []caseResult{judgedCase("a", 3, 3), {ID: "b", Status: statusFetchError, PointsTotal: 3}}}
	summarize(rep)
	if rep.TotalPoints != 6 || rep.CoveredPoints != 3 {
		t.Fatalf("covered/total = %d/%d, want 3/6", rep.CoveredPoints, rep.TotalPoints)
	}
}

var testBase = &baselineFile{PointCoverage: 0.5, Tolerance: 0.125} // floor 0.375, exact in binary

func gateFor(covered, total int, judgeErrs int) (string, string) {
	rep := &report{}
	rep.Cases = append(rep.Cases, judgedCase("a", covered, total))
	for i := 0; i < judgeErrs; i++ {
		rep.Cases = append(rep.Cases, judgeErrCase("e"))
	}
	summarize(rep)
	return decideGate(rep, testBase)
}

func TestDecideGate(t *testing.T) {
	cases := []struct {
		name      string
		covered   int
		total     int
		judgeErrs int
		want      string
	}{
		{"at floor passes (strict <)", 3, 8, 0, gatePass},
		{"just below floor fails", 2, 8, 0, gateFail},
		{"inside tolerance band passes", 4, 10, 0, gatePass}, // 0.4: below baseline 0.5, above floor
		{"above baseline passes", 6, 8, 0, gatePass},
		{"well below fails", 0, 8, 0, gateFail},
		{"judge errors above 20% are inconclusive even at full coverage", 8, 8, 1, gateInconclusive}, // 1 of 2
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got, reason := gateFor(c.covered, c.total, c.judgeErrs); got != c.want {
				t.Fatalf("gate = %s (%s), want %s", got, reason, c.want)
			}
		})
	}
}

func TestDecideGate_JudgeErrorRateBoundary(t *testing.T) {
	rep := &report{}
	for i := 0; i < 4; i++ {
		rep.Cases = append(rep.Cases, judgedCase("j", 8, 8))
	}
	rep.Cases = append(rep.Cases, judgeErrCase("e")) // 1 of 5 = 0.2 exactly
	summarize(rep)
	if g, _ := decideGate(rep, testBase); g != gatePass {
		t.Fatalf("rate 0.2 -> %s, want PASS (limit is strictly above 0.2)", g)
	}
	rep.Cases = append(rep.Cases, judgeErrCase("e2")) // 2 of 6
	summarize(rep)
	g, reason := decideGate(rep, testBase)
	if g != gateInconclusive || !strings.Contains(reason, "judge") {
		t.Fatalf("rate 0.33 -> %s %q, want INCONCLUSIVE naming the judge", g, reason)
	}
	if exitCode(g) == exitCode(gateFail) || exitCode(g) == 0 {
		t.Fatalf("INCONCLUSIVE exit %d must be non-zero and differ from FAIL %d", exitCode(g), exitCode(gateFail))
	}
}

func TestDecideGate_NothingMeasurableIsInconclusive(t *testing.T) {
	rep := &report{Cases: []caseResult{judgeErrCase("a")}}
	summarize(rep)
	if g, _ := decideGate(rep, testBase); g != gateInconclusive {
		t.Fatalf("gate = %s, want INCONCLUSIVE", g)
	}
}

func TestEffectiveDepth(t *testing.T) {
	if got := effectiveDepth(goldenCase{Depth: "deep"}, "fast"); got != "deep" {
		t.Fatalf("case depth must override: %q", got)
	}
	if got := effectiveDepth(goldenCase{}, "fast"); got != "fast" {
		t.Fatalf("run depth must apply: %q", got)
	}
}

func TestLoadBaseline(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) string {
		p := filepath.Join(dir, "b.json")
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if _, err := loadBaseline(write(`{"point_coverage":0.5,"tolerance":0.1,"measured_at":"x","source_runs":3,"note":"n"}`)); err != nil {
		t.Fatalf("valid baseline rejected: %v", err)
	}
	for _, bad := range []string{`{}`, `{"point_coverage":0.5,"tolerance":0.6}`, `{"point_coverage":1.5,"tolerance":0}`, `{"point_coverage":0.5,"tolerance":0.1,"extra":1}`} {
		if _, err := loadBaseline(write(bad)); err == nil {
			t.Fatalf("baseline %s accepted", bad)
		}
	}
	if _, err := loadBaseline(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing baseline accepted")
	}
}

func TestCommittedBaselineIsValid(t *testing.T) {
	if _, err := loadBaseline("baseline.json"); err != nil {
		t.Fatalf("cmd/eval/baseline.json: %v", err)
	}
	if _, err := loadGolden("golden.jsonl"); err != nil {
		t.Fatalf("golden.jsonl: %v", err)
	}
}
