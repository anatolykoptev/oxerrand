package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	enginellm "github.com/anatolykoptev/go-engine/llm"
)

const (
	// judgeTimeout bounds one judge call (not the retries); 60s timed out on
	// ~6% of calls against the GLM backend.
	judgeTimeout   = 120 * time.Second
	maxAnswerChars = 24000
	scannerInitBuf = 64 * 1024
	scannerMaxBuf  = 256 * 1024
)

// judgeVerdict is the judge's structured verdict for one case.
type judgeVerdict struct {
	Covered []string `json:"covered"`
	Missing []string `json:"missing"`
}

const judgeSystem = `You are an evaluation judge for a web-research engine.

You are given: a user QUERY, a list of EXPECTED information points the answer
should convey, and the engine's ANSWER (which may be a synthesized report or a
deterministic extractive bundle of source excerpts — judge the content, not
the form).

For each expected point decide whether the answer conveys it substantively —
the wording need not match, but the fact must be present and correct. Be
strict about wrong facts but lenient about wording and partial depth.

Respond with ONLY a JSON object:
{"covered": [<expected points that ARE conveyed>], "missing": [<points that are NOT conveyed or are wrong>]}

Echo each point verbatim from the expected list. Do not add commentary.`

// caseJudger abstracts the coverage judge: LLM (LLM proxy) or jeff
// (noul probabilities per rubric point).
type caseJudger interface {
	judgeCase(ctx context.Context, gc goldenCase, out *researchOutput, feedback string) (v *judgeVerdict, raw string, err error)
	name() string
}

// llmJudge wraps the go-engine llm client.
type llmJudge struct {
	client *enginellm.Client
	model  string
}

func (l *llmJudge) name() string { return l.model }

// judgeCase asks the LLM judge which expected rubric points the answer
// conveys. One call per case — cheap enough at ~20 cases.
func (l *llmJudge) judgeCase(ctx context.Context, gc goldenCase, out *researchOutput, feedback string) (*judgeVerdict, string, error) {
	ctx, cancel := context.WithTimeout(ctx, judgeTimeout)
	defer cancel()

	var sb strings.Builder
	fmt.Fprintf(&sb, "QUERY: %s\n\nEXPECTED POINTS:\n", gc.Query)
	for i, e := range gc.Expect {
		fmt.Fprintf(&sb, "%d. %s\n", i+1, e)
	}
	answer := out.Answer
	if len(out.Facts) > 0 {
		var fb strings.Builder
		for _, f := range out.Facts {
			fmt.Fprintf(&fb, "\n- %s", f.Point)
		}
		answer += "\n\nKey facts:" + fb.String()
	}
	if len(answer) > maxAnswerChars {
		answer = answer[:maxAnswerChars] + "\n…[truncated]"
	}
	fmt.Fprintf(&sb, "\nANSWER:\n%s\n", answer)
	if feedback != "" {
		fmt.Fprintf(&sb, "\nCORRECTION:\n%s\n", feedback)
	}

	raw, err := l.client.CompleteWithSystem(ctx, judgeSystem, sb.String())
	if err != nil {
		return nil, "", fmt.Errorf("judge call: %w", err)
	}
	if strings.TrimSpace(raw) == "" {
		return nil, raw, errors.New("judge returned an empty completion")
	}

	var v judgeVerdict
	if err := json.Unmarshal([]byte(extractJSON(raw)), &v); err != nil {
		return nil, raw, fmt.Errorf("judge returned non-JSON: %.200s", raw)
	}
	return &v, raw, nil
}

// extractJSON pulls the first {...} object out of a chatty response
// (markdown fences, preambles) — same trick the pipeline's ExtractJSONAnswer
// uses, reimplemented here to keep cmd/ dependency-free of internal/.
func extractJSON(raw string) string {
	start := strings.Index(raw, "{")
	if start == -1 {
		return raw
	}
	depth := 0
	for i := start; i < len(raw); i++ {
		switch raw[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return raw[start : i+1]
			}
		}
	}
	return raw[start:]
}

// loadGolden reads a JSONL golden set, one case per line; blank lines and
// lines starting with '#' are skipped.
func loadGolden(path string) ([]goldenCase, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var cases []goldenCase
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, scannerInitBuf), scannerMaxBuf)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var gc goldenCase
		if err := json.Unmarshal([]byte(line), &gc); err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		if gc.Query == "" || len(gc.Expect) == 0 {
			return nil, fmt.Errorf("line %d: query and non-empty expect are required", lineNo)
		}
		seen := make(map[string]bool, len(gc.Expect))
		for _, e := range gc.Expect {
			n := normalizePoint(e)
			if n == "" || seen[n] {
				return nil, fmt.Errorf("line %d: empty or duplicate expect point %q", lineNo, e)
			}
			seen[n] = true
		}
		if gc.ID == "" {
			gc.ID = fmt.Sprintf("case-%d", lineNo)
		}
		cases = append(cases, gc)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no cases in %s", path)
	}
	return cases, nil
}
