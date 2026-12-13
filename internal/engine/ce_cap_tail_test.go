package engine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"testing"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func inputsN(n int, reranked bool, score float32) []ScoredResult {
	out := make([]ScoredResult, n)
	for i := range out {
		out[i] = ScoredResult{
			SearxngResult: SearxngResult{URL: "u" + strconv.Itoa(i), Title: "t" + strconv.Itoa(i)},
			Score:         score, CosineScore: score, Reranked: reranked,
		}
		if reranked {
			out[i].CEScore = score
		}
	}
	return out
}

// TestCERerankSnippets_TailBeyondCapStaysUnreranked: 40 inputs against a cap
// of 32. The client would score 32 and append the other 8 with Score 0; the
// adapter then ranked those zeros as CE results. The tail must stay
// unreranked, keep its order, and never outrank a CE-scored doc.
func TestCERerankSnippets_TailBeyondCapStaysUnreranked(t *testing.T) {
	srv, rejected := newCapEnforcingCEServer(t) // scores every doc 0.5
	withCEMaxDocs(t, srv.URL, 40)

	got := CERerankSnippets(context.Background(), "q", inputsN(40, false, 0.9), nil, nil)
	if len(got) != 40 {
		t.Fatalf("len = %d, want 40", len(got))
	}
	if rejected() != 0 {
		t.Fatalf("server rejected %d calls", rejected())
	}
	for i, r := range got[:32] {
		if !r.Reranked || r.CEScore != 0.5 {
			t.Fatalf("head doc %d: Reranked=%v CEScore=%v, want true/0.5", i, r.Reranked, r.CEScore)
		}
	}
	for i, r := range got[32:] {
		if r.URL != "u"+strconv.Itoa(32+i) {
			t.Fatalf("tail order changed at %d: %s", i, r.URL)
		}
		if r.Reranked || r.CEScore != 0 {
			t.Fatalf("tail doc %s marked as CE-scored: Reranked=%v CEScore=%v", r.URL, r.Reranked, r.CEScore)
		}
		if r.Score > 0.5 || r.Score <= 0 {
			t.Fatalf("tail doc %s Score=%v: must not outrank the CE-scored head (0.5) nor be zeroed", r.URL, r.Score)
		}
		if r.CosineScore != 0.9 {
			t.Fatalf("tail doc %s lost its CosineScore: %v", r.URL, r.CosineScore)
		}
	}
}

// TestCERerankFulltext_TailBeyondCapKeepsPriorScore: the fulltext stage runs
// on docs that already carry snippet-CE scores; the tail beyond the cap keeps
// them instead of being overwritten with zero.
func TestCERerankFulltext_TailBeyondCapKeepsPriorScore(t *testing.T) {
	srv, rejected := newCapEnforcingCEServer(t)
	withCEMaxDocs(t, srv.URL, 40)

	got := CERerankFulltext(context.Background(), "q", inputsN(40, true, 0.7), map[string]string{}, nil, nil)
	if len(got) != 40 || rejected() != 0 {
		t.Fatalf("len=%d rejected=%d", len(got), rejected())
	}
	for i, r := range got[:32] {
		if r.CEScore != 0.5 {
			t.Fatalf("head doc %d CEScore=%v, want 0.5", i, r.CEScore)
		}
	}
	for i, r := range got[32:] {
		if r.CEScore != 0.7 || r.Score != 0.7 || !r.Reranked {
			t.Fatalf("tail doc %d overwritten: CEScore=%v Score=%v Reranked=%v, want the prior 0.7/0.7/true", i, r.CEScore, r.Score, r.Reranked)
		}
	}
}

func TestCERerankSnippets_TailWarnsWithCounts(t *testing.T) {
	srv, _ := newCapEnforcingCEServer(t)
	withCEMaxDocs(t, srv.URL, 40)
	buf := captureLog(t)
	CERerankSnippets(context.Background(), "q", inputsN(40, false, 0.9), nil, nil)
	if log := buf.String(); !strings.Contains(log, "excluded=8") || !strings.Contains(log, "cap=32") {
		t.Fatalf("no tail warning with counts:\n%s", log)
	}
}

func TestCEServerMaxDocs_Override(t *testing.T) {
	prev, prevMax := cfg.CrossEncoderServerMaxDocs, cfg.CrossEncoderMaxDocs
	t.Cleanup(func() { cfg.CrossEncoderServerMaxDocs, cfg.CrossEncoderMaxDocs = prev, prevMax })
	cfg.CrossEncoderMaxDocs = 40
	for _, tc := range []struct{ server, want int }{{0, 32}, {10, 10}, {64, 40}} {
		cfg.CrossEncoderServerMaxDocs = tc.server
		if got := ceMaxDocs(); got != tc.want {
			t.Errorf("CROSS_ENCODER_SERVER_MAX_DOCS=%d: ceMaxDocs()=%d, want %d", tc.server, got, tc.want)
		}
	}
}

// TestNoteCEBadRequest_LogsOncePerN: a 400 is logged with the configured cap,
// the first time and then every ceBadRequestLogEvery-th time; other errors
// are not its business.
func TestNoteCEBadRequest_LogsOncePerN(t *testing.T) {
	ceBadRequests.Store(0)
	buf := captureLog(t)
	noteCEBadRequest(errors.New("http status 504"), 40)
	noteCEBadRequest(nil, 40)
	for i := 0; i < 25; i++ {
		noteCEBadRequest(errors.New("http status 400"), 40)
	}
	log := buf.String()
	if n := strings.Count(log, "HTTP 400"); n != 2 {
		t.Fatalf("logged %d times for 25 rejections, want 2 (occurrences 1 and %d):\n%s", n, ceBadRequestLogEvery+1, log)
	}
	if !strings.Contains(log, "docs_sent=40") || !strings.Contains(log, "server_cap=") || !strings.Contains(log, "max_docs=") {
		t.Fatalf("log lacks the cap fields:\n%s", log)
	}
}

// TestNoteCEBadRequest_NeutralMessageAndAttrs pins the 400 warning to what is
// known: the status, the unavailable response body, and the cap evidence. It
// must not restore the unproven "most likely documents_too_many" label.
func TestNoteCEBadRequest_NeutralMessageAndAttrs(t *testing.T) {
	ceBadRequests.Store(0)
	buf := captureLog(t)
	noteCEBadRequest(errors.New("http status 400"), 40)
	log := buf.String()
	for _, want := range []string{
		"CE server rejected the request with HTTP 400",
		"the response body is unavailable",
		"documents_too_many is one possible cause",
		"docs_sent=40",
		"max_docs=",
		"server_cap=",
		"occurrences=1",
		`hint="verify the configured cap against the server's effective RERANK_MAX_INPUT_DOCS; if they differ, correct CROSS_ENCODER_SERVER_MAX_DOCS; malformed requests can also produce this status"`,
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("400 log missing %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "most likely documents_too_many") {
		t.Fatalf("400 log restored the unproven documents_too_many label:\n%s", log)
	}
}

// TestCERerankPassages_DriftedServerCapIsLogged: the configured server cap
// (64) is above the real one (32). The call is rejected, the stage falls back,
// and the log says why instead of showing a bare "http status 400".
func TestCERerankPassages_DriftedServerCapIsLogged(t *testing.T) {
	srv, rejected := newCapEnforcingCEServer(t)
	prev := cfg.CrossEncoderServerMaxDocs
	cfg.CrossEncoderServerMaxDocs = 64 // drifted: real server cap is 32
	t.Cleanup(func() { cfg.CrossEncoderServerMaxDocs = prev })
	withCEMaxDocs(t, srv.URL, 40)
	ceBadRequests.Store(0)
	buf := captureLog(t)

	input, contents, embs := manyDocs(20) // 20 pages x 3 chunks = 40 docs > 32
	CERerankPassages(context.Background(), "q", input, contents, []float32{1, 0}, embs)
	if rejected() == 0 {
		t.Fatal("premise broken: the server did not reject the call")
	}
	log := buf.String()
	warnedWithCapEvidence := false
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "level=WARN") &&
			strings.Contains(line, "docs_sent=40") &&
			strings.Contains(line, "max_docs=40") &&
			strings.Contains(line, "server_cap=64") {
			warnedWithCapEvidence = true
			break
		}
	}
	if !warnedWithCapEvidence {
		t.Fatalf("no warning carrying the rejection's cap evidence (docs_sent=40 max_docs=40 server_cap=64):\n%s", log)
	}
}

// TestPassageDocs_CountsWindowAndCapSeparately: a 5-chunk page loses 2 chunks
// to the per-page window, and that must not be reported as call-cap loss.
func TestPassageDocs_CountsWindowAndCapSeparately(t *testing.T) {
	prev := cfg.CrossEncoderMaxDocs
	cfg.CrossEncoderMaxDocs = 20
	t.Cleanup(func() { cfg.CrossEncoderMaxDocs = prev })

	src := longFiller("word.", 900) // 5400 chars
	chunkCfg := DefaultChunkerConfig()
	chunkCfg.MinChunkSize = 1
	n := len(ChunkText(src, chunkCfg))
	if n < 5 {
		t.Fatalf("premise: page has %d chunks, want >= 5", n)
	}
	input := []ScoredResult{{SearxngResult: SearxngResult{URL: "uA"}}}
	docs, _, stats := passageDocs(input, []string{src}, nil)
	if len(docs) != passageChunksPerDoc {
		t.Fatalf("sent %d chunks, want %d", len(docs), passageChunksPerDoc)
	}
	if stats.total != n || stats.beyondWin != n-passageChunksPerDoc || stats.overCap != 0 {
		t.Fatalf("stats = %+v, want total=%d beyondWin=%d overCap=0", stats, n, n-passageChunksPerDoc)
	}
}
