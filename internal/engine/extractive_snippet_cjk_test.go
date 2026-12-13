package engine

import (
	"strings"
	"testing"
)

// A search snippet has no layout and usually no final stop. When a page has
// no fetched body collectSentences falls back to the snippet, and the
// terminal-punctuation rule of the body path must not apply to it: an
// all-snippet result set would otherwise produce an empty pool.
func TestCollectSentences_SnippetFallbackKeepsUnterminated(t *testing.T) {
	results := []SearxngResult{
		{URL: "https://a.test/1", Title: "Photosynthesis", Content: "Photosynthesis converts light energy into chemical energy stored in glucose"},
		{URL: "https://b.test/2", Title: "Фотосинтез", Content: "Фотосинтез преобразует энергию света в химическую энергию органических веществ"},
	}
	pool := collectSentences("how does photosynthesis work", results, map[string]string{})
	var texts []string
	for _, s := range pool {
		texts = append(texts, s.text)
	}
	for _, want := range []string{"Photosynthesis converts light energy", "Фотосинтез преобразует энергию света"} {
		if !anyContains(texts, want) {
			t.Errorf("snippet %q missing from pool: %q", want, texts)
		}
	}
}

// Bullets that carry a complete clause but no final stop (authgear's
// summary list) are facts; labels and the lead-in are not.
func TestExtractivePool_UnpunctuatedBulletFacts(t *testing.T) {
	pool := pagePool(t, "en_authgear_summary_bullets.txt", "How OAuth 2.0 Works", "how does oauth 2.0 work")
	for _, want := range []string{
		"OAuth 2.0 delegates access — users grant apps permission to act on their behalf without sharing passwords",
		"The Authorization Code + PKCE flow is the correct choice for almost all user-facing apps in 2026",
		"Access tokens are short-lived; refresh tokens let you get new ones silently",
		"OAuth 2.0 handles authorization; add OIDC",
	} {
		if !anyContains(pool, want) {
			t.Errorf("bullet fact %q missing from pool: %q", want, pool)
		}
	}
	assertNoCandidateContains(t, pool, "Here’s what you need to remember")

	// Labels from the learn.microsoft.com list stay out.
	learn := pagePool(t, "en_learn_microsoft_oauth.txt", "OAuth", "oauth 2.0 authorization code flow")
	assertNoCandidateContains(t, learn, "Single-page web application (SPA)", "Desktop and mobile apps")
}

func TestIsListFact(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"* OAuth 2.0 delegates access — users grant apps permission to act on their behalf", true},
		{"* Access tokens are short-lived; refresh tokens let you get new ones silently", true},
		{"* Single-page web application (SPA)", false},
		{"2. Compute public key `A = a * G`", false},
		{"1. Освещение (1) Влияние интенсивности света на фотосинтез", false},
		{"- Читайте также Транспорт веществ в растениях: transport-veschestv-v-rasteniyah.html", false},
		{"- OAuth 2.0 Authorization flows built on TLS →: /security/oauth2/", false},
		{"* Apps using the auth code flow acquire tokens in these types of apps include the following:", false},
		// The TOC bullets of en_encryptionconsulting_tls.txt ("* How Encryption
		// Consulting Helps", "* What is a TLS Handshake Failure…") are the nav-label
		// format; a punctuation-free 8+ word label of that shape is not a fact.
		{"* How Encryption Consulting Helps Teams Secure TLS Handshakes", false},
		// Sentence-case 8+ word clause: the Title Case rule must not touch it.
		{"* Refresh tokens let clients obtain new access tokens without prompting the user again", true},
	}
	for _, c := range cases {
		if got := isListFact(c.in); got != c.want {
			t.Errorf("isListFact(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// A Chinese paragraph holds several sentences ended by 。 with no ASCII ". ";
// they must become separate candidates.
func TestExtractivePool_ChineseParagraphSplitsOnFullWidthStops(t *testing.T) {
	pool := pagePool(t, "zh_wikipedia_photosynthesis_ox.txt", "光合作用", "光合作用是什么")
	var second string
	for _, s := range pool {
		if strings.Contains(s, "通俗意义上的") {
			second = s
		}
	}
	if second == "" {
		t.Fatalf("second sentence of the lead paragraph missing from pool: %q", pool)
	}
	if strings.Contains(second, "光合作用也称光能合成") || strings.Contains(second, "生物过程") {
		t.Errorf("two 。-terminated sentences were fused into one candidate: %q", second)
	}
	if !anyContains(pool, "光合作用也称光能合成") {
		t.Errorf("first sentence of the lead paragraph missing from pool: %q", pool)
	}
	if !anyContains(pool, "1941年，美国的鲁宾") {
		t.Errorf("history bullet missing from pool: %q", pool)
	}
}

func TestExtractiveSentences_CJKTerminators(t *testing.T) {
	in := "光合作用是生物利用光能合成有机物的过程。它在叶绿体中进行，并且释放氧气！植物如何吸收二氧化碳？"
	got := extractiveSentences(in)
	if len(got) != 3 {
		t.Fatalf("want 3 sentences, got %d: %q", len(got), got)
	}
	// A full-width question is rejected like an ASCII one.
	if c := cleanCandidate(got[2], ""); c != "" {
		t.Errorf("full-width question survived cleanCandidate: %q", c)
	}
	if c := cleanCandidate(got[0], ""); c == "" {
		t.Errorf("full-width statement was rejected: %q", got[0])
	}
}

// cjkTerminatorRe keeps the closing quote/bracket with the sentence, so a
// question reaches isProse as "…？」"; closers must not hide the question mark.
func TestIsProse_QuestionBehindClosers(t *testing.T) {
	questions := []string{
		"植物如何吸收二氧化碳？」",
		"植物如何吸收二氧化碳？）",
		`"Почему возникает ошибка при компиляции программы?"`,
		"«Почему возникает ошибка при компиляции программы?»",
		"(Почему возникает ошибка при компиляции программы?)",
		"Почему возникает ошибка при компиляции программы?",
	}
	for _, q := range questions {
		if isProse(q) {
			t.Errorf("question accepted as prose: %q", q)
		}
	}
	statements := []string{
		"植物通过气孔吸收二氧化碳。」",
		`"Фотосинтез идёт в хлоропластах клеток листа."`,
	}
	for _, s := range statements {
		if !isProse(s) {
			t.Errorf("statement rejected as prose: %q", s)
		}
	}
}

// ria.ru marks whole paragraphs as "###" headings. Those lines hold the
// light/dark-phase facts, and the paragraph under a heading must not be
// dragged into the heading's block and dropped with it.
func TestExtractivePool_RuHeadingParagraphsReachPool(t *testing.T) {
	pool := pagePool(t, "ru_ria_photosynthesis_ox.txt", "Что такое фотосинтез", photosynthesisQuery)
	for _, want := range []string{
		"Световая фаза проходит на мембранах тилакоидов хлоропластов.",
		"Ее начало связано с поглощением света хлорофиллом и другими пигментами.",
		"Темновая фаза связана прежде всего с циклом Кальвина.",
		"Она проходит в строме хлоропласта и непосредственно не требует поглощения фотонов на каждом этапе.",
		"Таким образом, световая фаза выполняет главную энергетическую задачу",
	} {
		if !anyContains(pool, want) {
			t.Errorf("sentence %q missing from pool: %q", want, pool)
		}
	}
	// A pure title heading stays out.
	assertNoCandidateContains(t, pool, "Как происходит фотосинтез")
}
