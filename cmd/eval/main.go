// Command go-search-eval — eval harness for the research tool (issue #269).
//
// Replays a ~20-query golden set against a running go-search REST bridge
// (POST /api/tools/research), judges each returned answer+sources against
// per-query rubric points, and gates on point coverage (covered points /
// total points over judged cases) against the ratchet in baseline.json.
// Exit 0 = PASS, 1 = FAIL (coverage below baseline - tolerance),
// 3 = INCONCLUSIVE (judge error rate above 20%), 2 = usage/config error.
// See docs/eval.md.
//
// The golden set is deliberately timeless — volatile "latest X" queries
// rot between releases and would flag regressions that are just the web
// moving on.
//
// Usage:
//
//	go-search-eval --target-url http://127.0.0.1:8890 \
//	               --golden cmd/eval/golden.jsonl \
//	               --output /tmp/eval-report.json
//
// Judge backend: --judge jeff (default) scores each rubric point as a noul
// probability via JEFF_URL — no LLM dependency. --judge llm uses
// LLM_API_BASE/LLM_API_KEY/LLM_MODEL (same vars the server itself uses).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	enginellm "github.com/anatolykoptev/go-engine/llm"
)

// goldenCase is one eval query.
type goldenCase struct {
	ID         string   `json:"id"`
	Query      string   `json:"query"`
	Expect     []string `json:"expect"`                // rubric points the answer must cover
	MinSources int      `json:"min_sources,omitempty"` // default 2
	Depth      string   `json:"depth,omitempty"`       // optional research depth override
}

const (
	defaultTimeout       = 120 * time.Second
	errNoteLen           = 120
	reportFileMode       = 0o600
	defaultJeffModel     = "gliformer-large-v1"
	defaultJeffThreshold = 0.7
	defaultMinSources    = 2
)

func main() {
	var (
		targetURL = flag.String("target-url", envOr("GOSEARCH_URL", "http://127.0.0.1:8890"), "go-search base URL (REST bridge lives at /api/tools)")
		golden    = flag.String("golden", "cmd/eval/golden.jsonl", "golden eval set (JSONL)")
		baseline  = flag.String("baseline", "cmd/eval/baseline.json", "ratchet baseline (point_coverage + tolerance)")
		output    = flag.String("output", "", "write JSON report here (empty: stdout summary only)")
		allowAny  = flag.Bool("allow-any-target", false, "local use only: allow a --target-url outside http://10.x.x.x:PORT (the bearer token is sent there)")
		depth     = flag.String("depth", envOr("EVAL_DEPTH", ""), "research depth for every case; a case's own depth field overrides it (empty: tool default; default from $EVAL_DEPTH)")
		timeout   = flag.Duration("timeout", defaultTimeout, "per-query tool-call timeout")
		limit     = flag.Int("limit", 0, "run only the first N golden cases (0 = all)")
		judgeImpl = flag.String("judge", "jeff", "coverage judge backend: jeff | llm")
		jeffCover = flag.Float64("jeff-covered", defaultJeffThreshold, "jeff noul probability that counts a rubric point as covered")
	)
	flag.Parse()

	if err := checkTarget(*targetURL, *allowAny); err != nil {
		fatalf("%v", err)
	}
	if err := checkDepth(*depth); err != nil {
		fatalf("%v", err)
	}
	base, err := loadBaseline(*baseline)
	if err != nil {
		fatalf("load baseline: %v", err)
	}
	cases, err := loadGolden(*golden)
	if err != nil {
		fatalf("load golden: %v", err)
	}
	if *limit > 0 && *limit < len(cases) {
		cases = cases[:*limit]
	}

	judge := buildJudge(*judgeImpl, *jeffCover)

	rep := report{
		GeneratedAt: time.Now().UTC(),
		TargetURL:   *targetURL,
		JudgeModel:  judge.name(),
	}
	cfg := runConfig{timeout: *timeout, depth: *depth, retry: defaultRetryPolicy()}
	for _, gc := range cases {
		res := runCase(context.Background(), *targetURL, gc, judge, cfg)
		rep.Cases = append(rep.Cases, res)
		printCase(gc, res)
	}
	finishReport(&rep, base, *output)
	os.Exit(exitCode(rep.Gate))
}

// printCase emits the one-line per-case status row.
func printCase(gc goldenCase, res caseResult) {
	errNote := ""
	if res.FetchError != "" {
		errNote = " fetch_err=" + trunc(res.FetchError, errNoteLen)
	}
	if res.JudgeError != "" {
		errNote = " judge_err=" + trunc(res.JudgeError, errNoteLen)
	}
	fmt.Printf("%-28s %-12s sources=%d covered=%d/%d attempts=%d%s\n",
		gc.ID, res.Status, res.Sources, len(res.Covered), len(gc.Expect), res.Attempts, errNote)
	if res.Status == statusJudged && len(res.Missing) > 0 {
		fmt.Printf("%-28s missing=%q\n", "", res.Missing)
	}
}

// finishReport computes the aggregate and the gate, writes the JSON report
// (when --output is set) and prints the summary.
func finishReport(rep *report, base *baselineFile, output string) {
	summarize(rep)
	rep.Gate, rep.Reason = decideGate(rep, base)

	// Stable order for diffing reports across runs.
	sort.Slice(rep.Cases, func(i, j int) bool { return rep.Cases[i].ID < rep.Cases[j].ID })

	if output != "" {
		data, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			fatalf("marshal report: %v", err)
		}
		if err := os.WriteFile(output, data, reportFileMode); err != nil {
			fatalf("write report: %v", err)
		}
		fmt.Printf("report written to %s\n", output)
	}

	fmt.Printf("\npoint coverage %d/%d = %.3f (baseline %.3f, tolerance %.3f, floor %.3f)\n",
		rep.CoveredPoints, rep.TotalPoints, rep.PointCoverage, rep.Baseline, rep.Tolerance, rep.Floor)
	fmt.Printf("judge errors %d of %d judged-or-errored cases (rate %.0f%%, max %.0f%%); fetch errors %d\n",
		rep.JudgeErrors, rep.Judged+rep.JudgeErrors, rep.JudgeErrorRate*100, maxJudgeErrorRate*100, rep.FetchErrors)
	fmt.Printf("info only: %d/%d cases covered all points with enough sources (not gated)\n", rep.AllPointsCases, rep.Total)
	if rep.Gate == gateInconclusive {
		fmt.Printf("gate INCONCLUSIVE (not a quality failure): %s\n", rep.Reason)
		return
	}
	fmt.Printf("gate %s: %s\n", rep.Gate, rep.Reason)
}

// buildJudge picks the coverage-judge backend. jeff needs JEFF_URL (its
// deployment's own scorer); llm needs the OpenAI-compatible env trio.
func buildJudge(impl string, jeffCover float64) caseJudger {
	switch impl {
	case "jeff":
		url := os.Getenv("JEFF_URL")
		if url == "" {
			fatalf("--judge jeff needs JEFF_URL set (JEFF_API_KEY/JEFF_MODEL optional)")
		}
		model := envOr("JEFF_MODEL", defaultJeffModel)
		return newJeffJudge(url, os.Getenv("JEFF_API_KEY"), model, jeffCover)
	case "llm":
		apiBase := os.Getenv("LLM_API_BASE")
		model := os.Getenv("LLM_MODEL")
		if apiBase == "" || model == "" {
			fatalf("--judge llm needs LLM_API_BASE and LLM_MODEL set (LLM_API_KEY optional for keyless proxies)")
		}
		return &llmJudge{
			client: enginellm.New(
				enginellm.WithAPIBase(apiBase),
				enginellm.WithAPIKey(os.Getenv("LLM_API_KEY")),
				enginellm.WithModel(model),
			),
			model: model,
		}
	default:
		fatalf("unknown --judge %q (want jeff|llm)", impl)
		return nil
	}
}

// runConfig carries the per-run knobs runCase needs.
type runConfig struct {
	timeout time.Duration
	depth   string // run-wide default; goldenCase.Depth overrides
	retry   retryPolicy
}

// effectiveDepth: the case's own depth wins over the run-wide default.
func effectiveDepth(gc goldenCase, runDepth string) string {
	if gc.Depth != "" {
		return gc.Depth
	}
	return runDepth
}

// runCase executes one golden case: research call then coverage judgment.
func runCase(ctx context.Context, targetURL string, gc goldenCase, judge caseJudger, cfg runConfig) caseResult {
	res := caseResult{ID: gc.ID, Query: gc.Query, PointsTotal: len(gc.Expect), Covered: []string{}, Missing: []string{}, SourceURLs: []string{}}
	minSrc := gc.MinSources
	if minSrc == 0 {
		minSrc = defaultMinSources
	}

	start := time.Now()
	out, err := callResearch(ctx, targetURL, gc.Query, effectiveDepth(gc, cfg.depth), cfg.timeout)
	res.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		// Prod failed to answer: a quality failure, every point uncovered.
		res.Status = statusFetchError
		res.FetchError = err.Error()
		res.Missing = append(res.Missing, gc.Expect...)
		for _, e := range gc.Expect {
			res.Points = append(res.Points, pointVerdict{Point: e})
		}
		return res
	}
	res.Sources = len(out.Sources)
	for _, s := range out.Sources {
		res.SourceURLs = append(res.SourceURLs, s.URL)
	}
	res.Answer = truncUTF8(out.Answer, reportAnswerBytes)

	oc := judgeWithRetry(ctx, judge, gc, out, cfg.retry)
	res.Attempts, res.JudgeRaw = oc.attempts, oc.raw
	if oc.verdict == nil {
		res.Status = statusJudgeError
		res.JudgeError = oc.err.Error()
		return res
	}
	res.Status = statusJudged
	res.Covered, res.Missing = oc.verdict.Covered, oc.verdict.Missing
	if res.Covered == nil {
		res.Covered = []string{}
	}
	if res.Missing == nil {
		res.Missing = []string{}
	}
	missing := make(map[string]bool, len(res.Missing))
	for _, p := range res.Missing {
		missing[p] = true
	}
	for _, e := range gc.Expect {
		res.Points = append(res.Points, pointVerdict{Point: e, Covered: !missing[e]})
	}
	res.AllPoints = len(res.Missing) == 0 && res.Sources >= minSrc
	return res
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "go-search-eval: "+format+"\n", args...)
	os.Exit(2)
}
