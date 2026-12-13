package engine

// Extractive-answer quality, round 2: page chrome entering the sentence pool,
// diversity evicting the strongest direct answer, and per-page off-topic
// scores in the log. Mutations are FILE:LINE-style production call sites; each
// was run RED before landing (see the PR description).

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// Real junk lifted from live eval answers (spf-dkim-dmarc, acid-transactions,
// go-mod-tidy, docker-layers-ru) must be rejected; genuine prose — including
// short definitions — must survive.
func TestIsProse(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"spf byline + share widget",
			"DMARC: What each does & how they work together Written by: Lizzie Danielson Published: 10/12/2026 Summarize with AISummarize ChatGPTClaudePerplexityGoogle AI ChatGPT logo, Opens in new tab, Claude logo, Opens in new tab On This Page Your email domain is one of your most valuable assets.", false},
		{"glued nav links",
			"Resource Center Events & webinarsBlogVideosGlossaryResourcesArchitecture Diagrams Demo Center Resource Center Back to glossary", false},
		{"question heading", "What is go mod tidy and why you would use it?", false},
		{"stitched search snippet, two ellipses",
			"Узнайте, как устроены слои образов Docker, и применяйте методы … Файловая система образа: слои и overlay — CodeChick … Понимание слоёв напрямую экономит время.", false},
		{"snippet ending in ellipsis", "Layers are immutable read-only blocks of the image filesystem that Docker stacks together …", false},
		{"snippet starting with ellipsis", "... and each layer records only the files that changed since the previous layer.", false},
		{"flattened marketing bullets",
			"Unlike other solutions, PowerDMARC offers: - Real-time threat intelligence and automated policy recommendations - 24/7 expert support and hands-on deployment assistance - Comprehensive reporting with actionable insights", false},
		{"title case nav row", "Email Authentication Best Practices For Modern Security Teams", false},
		{"mixed-case nav row, one lowercase content word",
			"Email Authentication Best practices for Modern Security Teams Today", false},
		{"russian content question is still rejected", "Почему возникает ошибка при сборке образа?", false},
		{"label, too few words", "Table of contents", false},

		{"short genuine definition", "VACUUM reclaims dead tuples.", true},
		{"acronym-heavy prose",
			"SPF, DKIM, and DMARC work together as a three-layer email authentication system that verifies whether a message is genuine.", true},
		{"camel-case identifiers are not glue",
			"PostgreSQL's MVCC creates multiple row versions, and JavaScript clients see only committed ones.", true},
		{"cyrillic prose",
			"Каждая инструкция в Dockerfile, меняющая файловую систему, порождает новый слой.", true},
		{"single mid-sentence ellipsis is prose", "The build waits for the lock … then copies the artifacts into the final image layer.", true},
		{"product-name-dense technical prose", "Amazon Web Services Lambda integrates with Amazon API Gateway and AWS Step Functions.", true},
		{"cookie settings is ordinary prose", "To opt out, open cookie settings and disable analytics.", true},
		{"unspaced chinese sentence", "Docker镜像的每一层都可以被缓存并复用，从而加快构建速度。", true},
		{"unspaced japanese sentence", "Dockerイメージの各レイヤーはキャッシュされて再利用されます。", true},
		{"direct answer with code",
			"`go mod tidy` reads your Go source files, adds any missing `require` directives to `go.mod`, removes any `require` entries that are no longer needed.", true},
	}
	for _, c := range cases {
		if got := isProse(c.in); got != c.want {
			t.Errorf("%s: isProse=%v, want %v\n  %q", c.name, got, c.want, c.in)
		}
	}
}

// (a1) Non-prose "sentences" that the embedder rates closest to the query must
// not reach the answer, while a genuine short definition does.
// Mutation: embedding_answer.go cleanCandidate — drop `!isProse(s) ||` from
// the rejection condition.
func TestBuildEmbeddingAnswer_NonProseNeverReachesAnswer(t *testing.T) {
	const (
		heading = "What does VACUUM do in PostgreSQL and why is it needed?"
		navRow  = "Email Authentication Best Practices For Modern Security Teams Today."
		snippet = "Learn how VACUUM works \u2026 and keep your tables healthy \u2026 with these tips."
		def     = "VACUUM reclaims dead tuples."
	)
	withFakeEmbedder(t, func(s string) []float32 {
		switch {
		case strings.HasPrefix(s, "what does vacuum"):
			return []float32{1, 0, 0, 0}
		case s == def:
			return []float32{0.9, 0.4, 0, 0}
		case s == heading || s == navRow || s == snippet:
			return []float32{1, 0, 0, 0} // word-overlap look-alikes: top cosine
		default:
			return []float32{0.1, 1, 0, 0}
		}
	})
	results := []SearxngResult{{Title: "Guide", URL: "https://pg.example/guide"}}
	contents := map[string]string{results[0].URL: heading + " " + navRow + " " + snippet + " " + def + " Filler sentence about unrelated storage trivia here."}

	out := BuildEmbeddingAnswer(context.Background(), "what does vacuum do", results, contents)
	for _, bad := range []string{heading, navRow, snippet} {
		for _, f := range out.Facts {
			if f.Point == bad {
				t.Fatalf("non-prose %q reached the facts: %+v", bad, out.Facts)
			}
		}
		if strings.Contains(out.Answer, bad) {
			t.Fatalf("non-prose %q reached the answer: %q", bad, out.Answer)
		}
	}
	if !strings.Contains(out.Answer, def) {
		t.Fatalf("genuine short definition was over-filtered; answer=%q", out.Answer)
	}
}

// (a2) Chrome glued in front of a real sentence is stripped, not the whole
// chunk dropped: the sentence behind it still competes.
// Mutation: embedding_answer.go cleanCandidate — delete `s = stripChromePrefix(s)`.
func TestCleanCandidate_StripsGluedChromeKeepsSentence(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"byline and share widget (spf-dkim-dmarc, after #379)",
			"DMARC: What each does & how they work together Written by: Lizzie Danielson Published: 10/12/2026 Summarize with AISummarize ChatGPTClaudePerplexityGoogle AI ChatGPT logo, Opens in new tab, Claude logo, Opens in new tab On This Page Your email domain is one of your most valuable assets.",
			"Your email domain is one of your most valuable assets."},
		{"title, author, read time (spf-dkim-dmarc, before #379)",
			"Email authentication fundamentals By DMARCHub Team9 min read **On this page** SPF, DKIM and DMARC work together as one system: SPF verifies that a message came from an authorised server.",
			"SPF, DKIM and DMARC work together as one system: SPF verifies that a message came from an authorised server."},
		{"sentence about cookie settings keeps its subject",
			"To opt out, open cookie settings and disable analytics.",
			"To opt out, open cookie settings and disable analytics."},
		{"marker inside real prose survives intact",
			"The docs on this page explain how the planner works, and VACUUM reclaims dead tuples.",
			"The docs on this page explain how the planner works, and VACUUM reclaims dead tuples."},
		{"chrome with nothing behind it", "Written by: Lizzie Danielson Published: 10/12/2026", ""},
	}
	for _, c := range cases {
		if got := cleanCandidate(c.in, ""); got != c.want {
			t.Errorf("%s:\n got  %q\n want %q", c.name, got, c.want)
		}
	}
}

// (b1) go-mod-tidy shape: a context-dependent "For example" sentence scores
// highest on e5, yet the self-contained lead that covers several points must
// open the answer.
// Mutation: embedding_answer.go buildAnswerFromSentences — replace
//
//	diversify(pinLead(scored), maxFacts)
//
// with diversify(scored, maxFacts).
func TestBuildAnswerFromSentences_LeadIsStrongestSelfContainedSentence(t *testing.T) {
	const lead = "`go mod tidy` reads your Go source files, adds any missing `require` directives to `go.mod`, removes any `require` entries that are no longer needed."
	scored := []scoredSentence{
		mk("For example, if a dependency was removed from code but remained in `go.mod`, running `go mod tidy` deletes it.", 0.92, []float32{0.8, 0.6, 0, 0}),
		mk(lead, 0.90, []float32{1, 0, 0, 0}),
		mk("It records the expected cryptographic hashes of every module zip file that your build depends on.", 0.88, []float32{0.3, 0, 1, 0}),
		mk("Run it after changing imports and before committing.", 0.80, []float32{0.5, 0, 0, 1}),
	}
	out := buildAnswerFromSentences("what does go mod tidy do", scored, []SearxngResult{{Title: "A", URL: "https://a.example"}}, 8)
	if !strings.HasPrefix(out.Answer, lead) {
		t.Fatalf("answer must open with the self-contained lead; answer=%q", out.Answer)
	}
}

// (b2) Among near-duplicates and distinct aspects, the top-relevance sentence
// is the first answer sentence and the first fact.
// Mutation: embedding_answer.go buildAnswerFromSentences — replace
//
//	diversify(pinLead(scored), maxFacts)
//
// with diversify(scored[1:], maxFacts) (top sentence never offered).
func TestBuildAnswerFromSentences_TopRelevanceOpensAnswer(t *testing.T) {
	const top = "ACID is an acronym for four database transaction properties."
	scored := []scoredSentence{
		mk(top, 0.90, []float32{1, 0.01, 0, 0}),
		mk("ACID is an acronym naming four properties of database transactions.", 0.89, []float32{1, 0.02, 0, 0}),
		mk("Atomicity means a transaction applies fully or not at all.", 0.84, []float32{0.3, 1, 0, 0}),
		mk("Durability means committed data survives a crash.", 0.82, []float32{0.3, 0, 0, 1}),
	}
	out := buildAnswerFromSentences("what is ACID", scored, []SearxngResult{{Title: "A", URL: "https://a.example"}}, 8)
	if len(out.Facts) == 0 || out.Facts[0].Point != top || !strings.HasPrefix(out.Answer, top) {
		t.Fatalf("top-relevance sentence must open answer and facts; answer=%q facts=%+v", out.Answer, out.Facts)
	}
}

// (b3) Relevance outweighs diversity unless candidates are near-duplicates:
// a relevant sentence moderately similar to the lead (cos 0.88, e5 range) must
// beat a generic dissimilar one (cos 0.78, lower score) for the second slot.
// At the old lambda 0.7 the generic one won — the postgres-vacuum regression.
// Mutation: embedding_answer.go diversify — pass mmrLambda (0.7) instead of
// embAnswerMMRLambda to selectMMR.
func TestBuildAnswerFromSentences_RelevantBeatsGenericForSecondSlot(t *testing.T) {
	scored := []scoredSentence{
		mk("VACUUM removes dead tuples and frees their space for reuse.", 0.90, []float32{1, 0, 0, 0}),
		mk("VACUUM updates the visibility map so index-only scans can skip heap pages.", 0.88, []float32{0.88, 0.475, 0, 0}),
		mk("PostgreSQL's MVCC mechanism keeps multiple versions of a row on update.", 0.80, []float32{0.78, 0, 0.626, 0}),
		mk("Autovacuum runs these tasks in the background without manual scheduling.", 0.55, []float32{0, 0, 0, 1}),
		mk("Storage engines differ widely between database products and vendors.", 0.50, []float32{0, 1, 0, 0}),
	}
	out := buildAnswerFromSentences("what does vacuum do", scored, []SearxngResult{{Title: "A", URL: "https://a.example"}}, 8)
	if len(out.Facts) < 2 || !strings.Contains(out.Facts[1].Point, "visibility map") {
		t.Fatalf("second fact must be the relevant visibility-map sentence; facts=%+v", out.Facts)
	}
}

func mk(text string, score float32, vec []float32) scoredSentence {
	return scoredSentence{sourceSentence: sourceSentence{text: text, sourceIdx: 0}, score: score, vec: vec}
}

// (c) The off-topic filter logs each page's CE score and kept/dropped status
// with the host only, so the floor can be calibrated from prod logs.
// Mutation: pipeline_state.go onTopicSources — log
// slog.String("host", r.URL) instead of hostOf(r.URL).
func TestOnTopicSources_LogsPerPageScoreWithHostOnly(t *testing.T) {
	s, _ := extractiveFixture(t)
	s.ceRerankFulltext(context.Background(), "what is ACID in databases")

	var mu sync.Mutex
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &mu, w: &buf}, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	s.onTopicSources()

	mu.Lock()
	logs := buf.String()
	mu.Unlock()
	var perPage []string
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, "extractive off-topic page") {
			perPage = append(perPage, l)
		}
	}
	if len(perPage) != 2 {
		t.Fatalf("want one log line per page (2), got %d:\n%s", len(perPage), logs)
	}
	for _, want := range []string{"host=db.example", "kept=true", "host=chem.example", "kept=false", "ce_score=0.9", "ce_score=0.02"} {
		if !strings.Contains(strings.Join(perPage, "\n"), want) {
			t.Errorf("per-page log missing %q:\n%s", want, strings.Join(perPage, "\n"))
		}
	}
	// The db page clears the soft floor, so it must log reason=soft even
	// though the refill loop also visits it; the chem page is dropped.
	for host, wantReason := range map[string]string{"db.example": "reason=soft", "chem.example": "reason=dropped"} {
		var line string
		for _, l := range perPage {
			if strings.Contains(l, "host="+host) {
				line = l
			}
		}
		if line == "" || !strings.Contains(line, wantReason) {
			t.Errorf("per-page log for %s missing %q: %q", host, wantReason, line)
		}
	}
	if strings.Contains(logs, "https://") || strings.Contains(logs, "/acid") {
		t.Errorf("log must carry the host only, not the URL:\n%s", logs)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Dependent openers in Russian cannot lead either (English list alone left
// Russian answers opening on "Например, ..." / "Это ...").
// Mutation: embedding_answer.go:310 dependentOpenerRe — delete the Cyrillic
// alternatives `например|это|...|однако`.
func TestPinLead_RussianDependentOpenersCannotLead(t *testing.T) {
	const lead = "VACUUM удаляет мёртвые версии строк и освобождает место для повторного использования."
	for _, opener := range []string{
		"Например, если строку удалили, VACUUM вернёт её место таблице.",
		"Это происходит автоматически благодаря autovacuum в фоне.",
		"Также он обновляет карту видимости для index-only сканов.",
		"Однако блокировки таблицы при этом не требуется вовсе.",
	} {
		scored := []scoredSentence{mk(opener, 0.95, []float32{1, 0, 0, 0}), mk(lead, 0.90, []float32{0.9, 0.4, 0, 0})}
		if got := pinLead(scored)[0].text; got != lead {
			t.Errorf("opener %q must not lead; got %q", opener, got)
		}
	}
	// A self-contained Russian sentence that merely contains such a word stays eligible.
	scored := []scoredSentence{mk("Автовакуум решает это без участия администратора базы данных.", 0.95, nil), mk(lead, 0.9, nil)}
	if got := pinLead(scored)[0].text; got != scored[0].text {
		t.Errorf("self-contained sentence must stay eligible; got %q", got)
	}
}

// "Так как ..." is a subordinating conjunction, not a leaning opener, and must
// be allowed to lead; a bare "Так ..." stays dependent.
// Mutation: embedding_answer.go isDependentOpener, drop the "так как" exception -> the first case fails.
func TestPinLead_TakKakIsSelfContained(t *testing.T) {
	const lead = "VACUUM удаляет мёртвые версии строк и освобождает место для повторного использования."
	selfContained := "Так как сервер недоступен, запрос повторяется."
	dependent := []string{
		"Так что запрос повторяется.",
		"Так он повторяется.",
		"However, it retries.",
	}

	scored := []scoredSentence{mk(selfContained, 0.95, []float32{1, 0, 0, 0}), mk(lead, 0.90, []float32{0.9, 0.4, 0, 0})}
	if got := pinLead(scored)[0].text; got != selfContained {
		t.Errorf("\"Так как ...\" must stay eligible; got %q", got)
	}
	for _, opener := range dependent {
		scored := []scoredSentence{mk(opener, 0.95, []float32{1, 0, 0, 0}), mk(lead, 0.90, []float32{0.9, 0.4, 0, 0})}
		if got := pinLead(scored)[0].text; got != lead {
			t.Errorf("opener %q must not lead; got %q", opener, got)
		}
	}
}
