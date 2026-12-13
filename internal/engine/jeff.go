package engine

// Jeff (gliformer) client for semantic aspect filtering in the iterative
// deep pass. The deterministic miner produces candidate phrases; jeff scores
// them against the aggregated top-result text in one systemone "score"
// question — its softmax probabilities rank candidates by how well each
// matches the corpus, which is exactly the junk filter a hand-grown stopword
// list approximates badly.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// jeffCandidatePool is how many df-ranked phrases go into one score call —
	// enough for the softmax to separate signal from junk without diluting.
	jeffCandidatePool = 8
	// jeffScoreMargin is the minimum multiple of the uniform baseline
	// (1/len(candidates)) a phrase must score to be kept. Winners concentrate
	// probability mass; junk distributes near-uniformly.
	jeffScoreMargin = 1.5
	// jeffQuestionType is the systemone question type for candidate scoring.
	jeffQuestionType = "score"
	// Bounds for the aggregated state text sent to jeff.
	jeffStateMaxChars   = 1500
	jeffDocContentChars = 200
	// jeffMaxBodyBytes caps the score response read — a misbehaving endpoint
	// must not stream unbounded data into the research path.
	jeffMaxBodyBytes = 1 << 20
	// jeffFallbackTimeout guards Configs built without the env default —
	// JeffTimeout<=0 would make every call instantly expire into fallback.
	jeffFallbackTimeout = 3 * time.Second
)

type jeffScoreRequest struct {
	State     string                       `json:"state"`
	Model     string                       `json:"model"`
	Questions map[string]jeffScoreQuestion `json:"questions"`
}

type jeffScoreQuestion struct {
	Type     string   `json:"type"`
	Criteria []string `json:"criteria"`
}

type jeffResponse struct {
	Answers map[string]jeffScoreAnswer `json:"answers"`
}

type jeffScoreAnswer struct {
	Score         float64            `json:"score"`
	Confidence    float64            `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
}

// scoreAspects posts one score question to jeff and returns candidate→
// probability. Any transport/parse failure returns an error so the caller can
// fall back to deterministic ordering — jeff is an optimization, never a
// hard dependency.
func scoreAspects(ctx context.Context, stateText string, candidates []string) (map[string]float64, error) {
	if cfg.JeffURL == "" || len(candidates) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(jeffScoreRequest{
		State: stateText,
		Model: cfg.JeffModel,
		Questions: map[string]jeffScoreQuestion{
			"aspects": {Type: jeffQuestionType, Criteria: candidates},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("jeff marshal: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.JeffURL+"/v1/systemone", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("jeff request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.JeffAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.JeffAPIKey)
	}
	client := httpClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("jeff call: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("jeff status %d", resp.StatusCode)
	}
	var out jeffResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, jeffMaxBodyBytes)).Decode(&out); err != nil {
		return nil, fmt.Errorf("jeff decode: %w", err)
	}
	ans, ok := out.Answers["aspects"]
	if !ok || len(ans.Probabilities) == 0 {
		return nil, errors.New("jeff: no aspects answer")
	}
	scores := make(map[string]float64, len(candidates))
	for i, c := range candidates {
		scores[c] = ans.Probabilities[strconv.Itoa(i)]
	}
	return scores, nil
}

// jeffFilterAspects ranks mined candidates through jeff when configured and
// keeps phrases scoring ≥ jeffScoreMargin × uniform. Returns (filtered, true)
// when jeff answered — even if the filtered list is empty (all candidates
// were junk: a valid "no follow-ups" signal). Returns (_, false) when jeff
// is unconfigured or failed → caller uses the deterministic order.
func (s *pipelineState) jeffFilterAspects(ctx context.Context, candidates []string) ([]string, bool) {
	if cfg.JeffURL == "" || len(candidates) == 0 {
		return nil, false
	}
	timeout := cfg.JeffTimeout
	if timeout <= 0 {
		timeout = jeffFallbackTimeout
	}
	jctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	scores, err := scoreAspects(jctx, s.aspectStateText(), candidates)
	if err != nil {
		slog.Warn("pipeline: iterate jeff scoring failed — falling back to df order",
			"error", err)
		return nil, false
	}
	threshold := jeffScoreMargin / float64(len(candidates))
	kept := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if scores[c] >= threshold {
			kept = append(kept, c)
		}
	}
	// Order by jeff probability, not df rank — the downstream cap must keep
	// jeff's top picks, not whichever happened to be mined first.
	sort.Slice(kept, func(i, j int) bool { return scores[kept[i]] > scores[kept[j]] })
	// Log every candidate's score — count-only logs can't show whether jeff
	// actually rejects junk (the feature's whole point).
	scored := make([]string, 0, len(candidates))
	for _, c := range candidates {
		scored = append(scored, fmt.Sprintf("%s:%.3f", c, scores[c]))
	}
	slog.Info("pipeline: iterate jeff aspects",
		"threshold", fmt.Sprintf("%.3f", threshold), "scored", scored, "kept", kept)
	return kept, true
}

// aspectStateText aggregates the top results' title + snippet into one text
// for jeff scoring (bounded so the request stays small).
func (s *pipelineState) aspectStateText() string {
	var b strings.Builder
	for _, r := range s.top {
		if b.Len() > jeffStateMaxChars {
			break
		}
		b.WriteString(cleanAspectText(r.Title))
		b.WriteString(". ")
		content := cleanAspectText(r.Content)
		if len(content) > jeffDocContentChars {
			content = content[:jeffDocContentChars]
		}
		b.WriteString(content)
		b.WriteString(" ")
	}
	return b.String()
}
