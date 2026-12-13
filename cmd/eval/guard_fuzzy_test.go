package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

var bucketExpect = []string{
	"token bucket allows bursts up to capacity",
	"sliding window counts requests in a trailing interval",
	"limits are enforced per client key",
}

var cacheExpect = []string{
	"the cache evicts the least recently used entry",
	"the cache evicts the least recently used item from memory",
	"writes invalidate stale entries",
}

func TestCanonicalizeVerdict_MapsUniqueParaphrase(t *testing.T) {
	got, err := canonicalizeVerdict(bucketExpect, &judgeVerdict{
		Covered: []string{"token bucket permits bursts up to its capacity"}, // Jaccard 6/9
		Missing: bucketExpect[1:],
	})
	if err != nil {
		t.Fatalf("unique paraphrase rejected: %v", err)
	}
	if len(got.Covered) != 1 || got.Covered[0] != bucketExpect[0] {
		t.Fatalf("covered = %q, want the golden wording %q", got.Covered, bucketExpect[0])
	}
}

func TestCanonicalizeVerdict_AmbiguousParaphraseStaysError(t *testing.T) {
	// Overlaps point 1 at 0.875 and point 2 at 0.7: two candidates >= 0.6.
	_, err := canonicalizeVerdict(cacheExpect, &judgeVerdict{
		Covered: []string{"the cache evicts the least recently used entry item"},
		Missing: cacheExpect[1:], // every other point exact: ambiguity is the only fault
	})
	if err == nil {
		t.Fatal("ambiguous paraphrase accepted: must stay an error")
	}
}

func TestCanonicalizeVerdict_BelowThresholdStaysError(t *testing.T) {
	// Overlap with point 1 is 4/7 = 0.57: the only candidate, but under 0.6.
	_, err := canonicalizeVerdict(bucketExpect, &judgeVerdict{
		Covered: []string{"token bucket allows bursts"},
		Missing: bucketExpect[1:],
	})
	if err == nil {
		t.Fatal("paraphrase below the similarity threshold accepted")
	}
}

func TestCanonicalizeVerdict_ParaphraseOfClaimedPointStaysError(t *testing.T) {
	_, err := canonicalizeVerdict(bucketExpect, &judgeVerdict{
		Covered: []string{bucketExpect[0], "token bucket permits bursts up to its capacity"},
		Missing: bucketExpect[1:],
	})
	if err == nil {
		t.Fatal("paraphrase of an already-claimed point accepted")
	}
}

// capturingJudge answers call n with contents[min(n, len-1)] and records
// every request body.
func capturingJudge(t *testing.T, contents ...string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		n := len(bodies)
		bodies = append(bodies, string(b))
		mu.Unlock()
		if n >= len(contents) {
			n = len(contents) - 1
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": contents[n]},
		}}})
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), bodies...) }
}

// The retry after an invalid verdict must carry the corrective prompt: what
// was wrong and the exact expected strings.
func TestRunCase_CorrectiveRetryIsSent(t *testing.T) {
	rs := researchServer(t, "answer", 3)
	bad := `{"covered":["the bucket thing"],"missing":[]}`
	good := verdictJSON(testExpect[:1], testExpect[1:])
	js, bodies := capturingJudge(t, bad, good)
	res := runCase(context.Background(), rs.URL, testCase(), newTestJudge(js), testCfg())
	if res.Status != statusJudged || res.Attempts != 2 {
		t.Fatalf("status %s attempts %d (err %q), want JUDGED after 2", res.Status, res.Attempts, res.JudgeError)
	}
	b := bodies()
	if len(b) != 2 {
		t.Fatalf("judge calls = %d, want 2", len(b))
	}
	if strings.Contains(b[0], "CORRECTION") {
		t.Fatal("first attempt must not carry a correction")
	}
	for _, want := range []string{"CORRECTION", "unknown string", "the bucket thing", testExpect[0], testExpect[2], "neither covered nor missing"} {
		if !strings.Contains(b[1], want) {
			t.Fatalf("retry prompt lacks %q:\n%s", want, b[1])
		}
	}
}

func TestCheckTarget(t *testing.T) {
	ok := []string{"http://10.2.3.4:8890", "http://10.1.2.3:8890", "http://10.0.0.1:80"}
	bad := []string{
		"https://10.2.3.4:8890", "http://11.9.1.10:8890", "http://evil.example:8890",
		"http://10.2.3.4:8890/", "http://10.2.3.4:8890@evil.example", "http://10.2.3.4:8890 --x",
		"http://10.2.3.4", "http://127.0.0.1:8890", "",
	}
	for _, u := range ok {
		if err := checkTarget(u, false); err != nil {
			t.Errorf("%q rejected: %v", u, err)
		}
	}
	for _, u := range bad {
		if checkTarget(u, false) == nil {
			t.Errorf("%q accepted without --allow-any-target", u)
		}
		if checkTarget(u, true) != nil {
			t.Errorf("%q rejected despite --allow-any-target", u)
		}
	}
}

func TestCheckDepth(t *testing.T) {
	for _, d := range []string{"", "fast", "medium", "deep"} {
		if err := checkDepth(d); err != nil {
			t.Errorf("%q rejected: %v", d, err)
		}
	}
	for _, d := range []string{"fast --target-url https://x", "FAST", "slow", "deep\n"} {
		if checkDepth(d) == nil {
			t.Errorf("%q accepted", d)
		}
	}
}
