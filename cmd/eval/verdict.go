package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const (
	// judgeAttempts is the number of judge calls per case before the case is
	// marked JUDGE_ERROR (1 try + 2 retries).
	judgeAttempts = 3
	// judgeBackoffBase is the pause before the second attempt; it doubles
	// for every further attempt.
	judgeBackoffBase = 2 * time.Second
)

// retryPolicy controls judgeWithRetry. A zero backoff is valid (tests).
type retryPolicy struct {
	attempts int
	backoff  time.Duration
}

func defaultRetryPolicy() retryPolicy {
	return retryPolicy{attempts: judgeAttempts, backoff: judgeBackoffBase}
}

// judgeOutcome is what judgeWithRetry hands back: a canonical, validated
// verdict (nil when every attempt failed), the raw output of the last
// attempt, the number of attempts used, and the last error.
type judgeOutcome struct {
	verdict  *judgeVerdict
	raw      string
	attempts int
	err      error
}

var listPrefix = regexp.MustCompile(`^\s*\d+[.)]\s+`)

// normalizePoint folds a rubric point for matching: judges tend to echo the
// "1. " list numbering of the prompt, change case and wrap whitespace, none
// of which changes which point they mean.
func normalizePoint(s string) string {
	s = listPrefix.ReplaceAllString(s, "")
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// fuzzyMinSimilarity is the minimum token-overlap (Jaccard) for mapping a
// judge string that matches no expect point exactly onto one.
const fuzzyMinSimilarity = 0.6

// verdictError marks an invalid (not failed) judge verdict; its message
// lists every problem and is fed back to the judge on the retry.
type verdictError struct{ msg string }

func (e *verdictError) Error() string { return "invalid verdict: " + e.msg }

func tokenSet(s string) map[string]bool {
	set := map[string]bool{}
	for _, t := range strings.FieldsFunc(normalizePoint(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		set[t] = true
	}
	return set
}

// similarity is the Jaccard overlap of the two strings' word sets.
func similarity(a, b string) float64 {
	ta, tb := tokenSet(a), tokenSet(b)
	inter := 0
	for t := range ta {
		if tb[t] {
			inter++
		}
	}
	union := len(ta) + len(tb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// canonicalizeVerdict is the fail-closed check. A verdict is valid only if
// Covered and Missing are disjoint and together name every Expect point
// exactly once. Exact (normalised) matches claim their points first; a
// leftover string is mapped to a point only when exactly one point reaches
// fuzzyMinSimilarity and that point is still unclaimed. Anything else (empty
// object, dropped point, invented or ambiguous string, a point listed twice)
// is a *verdictError listing every problem — never a pass. On success it
// returns the verdict re-expressed with the golden set's own point strings.
func canonicalizeVerdict(expect []string, v *judgeVerdict) (*judgeVerdict, error) {
	if v == nil {
		return nil, &verdictError{"nil verdict"}
	}
	idx := make(map[string]int, len(expect))
	for i, e := range expect {
		idx[normalizePoint(e)] = i
	}
	state := make([]int, len(expect)) // 0 unclaimed, 1 covered, 2 missing
	var issues []string
	var pending []verdictItem
	for _, it := range verdictItems(v) {
		i, ok := idx[normalizePoint(it.s)]
		switch {
		case !ok:
			pending = append(pending, it)
		case state[i] != 0:
			issues = append(issues, fmt.Sprintf("point %d listed more than once (%.80q)", i+1, it.s))
		default:
			state[i] = it.as
		}
	}
	for _, it := range pending {
		if issue := claimFuzzy(expect, state, it); issue != "" {
			issues = append(issues, issue)
		}
	}
	out := &judgeVerdict{}
	for i, e := range expect {
		switch state[i] {
		case 1:
			out.Covered = append(out.Covered, e)
		case 2:
			out.Missing = append(out.Missing, e)
		default:
			issues = append(issues, fmt.Sprintf("point %d (%.80q) is in neither covered nor missing", i+1, e))
		}
	}
	if len(issues) > 0 {
		return nil, &verdictError{strings.Join(issues, "; ")}
	}
	return out, nil
}

// verdictItem is one judge string with the list it came from (1 covered,
// 2 missing).
type verdictItem struct {
	s  string
	as int
}

func verdictItems(v *judgeVerdict) []verdictItem {
	items := make([]verdictItem, 0, len(v.Covered)+len(v.Missing))
	for _, p := range v.Covered {
		items = append(items, verdictItem{p, 1})
	}
	for _, p := range v.Missing {
		items = append(items, verdictItem{p, 2})
	}
	return items
}

// claimFuzzy maps a non-matching judge string onto the single expect point
// that reaches fuzzyMinSimilarity, if that point is still unclaimed. It
// returns an issue description when the mapping is not allowed.
func claimFuzzy(expect []string, state []int, it verdictItem) string {
	var cands []int
	for i, e := range expect {
		if similarity(it.s, e) >= fuzzyMinSimilarity {
			cands = append(cands, i)
		}
	}
	switch {
	case len(cands) != 1:
		return fmt.Sprintf("unknown string %.80q (matches no expected point, or several)", it.s)
	case state[cands[0]] != 0:
		return fmt.Sprintf("string %.80q duplicates the already-listed point %d", it.s, cands[0]+1)
	}
	state[cands[0]] = it.as
	return ""
}

// correctiveFeedback is appended to the judge prompt on the retry after an
// invalid verdict: what was wrong plus the exact strings to echo.
func correctiveFeedback(expect []string, err *verdictError) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Your previous verdict was rejected: %s.\n", err.msg)
	sb.WriteString("Every expected point must appear exactly once, in either \"covered\" or \"missing\", copied character for character from this list (without the numbers):\n")
	for i, e := range expect {
		fmt.Fprintf(&sb, "%d. %s\n", i+1, e)
	}
	sb.WriteString("Do not paraphrase, shorten, merge or omit points.")
	return sb.String()
}

// judgeWithRetry calls the judge up to p.attempts times. A call that errors
// (timeout, 429, 5xx, empty or non-JSON completion) or returns an invalid
// verdict is retried with exponential backoff; the first valid verdict wins.
func judgeWithRetry(ctx context.Context, j caseJudger, gc goldenCase, out *researchOutput, p retryPolicy) judgeOutcome {
	var res judgeOutcome
	feedback := ""
	for attempt := 1; attempt <= p.attempts; attempt++ {
		res.attempts = attempt
		v, raw, err := j.judgeCase(ctx, gc, out, feedback)
		res.raw = raw
		if err == nil {
			var canon *judgeVerdict
			if canon, err = canonicalizeVerdict(gc.Expect, v); err == nil {
				res.verdict, res.err = canon, nil
				return res
			}
		}
		res.err = err
		feedback = ""
		var ve *verdictError
		if errors.As(err, &ve) {
			feedback = correctiveFeedback(gc.Expect, ve)
		}
		if ctx.Err() != nil || attempt == p.attempts {
			break
		}
		select {
		case <-ctx.Done():
			return res
		case <-time.After(p.backoff << (attempt - 1)):
		}
	}
	return res
}
