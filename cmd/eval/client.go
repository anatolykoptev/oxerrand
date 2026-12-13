package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	maxResponseBytes = 4 << 20 // 4 MiB — research answers stay well under this
	envelopeTextLen  = 300
)

// researchOutput is the slice of the tool's structured result the harness
// judges — the answer text plus the citation list.
type researchOutput struct {
	Answer string `json:"answer"`
	Facts  []struct {
		Point string `json:"point"`
	} `json:"facts"`
	Sources []struct {
		Index int    `json:"index"`
		Title string `json:"title"`
		URL   string `json:"url"`
	} `json:"sources"`
	Degraded bool   `json:"degraded,omitempty"`
	Error    string `json:"error,omitempty"`
}

// restEnvelope mirrors go-mcpserver's REST bridge response shape:
// {content: [...], structured: {...}, is_error: bool}.
type restEnvelope struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Structured json.RawMessage `json:"structured"`
	IsError    bool            `json:"is_error"`
}

// callResearch invokes the research tool through the REST bridge and returns
// its structured output. The bridge is the same surface external callers use,
// so the harness measures what prod actually serves.
func callResearch(ctx context.Context, targetURL, query, depth string, timeout time.Duration) (*researchOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := map[string]any{"query": query}
	if depth != "" {
		args["depth"] = depth
	}
	body, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("marshal args: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(targetURL, "/")+"/api/tools/research", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// GOSEARCH_TOKEN authenticates the eval against the REST bridge once
	// REST_AUTH_MODE flips to required — soft mode ignores it harmlessly.
	if tok := os.Getenv("GOSEARCH_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call research: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusUnprocessableEntity {
		return nil, fmt.Errorf("bridge status %d: %.200s", resp.StatusCode, raw)
	}

	var env restEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("parse envelope: %w (body %.200s)", err, raw)
	}
	if env.IsError {
		return nil, fmt.Errorf("tool error: %s", envelopeText(env))
	}
	if len(env.Structured) == 0 {
		return nil, fmt.Errorf("no structured content: %s", envelopeText(env))
	}

	var out researchOutput
	if err := json.Unmarshal(env.Structured, &out); err != nil {
		return nil, fmt.Errorf("parse structured: %w", err)
	}
	if out.Error != "" {
		return nil, fmt.Errorf("research error: %s", out.Error)
	}
	return &out, nil
}

func envelopeText(env restEnvelope) string {
	var parts []string
	for _, c := range env.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	if len(parts) == 0 {
		return "(empty response)"
	}
	text := strings.Join(parts, " ")
	if len(text) > envelopeTextLen {
		text = text[:envelopeTextLen] + "…"
	}
	return text
}
