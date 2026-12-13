package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	jeffHTTPTimeout   = 60 * time.Second
	jeffMaxBodyBytes  = 1 << 20
	jeffStateMaxChars = 8000
)

// jeffJudge scores rubric coverage through the jeff systemone endpoint:
// one batched request per case holding one noul (yes/no-probability)
// question per expected point. No LLM API dependency — jeff is our own
// scorer and noul is the exact semantic fit for "is this point conveyed".
type jeffJudge struct {
	url       string
	apiKey    string
	model     string
	threshold float64
	client    *http.Client
}

type jeffQuestion struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions,omitempty"`
	Criteria     any    `json:"criteria,omitempty"`
}

type jeffRequest struct {
	State     string                  `json:"state"`
	Model     string                  `json:"model,omitempty"`
	Questions map[string]jeffQuestion `json:"questions"`
}

type jeffResponse struct {
	Answers map[string]struct {
		Type  string  `json:"type"`
		Noul  float64 `json:"noul"`
		Error string  `json:"error,omitempty"`
	} `json:"answers"`
}

func newJeffJudge(url, apiKey, model string, threshold float64) *jeffJudge {
	return &jeffJudge{
		url:       strings.TrimRight(url, "/"),
		apiKey:    apiKey,
		model:     model,
		threshold: threshold,
		client:    &http.Client{Timeout: jeffHTTPTimeout},
	}
}

func (j *jeffJudge) name() string { return "jeff:" + j.model }

// judgeState is the text jeff evaluates — identical to what the LLM judge
// sees (answer + facts), minus the rubric preamble.
func judgeState(out *researchOutput) string {
	var sb strings.Builder
	sb.WriteString(out.Answer)
	for _, f := range out.Facts {
		sb.WriteString("\n- ")
		sb.WriteString(f.Point)
	}
	s := sb.String()
	if len(s) > jeffStateMaxChars {
		s = s[:jeffStateMaxChars]
	}
	return s
}

func (j *jeffJudge) judgeCase(ctx context.Context, gc goldenCase, out *researchOutput, _ string) (*judgeVerdict, string, error) {
	questions := make(map[string]jeffQuestion, len(gc.Expect))
	for i, e := range gc.Expect {
		questions[strconv.Itoa(i)] = jeffQuestion{
			Type:         "noul",
			Instructions: "Does the text convey that " + strings.TrimSuffix(strings.TrimSpace(e), ".") + "?",
		}
	}
	body, err := json.Marshal(jeffRequest{State: judgeState(out), Model: j.model, Questions: questions})
	if err != nil {
		return nil, "", fmt.Errorf("jeff marshal: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.url+"/v1/systemone", bytes.NewReader(body))
	if err != nil {
		return nil, "", fmt.Errorf("jeff request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if j.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+j.apiKey)
	}
	resp, err := j.client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("jeff call: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, jeffMaxBodyBytes))
		return nil, "", fmt.Errorf("jeff status %d: %.200s", resp.StatusCode, raw)
	}
	var jr jeffResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, jeffMaxBodyBytes)).Decode(&jr); err != nil {
		return nil, "", fmt.Errorf("jeff decode: %w", err)
	}
	v := &judgeVerdict{}
	scores := make([]string, 0, len(gc.Expect))
	for i, e := range gc.Expect {
		a, ok := jr.Answers[strconv.Itoa(i)]
		if !ok {
			return nil, "", fmt.Errorf("jeff: no answer for point %d", i)
		}
		scores = append(scores, fmt.Sprintf("%d:noul=%.2f", i, a.Noul))
		if a.Noul >= j.threshold {
			v.Covered = append(v.Covered, e)
		} else {
			v.Missing = append(v.Missing, e)
		}
	}
	return v, strings.Join(scores, " "), nil
}
