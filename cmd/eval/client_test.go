package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// GOSEARCH_TOKEN must land as a Bearer header — once REST_AUTH_MODE flips to
// required, a silent miss here 401s every eval call. Mutation: drop the
// header set in callResearch → the assertion fails → RED.
func TestCallResearch_SendsBearerToken(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content":    []any{},
			"structured": map[string]any{"answer": "ok", "sources": []any{}},
			"is_error":   false,
		})
	}))
	defer srv.Close()

	t.Setenv("GOSEARCH_TOKEN", "eval-secret")
	out, err := callResearch(context.Background(), srv.URL, "q", "fast", time.Second*5)
	if err != nil {
		t.Fatalf("callResearch: %v", err)
	}
	if out == nil || out.Answer != "ok" {
		t.Fatalf("unexpected output: %+v", out)
	}
	if gotAuth != "Bearer eval-secret" {
		t.Fatalf("Authorization header = %q, want Bearer eval-secret", gotAuth)
	}
}
