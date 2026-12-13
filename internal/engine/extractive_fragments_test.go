package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Regression tests for the eval cases photosynthesis-ru, oauth2-flow and
// tls-handshake. Fixtures under testdata/extractive_junk are verbatim
// prefixes of the page bodies go-search itself fetched (ox-browser /read in
// format "llm" merged by FetchURLContent, i.e. the text that reaches
// sanitizeRetrievalText in fetchPageContentsForQuery). No test touches the
// network.

const photosynthesisQuery = "как работает фотосинтез у растений"

func loadJunkFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "extractive_junk", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// pagePool runs one fixture through the production extractive path: the
// retrieval sanitiser, then the candidate pool builder.
func pagePool(t *testing.T, fixture, title, query string) []string {
	t.Helper()
	const u = "https://fixture.test/page"
	body := sanitizeRetrievalText(loadJunkFixture(t, fixture))
	pool := collectSentences(query,
		[]SearxngResult{{URL: u, Title: title}}, map[string]string{u: body})
	out := make([]string, len(pool))
	for i, s := range pool {
		out[i] = s.text
	}
	return out
}

func anyContains(pool []string, sub string) bool {
	for _, s := range pool {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func assertNoCandidateContains(t *testing.T, pool []string, subs ...string) {
	t.Helper()
	for _, sub := range subs {
		for _, s := range pool {
			if strings.Contains(s, sub) {
				t.Errorf("junk %q reached the pool in candidate: %q", sub, s)
			}
		}
	}
}

// ox-browser's llm cleanup (collapse_word_lists) replaces every long
// paragraph of a page without English function words with its first three
// words and " ... and N more". The stub heads must not be glued onto the
// next real sentence, and no dangling "[text](" link residue may survive.
func TestExtractivePool_RuWikipediaCollapsedStubs(t *testing.T) {
	pool := pagePool(t, "ru_wikipedia_photosynthesis_ox.txt", "Фотосинтез — Википедия", photosynthesisQuery)
	assertNoCandidateContains(t, pool,
		"](", "[править", "[др.-греч.]", "У подавляющего большинства",
		"Система бесхлорофилльного", "Дитер Остерхельт и", "В частности, было",
		"Фотосинтетический аппарат экстремальных", "Механизм бесхлорофилльного",
	)
	if !anyContains(pool, "Для оценки эффективности перевода энергии излучения") {
		t.Errorf("real sentence behind the stubs was lost; pool: %q", pool)
	}
	if !anyContains(pool, "При работе АТФ-синтазы энергия трансмембранного градиента") {
		t.Errorf("real list-item sentence lost; pool: %q", pool)
	}
}

// The three expected points of photosynthesis-ru must reach the candidate
// pool from the real bodies.
func TestExtractivePool_RuFactsReachPool(t *testing.T) {
	kving := pagePool(t, "ru_kving_photosynthesis_ox.txt", "Процесс фотосинтеза", photosynthesisQuery)
	ria := pagePool(t, "ru_ria_photosynthesis_ox.txt", "Что такое фотосинтез", photosynthesisQuery)
	wants := []struct {
		name string
		pool []string
		subs []string
	}{
		{"light reactions make ATP and NADPH", ria, []string{"Световая фаза", "АТФ и НАДФН"}},
		{"Calvin cycle fixes CO2 into sugars", ria, []string{"Темновая фаза — фиксация углекислого газа", "цикле Кальвина"}},
		{"light reactions feed the Calvin cycle", kving, []string{"Световые реакции на мембране тилакоида передают АТФ и НАДФН циклу Кальвина"}},
		{"oxygen from splitting water", kving, []string{"вода даёт кислород"}},
		{"oxygen is a by-product", kving, []string{"Кислород (O₂) — побочный продукт"}},
	}
	for _, w := range wants {
		found := false
		for _, s := range w.pool {
			ok := true
			for _, sub := range w.subs {
				ok = ok && strings.Contains(s, sub)
			}
			if ok {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("fact %q (%q) missing from pool: %q", w.name, w.subs, w.pool)
		}
	}
	// No candidate may be a run of glued 3-word stub heads.
	assertNoCandidateContains(t, ria, "Избыток воды, скажем,", "Раз хлорофилл потерял", "\"Темновая фаза не В цикле")
	assertNoCandidateContains(t, kving, "Основные потоки при Фотосинтез осуществляется", "Скорость фотосинтеза зависит Фотосинтез лежит в")
}

// learn.microsoft.com: the toolbar rows sit on their own lines without
// terminal punctuation and used to be glued in front of the first sentence.
func TestExtractivePool_EnglishToolbarRowsDoNotGlue(t *testing.T) {
	pool := pagePool(t, "en_learn_microsoft_oauth.txt", "Microsoft identity platform and OAuth 2.0 authorization code flow", "oauth 2.0 authorization code flow")
	assertNoCandidateContains(t, pool,
		"Table of contents", "Exit editor mode", "Ask Learn", "Reading mode",
		"Copy Markdown", "Summarize this article for me",
	)
	if !anyContains(pool, "The OAuth 2.0 authorization code grant type, or auth code flow, enables a client application") {
		t.Errorf("real lead sentence lost; pool: %q", pool)
	}
}

// encryptionconsulting.com: a bullet table of contents ran into the first
// paragraph.
func TestExtractivePool_EnglishTOCBulletsDoNotGlue(t *testing.T) {
	pool := pagePool(t, "en_encryptionconsulting_tls.txt", "What Is a TLS Handshake?", "what happens in a tls handshake")
	assertNoCandidateContains(t, pool,
		"How Encryption Consulting Helps", "Frequently Asked Questions", "Keep Every TLS Handshake Running Smoothly",
	)
	if !anyContains(pool, "A TLS handshake is the negotiation process a client and server perform") {
		t.Errorf("real lead sentence lost; pool: %q", pool)
	}
}

// authgear.com: the H1 echo sits on the line right before its paragraph,
// separated by a single newline only.
func TestExtractivePool_EnglishTitleEchoDoesNotGlue(t *testing.T) {
	pool := pagePool(t, "en_authgear_oauth.txt", "How OAuth 2.0 Works: A Developer's Guide (2026)", "how does oauth 2.0 work")
	assertNoCandidateContains(t, pool, "How OAuth 2.0 Works: A Developer's Guide")
	if !anyContains(pool, "Every time you click") {
		t.Errorf("real lead sentence lost; pool: %q", pool)
	}
}

// A bibliography list renders "Title . Publisher . 2016" with a space before
// every stop; those fragments are not statements.
func TestExtractivePool_ReferenceListFragmentsRejected(t *testing.T) {
	pool := pagePool(t, "ru_baike_references_ox.txt", "Фотосинтез", photosynthesisQuery)
	for _, s := range pool {
		if strings.HasSuffix(s, " .") {
			t.Errorf("reference fragment reached the pool: %q", s)
		}
	}
	assertNoCandidateContains(t, pool, "出版社")
}

func TestExtractiveSentences_Table(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "unterminated paragraphs are headings",
			in:   "Table of contents\n\nAsk Learn Reading mode\n\nThe grant type enables a client to obtain access to APIs.",
			want: []string{"The grant type enables a client to obtain access to APIs."},
		},
		{
			name: "hard-wrapped paragraph is one sentence",
			in:   "The handshake negotiates the cipher suite and then derives\nshared session keys for the whole connection.",
			want: []string{"The handshake negotiates the cipher suite and then derives\nshared session keys for the whole connection."},
		},
		{
			name: "Title Case heading line glued before a paragraph is dropped",
			in:   "How OAuth 2.0 Works: A Developer's Guide (2026)\nEvery time you click Sign in, OAuth 2.0 is running behind the scenes.",
			want: []string{"Every time you click Sign in, OAuth 2.0 is running behind the scenes."},
		},
		{
			// No independent heading signal: keeping a glued heading is
			// less harmful than losing the opening of a wrapped sentence.
			name: "sentence-case line glued before a paragraph is kept",
			in:   "Механизм бесхлорофилльного фотосинтеза галобактерий\nФотосинтетический аппарат этих архей является простейшим из известных.",
			want: []string{"Механизм бесхлорофилльного фотосинтеза галобактерий\nФотосинтетический аппарат этих архей является простейшим из известных."},
		},
		{
			name: "hard-wrapped sentence continuing with a proper name is kept whole",
			in:   "The authorization code flow lets\nMicrosoft applications access protected resources.",
			want: []string{"The authorization code flow lets\nMicrosoft applications access protected resources."},
		},
		{
			name: "heading marker line does not swallow the paragraph under it",
			in:   "## OAuth flow\nThe authorization code is exchanged for an access token at the token endpoint.",
			want: []string{"The authorization code is exchanged for an access token at the token endpoint."},
		},
		{
			name: "heading marker line that is itself a sentence is prose",
			in:   "### Световая фаза проходит на мембранах тилакоидов. Ее начало связано с поглощением света.\n\nПроцесс идёт в хлоропластах.",
			want: []string{"Световая фаза проходит на мембранах тилакоидов.", "Ее начало связано с поглощением света.", "Процесс идёт в хлоропластах."},
		},
		{
			name: "truncated tail is dropped",
			in:   "Фотосинтез идёт в хлоропластах клеток листа. Именно благодаря этой",
			want: []string{"Фотосинтез идёт в хлоропластах клеток листа."},
		},
		{
			name: "list items: terminated kept, labels and lead-in dropped",
			in:   "Основные типы приложений:\n\n* Single-page web application (SPA)\n* Фотосинтез превращает свет в химическую энергию;\n* Кислород выделяется при расщеплении воды.",
			// The bullet marker stays; cleanCandidate strips it.
			want: []string{"* Фотосинтез превращает свет в химическую энергию;", "* Кислород выделяется при расщеплении воды."},
		},
		{
			name: "footnote marker after the stop still ends the sentence",
			in:   "Кислород выделяется при фотолизе воды.[1]",
			want: []string{"Кислород выделяется при фотолизе воды.[1]"},
		},
		{
			name: "space before the stop is reference residue",
			in:   "Что такое фотосинтез и как он происходит .",
			want: nil,
		},
	}
	for _, c := range cases {
		got := extractiveSentences(c.in)
		if strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("%s:\n got  %q\n want %q", c.name, got, c.want)
		}
	}
}

// The ox "... and N more" stub tail is removed without eating the blank
// line after it: that blank line is the paragraph boundary the block
// splitter needs. (Excerpt of the ru.wikipedia fixture.)
func TestSanitizeRetrievalText_StubTailKeepsParagraphBreak(t *testing.T) {
	in := "Фотоси́нтез (от [др.-греч.](https://ru.wikipedia.org/wiki/Древнегреческий_язык ... and 85 more\n\n" +
		"Для оценки эффективности перевода энергии излучения используются различные коэффициенты."
	out := sanitizeRetrievalText(in)
	if !strings.Contains(out, "\n\nДля оценки") {
		t.Errorf("paragraph break after the stub tail was eaten: %q", out)
	}
}
