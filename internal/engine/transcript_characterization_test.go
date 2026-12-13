package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	engmetrics "github.com/anatolykoptev/go-engine/metrics"
)

// transcriptCharText builds a transcript whose sentences carry one of three
// marker words so a fake embedder can give each chunk a distinct direction.
func transcriptCharText() string {
	var b strings.Builder
	for _, w := range []string{"alphaword", "betaword", "gammaword"} {
		for i := 0; i < 40; i++ {
			b.WriteString("The " + w + " section keeps talking about " + w + " things in some detail. ")
		}
		b.WriteString("\n\n")
	}
	return b.String()
}

// transcriptEmbedServer maps text to a direction by marker word; failFrom>0
// makes every request after the first failFrom-1 calls fail with HTTP 500.
func transcriptEmbedServer(t *testing.T, failFrom int) *httptest.Server {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if failFrom > 0 && calls >= failFrom {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vecs := make([]map[string]any, len(req.Input))
		for i, s := range req.Input {
			v := []float64{0, 0, 1}
			switch {
			case strings.Contains(s, "alpha"):
				v = []float64{1, 0, 0}
			case strings.Contains(s, "beta"):
				v = []float64{0, 1, 0}
			}
			vecs[i] = map[string]any{"embedding": v, "index": i}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": vecs})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func transcriptCharSetup(t *testing.T, embedURL string) {
	t.Helper()
	origReg, origEmbed, origCache := reg, embedInst, cacheInst
	t.Cleanup(func() { reg, embedInst, cacheInst = origReg, origEmbed, origCache })
	reg = engmetrics.New()
	InitCache(context.Background(), "", time.Minute, 100, time.Minute)
	embedInst = nil
	if embedURL != "" {
		embedInst = mustEmbed(t, embedURL, "test")
	}
}

func TestProcessTranscriptCharacterization(t *testing.T) {
	text := transcriptCharText()

	t.Run("too short to chunk returns the transcript as is", func(t *testing.T) {
		transcriptCharSetup(t, "")
		got, err := ProcessTranscript(context.Background(), "short-vid", "tiny", "q")
		if err != nil || got.Summary != "tiny" || got.ChunkCount != 0 || got.Cached || got.VideoID != "short-vid" {
			t.Fatalf("got=%+v err=%v", got, err)
		}
	})
	t.Run("no embedder: chunks cached, query falls back to the first five", func(t *testing.T) {
		transcriptCharSetup(t, "")
		got, err := ProcessTranscript(context.Background(), "noembed-vid", text, "alphaword")
		if err != nil || got.ChunkCount < 6 || len(got.Relevant) != 5 || !got.Cached {
			t.Fatalf("chunks=%d relevant=%d cached=%v err=%v", got.ChunkCount, len(got.Relevant), got.Cached, err)
		}
		if got.Relevant[0].Index != 0 || len(got.Relevant[0].Embedding) != 0 {
			t.Fatalf("first relevant = %+v", got.Relevant[0])
		}
		if ct, ok := TranscriptCacheGet(context.Background(), "noembed-vid"); !ok || len(ct.Chunks) != got.ChunkCount {
			t.Fatalf("transcript not cached: ok=%v", ok)
		}
	})
	t.Run("embedder: query returns the matching chunks, second call is a cache hit", func(t *testing.T) {
		srv := transcriptEmbedServer(t, 0)
		transcriptCharSetup(t, srv.URL)
		got, err := ProcessTranscript(context.Background(), "embed-vid", text, "alphaword")
		if err != nil || len(got.Relevant) == 0 || len(got.Relevant) > 5 {
			t.Fatalf("relevant=%d err=%v", len(got.Relevant), err)
		}
		if !strings.Contains(got.Relevant[0].Text, "alphaword") || len(got.Relevant[0].Embedding) == 0 {
			t.Fatalf("best chunk = %q", got.Relevant[0].Text)
		}
		if !strings.HasPrefix(got.Summary, strings.TrimSpace(got.Relevant[0].Text)[:20]) {
			t.Fatalf("summary does not start with the best chunk: %q", got.Summary[:40])
		}
		before := reg.Snapshot()[MetricTranscriptPipelineCacheHit]
		again, err := ProcessTranscript(context.Background(), "embed-vid", text, "alphaword")
		if err != nil || !again.Cached || reg.Snapshot()[MetricTranscriptPipelineCacheHit] != before+1 {
			t.Fatalf("second call: cached=%v err=%v hits %d->%d", again.Cached, err, before, reg.Snapshot()[MetricTranscriptPipelineCacheHit])
		}
	})
	t.Run("a failed embed batch is counted and its chunks stay unembedded", func(t *testing.T) {
		srv := transcriptEmbedServer(t, 1)
		transcriptCharSetup(t, srv.URL)
		got, err := ProcessTranscript(context.Background(), "fail-vid", text, "alphaword")
		if err != nil || got.ChunkCount < 6 {
			t.Fatalf("got=%+v err=%v", got, err)
		}
		if n := reg.Snapshot()[MetricTranscriptEmbedFail]; n < 1 {
			t.Fatalf("embed failures counted = %d, want >=1", n)
		}
		ct, _ := TranscriptCacheGet(context.Background(), "fail-vid")
		for _, c := range ct.Chunks {
			if len(c.Embedding) != 0 {
				t.Fatalf("chunk %d has an embedding although every batch failed", c.Index)
			}
		}
	})
}

func TestProcessTranscriptMetricsOmitDeadPipelineFailureSeries(t *testing.T) {
	transcriptCharSetup(t, "")
	if _, err := ProcessTranscript(context.Background(), "metrics-vid", "tiny", "q"); err != nil {
		t.Fatalf("ProcessTranscript: %v", err)
	}

	out := FormatMetrics()
	if !strings.Contains(out, MetricTranscriptPipelineRun+" 1") {
		t.Fatalf("test premise broken — pipeline run was not exported:\n%s", out)
	}
	if strings.Contains(out, "transcript_pipeline_fails_total") {
		t.Fatalf("dead transcript pipeline failure series is exported although ProcessTranscript has no failure exit:\n%s", out)
	}
}

func TestTranscriptSearchChunksCharacterization(t *testing.T) {
	ct := &CachedTranscript{Chunks: []TranscriptChunk{
		{Index: 0, Text: "Intro sentence one. The last sentence of chunk zero stays here.", Embedding: []float32{0, 1}},
		{Index: 1, Text: "Chunk one text.", Embedding: []float32{1, 0}, StartChar: 5, EndChar: 20},
		{Index: 2, Text: "No terminal boundary", Embedding: []float32{0.9, 0.1}},
		{Index: 5, Text: "Orphan with no predecessor", Embedding: []float32{0.5, 0.5}},
	}}
	got := TranscriptSearchChunks(ct, []float32{1, 0}, 3)
	if len(got) != 3 || got[0].Index != 1 || got[1].Index != 2 {
		t.Fatalf("order = %v", got)
	}
	if got[0].Text != "...The last sentence of chunk zero stays here. Chunk one text." || got[0].StartChar != 5 || got[0].EndChar != 20 || len(got[0].Embedding) != 2 {
		t.Fatalf("context-prefixed chunk = %+v", got[0])
	}
	if got[1].Text != "No terminal boundary" {
		t.Fatalf("a predecessor without a sentence boundary must not add context: %q", got[1].Text)
	}
	for _, c := range got {
		if c.Index == 5 && c.Text != "Orphan with no predecessor" {
			t.Fatalf("chunk without a predecessor must stay unchanged: %q", c.Text)
		}
	}
}
