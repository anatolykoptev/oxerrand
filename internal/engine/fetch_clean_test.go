package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/extract"
	"github.com/anatolykoptev/go-engine/fetch"
	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

func TestStripLLMFurniture_RemovesHeaderLinksAndStructuredData(t *testing.T) {
	llm := "> URL: https://example.com/article\n" +
		"> Title: Some Article\n" +
		"> Description: about things\n" +
		"> Author: Jane\n" +
		"> Published: 2026-10-03T12:00:00.283Z\n" +
		"> Site: Example\n" +
		"> Language: en\n" +
		"\n" +
		"The cookie-based DoS mitigation system defends against resource exhaustion.\n" +
		"Second paragraph of real prose.\n" +
		"\n## Links\n" +
		"- Docs: https://example.com/docs\n" +
		"- More: https://example.com/more\n" +
		"\n## Structured Data\n\n```json\n{\"@type\":\"Article\"}\n```"

	got := stripLLMFurniture(llm)
	if strings.Contains(got, "> URL") || strings.Contains(got, "> Site") || strings.Contains(got, "283Z") {
		t.Fatalf("metadata header survived: %q", got)
	}
	if strings.Contains(got, "## Links") || strings.Contains(got, "example.com/docs") {
		t.Fatalf("links footer survived: %q", got)
	}
	if strings.Contains(got, "Structured Data") || strings.Contains(got, "@type") {
		t.Fatalf("structured data section survived: %q", got)
	}
	if !strings.Contains(got, "cookie-based DoS mitigation") || !strings.Contains(got, "Second paragraph") {
		t.Fatalf("real content lost: %q", got)
	}
}

func TestStripLLMFurniture_PartialHeader(t *testing.T) {
	// Header may omit empty fields — any contiguous leading `> ` block goes.
	llm := "> URL: https://x.io/p\n> Length: 42\n\nReal body."
	got := stripLLMFurniture(llm)
	if !strings.HasPrefix(got, "Real body.") {
		t.Fatalf("expected body first, got: %q", got)
	}
}

func TestStripLLMFurniture_LegitLinksHeadingKept(t *testing.T) {
	// An article genuinely titled "## Links" with prose (not "- " items)
	// after it is content, not the llm footer.
	doc := "Intro paragraph.\n\n## Links\n\nProse about hyperlinks in general."
	got := stripLLMFurniture(doc)
	if !strings.Contains(got, "## Links") || !strings.Contains(got, "Prose about hyperlinks") {
		t.Fatalf("legit heading section dropped: %q", got)
	}
}

func TestStripLLMFurniture_LinksListWithMoreProseKept(t *testing.T) {
	// A real article can have a "## Links" heading followed by an actual
	// list AND then more article text — the footer cut must not fire
	// because content continues after the list.
	doc := "Body.\n\n## Links\n- First: https://a.io\n- Second: https://b.io\n\nMore article text follows."
	got := stripLLMFurniture(doc)
	if !strings.Contains(got, "More article text follows") {
		t.Fatalf("article tail truncated: %q", got)
	}
}

// A link destination carrying a quoted title or parens must not leak a
// "resource.)"-style remnant after the strip.
func TestSanitizeRetrievalText_LinkTitleAndBareURL(t *testing.T) {
	in := `Read [resource](https://a.io/x "title") and [deep](https://a.io/f(x)y) now. See https://dev.to/post-1 or k8s.guide/path/page for more.`
	got := sanitizeRetrievalText(in)
	for _, bad := range []string{"a.io", "dev.to", "k8s.guide", `")`} {
		if strings.Contains(got, bad) {
			t.Fatalf("remnant %q kept: %q", bad, got)
		}
	}
	if !strings.Contains(got, "resource") || !strings.Contains(got, "deep") {
		t.Fatalf("link text lost: %q", got)
	}
}

func TestSanitizeRetrievalText_MetaPrefixStripped(t *testing.T) {
	// The "[... | Lang: en]" prefix FetchURLContent prepends is kept in the
	// cache for web_url_read but must not reach retrieval consumers.
	in := "[Published: 2026-07-21T10:25:12Z | Lang: en]\n# Real heading\nBody text."
	got := sanitizeRetrievalText(in)
	if strings.Contains(got, "Lang: en") || strings.Contains(got, "Published:") {
		t.Fatalf("metaPrefix leaked into retrieval text: %q", got)
	}
	if !strings.Contains(got, "# Real heading") || !strings.Contains(got, "Body text.") {
		t.Fatalf("content lost: %q", got)
	}
	// A bracket line that is NOT the meta grammar stays — e.g. a real
	// leading "[note]" would only be eaten if it named a meta key.
	keep := "[draft] Body text."
	if sanitizeRetrievalText(keep) != keep {
		t.Fatalf("non-meta bracket line stripped: %q", sanitizeRetrievalText(keep))
	}
}

func TestSanitizeRetrievalText_MarkdownEscapes(t *testing.T) {
	in := `effective\_cache\_size and random\_page\_cost decide index-vs-seq-scan. C:\new\dir stays.`
	got := sanitizeRetrievalText(in)
	if strings.Contains(got, `\_`) {
		t.Fatalf("markdown escape leaked: %q", got)
	}
	if !strings.Contains(got, "effective_cache_size") {
		t.Fatalf("identifier lost: %q", got)
	}
	if !strings.Contains(got, `C:\new\dir`) {
		t.Fatalf("non-escape backslash eaten: %q", got)
	}
}

func TestSanitizeSnippetText_HTMLFurniture(t *testing.T) {
	in := `work_mem <strong>PostgreSQL</strong>&nbsp;… После выполнения <strong>настройка</strong>`
	got := sanitizeSnippetText(in)
	for _, bad := range []string{"<strong>", "&nbsp", "&lt;"} {
		if strings.Contains(got, bad) {
			t.Fatalf("HTML furniture %q leaked: %q", bad, got)
		}
	}
	if !strings.Contains(got, "PostgreSQL") || !strings.Contains(got, "настройка") {
		t.Fatalf("snippet text lost: %q", got)
	}
}

func TestSanitizeRetrievalText_GenericCodeKept(t *testing.T) {
	// Fetched content legitimately carries <T> code — only the snippet
	// path strips tags, sanitizeRetrievalText must leave them alone.
	in := "Use Vec<String> or check a < b && c > d."
	if got := sanitizeRetrievalText(in); !strings.Contains(got, "Vec<String>") {
		t.Fatalf("code generic eaten: %q", got)
	}
}

func TestStripLLMFurniture_PlainLinkListAtEndKept(t *testing.T) {
	// An article ending in a real "## Links" bullet list — plain items,
	// not the "- label: url" footer grammar — is content, not furniture.
	doc := "Body.\n\n## Links\n- The reference manual\n- A related tutorial\n"
	got := stripLLMFurniture(doc)
	if !strings.Contains(got, "The reference manual") {
		t.Fatalf("genuine end-of-article links section dropped: %q", got)
	}
}

func TestStripLLMFurniture_LeadingBlockquoteKept(t *testing.T) {
	// A genuine opening Markdown blockquote is not the ox envelope —
	// only `> Key: ` metadata lines are stripped.
	doc := "> To be or not to be, that is the question.\n> — Shakespeare\n\nArticle body."
	got := stripLLMFurniture(doc)
	if !strings.Contains(got, "Shakespeare") {
		t.Fatalf("leading blockquote dropped: %q", got)
	}
}

func TestStripLLMFurniture_NoFurniture(t *testing.T) {
	doc := "Plain trafilatura output.\n\n> A legit blockquote mid-article stays."
	got := stripLLMFurniture(doc)
	if got != doc {
		t.Fatalf("content without furniture changed:\n got %q\nwant %q", got, doc)
	}
}

func TestCollapseBlankRuns(t *testing.T) {
	in := "First paragraph.\n                      \n                      \n                        \n\nSecond paragraph.\n\n\n\n\nThird."
	got := collapseBlankRuns(in)
	if strings.Contains(got, "\n   ") {
		t.Fatalf("whitespace-art survived: %q", got)
	}
	if !strings.Contains(got, "paragraph.\n\nSecond") || !strings.Contains(got, "Second paragraph.\n\nThird") {
		t.Fatalf("paragraph breaks mangled: %q", got)
	}
}

func TestSanitizeFetchedText_TrafilaturaUnchanged(t *testing.T) {
	doc := "Shared buffers should be 25% of RAM.\n\nEffective cache size is 50-75%."
	if got := sanitizeFetchedText(doc); got != doc {
		t.Fatalf("clean text modified: %q", got)
	}
}

// Integration: the mock ox-browser returns a format:"llm" body; the merged
// result must carry the compact metaPrefix, not the `> ` header or footers.
func TestFetchURLContent_LLMFurnitureStripped(t *testing.T) {
	origCirc := oxCirc
	origCfg := cfg
	origHTTP := httpClient
	origReg := reg
	origProxy := fetcherProxy
	origExtractor := extractorInst
	origCache := cacheInst
	t.Cleanup(func() {
		oxCirc = origCirc
		cfg = origCfg
		httpClient = origHTTP
		reg = origReg
		fetcherProxy = origProxy
		extractorInst = origExtractor
		cacheInst = origCache
	})
	reg = kitmetrics.NewRegistry()
	httpClient = &http.Client{Timeout: 10 * time.Second}
	cacheInst = nil

	htmlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!DOCTYPE html><html><body><article><p>x</p></article></body></html>`))
	}))
	defer htmlSrv.Close()

	llmBody := "> URL: " + htmlSrv.URL + "/article\n" +
		"> Title: Deep Dive\n" +
		"> Site: Example\n" +
		"\n" +
		"This is a long clean ox-browser extraction with enough real prose to " +
		"outweigh the trivial trafilatura output from the mock HTML page.\n" +
		"\n## Links\n- Home: https://example.com/\n" +
		"\n## Structured Data\n\n```json\n{}\n```"
	oxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"title":        "Deep Dive",
			"content":      llmBody,
			"published_at": "2026-10-03",
			"language":     "en",
		})
	}))
	defer oxSrv.Close()

	cfg.OxBrowserURL = oxSrv.URL
	cfg.FetchTimeout = 10 * time.Second
	withTestOxCircuit(t, 30*time.Second, 5*time.Second, 5, nil, 0, 0)

	fetcherProxy = fetch.New(fetch.WithTimeout(10*time.Second), fetch.WithTestNetwork(t, htmlSrv.Listener.Addr().String()))
	extractorInst = extract.New(
		extract.WithMaxContentLen(6000),
		extract.WithFormat(extract.FormatMarkdown),
	)

	_, content, err := FetchURLContent(context.Background(), "http://"+fixtureHost+"/article")
	if err != nil {
		t.Fatalf("FetchURLContent: %v", err)
	}
	if strings.Contains(content, "> URL") || strings.Contains(content, "> Site") {
		t.Fatalf("llm metadata header leaked into fetched content: %q", content)
	}
	if strings.Contains(content, "## Links") || strings.Contains(content, "Structured Data") {
		t.Fatalf("llm tail sections leaked into fetched content: %q", content)
	}
	if !strings.Contains(content, "Published: 2026-10-03") {
		t.Fatalf("compact metaPrefix missing: %q", content)
	}
	if !strings.Contains(content, "long clean ox-browser extraction") {
		t.Fatalf("real body lost: %q", content)
	}
}

// TestSanitizeRetrievalText_ExtractionFurniture covers the structural
// wiki/markdown artifacts observed in production facts (#287): zero-width
// runs, cite_note superscript anchors, table separator rows, wiki banner
// lines, ISO-date stamps, template-namespace sections, and the
// references/citations tail.
func TestSanitizeRetrievalText_ExtractionFurniture(t *testing.T) {
	in := "Башшор ибни Бурд[[1]](#cite_note-_5e73) — персидский поэт.\u200b\u200c\n" +
		"Мавод аз Википедиа — донишномаи озод\n" +
		"Посетено на 2021-03-18.\n" +
		"<!--THE END-->\n" +
		"Шаблон:Бурд style= background: #98FB98; color: black; vertical-align: middle; class= yes table-yes2 |\n" +
		"## Шаблон:Бурд\n\n- Afrikaans\n- Alemannisch\n- العربية\n- English\n\n" +
		"## Жизнь\n\nНастоящий текст статьи о поэте.\n\n" +
		"| Кол | Знач |\n| --- | --- |\n| a | b |\n\n" +
		"## Примечания\n\n1. Источник раз\n2. Источник два\n"
	out := sanitizeRetrievalText(in)
	for _, bad := range []string{
		"cite_note", "[1]", "\u200b", "Википедиа", "Посетено", "<!--",
		"Шаблон:", "Afrikaans", "Alemannisch", "---", "Примечания", "Источник",
		"background:", "style=", "class=", "vertical-align",
	} {
		if strings.Contains(out, bad) {
			t.Errorf("furniture %q survived in: %q", bad, out)
		}
	}
	for _, good := range []string{"Башшор ибни Бурд — персидский поэт", "Жизнь", "Настоящий текст", "| a | b |"} {
		if !strings.Contains(out, good) {
			t.Errorf("content %q lost from: %q", good, out)
		}
	}
}

// TestSanitizeRetrievalText_FurnitureGuards — legitimate content must
// survive: a real data table (only the separator row drops), a prose
// mention of Wikipedia, a numbered list in the first third, a "---"
// thematic break.
func TestSanitizeRetrievalText_FurnitureGuards(t *testing.T) {
	in := "01. Шаг первый\n02. Шаг второй\n03. Шаг третий\n04. Шаг четвёртый\n" +
		"Как отмечает Wikipedia в своих правилах, статьи редактируют добровольцы — это длинное прозаическое предложение.\n\n" +
		"Задаём width = 30 и height = 12 для блока, это простые вычисления.\n" +
		"В HTML пишут style=\"color: red\" внутри тега напрямую.\n" +
		"Сводная таблица:\n| Метрика | Значение |\n| --- | --- |\n| p99 | 42 ms |\n\n" +
		"---\n\nФинальный абзац текста статьи про базы данных и память."
	out := sanitizeRetrievalText(in)
	for _, good := range []string{"01. Шаг первый", "отмечает Wikipedia", "width = 30", "style=\"color", "| Метрика | Значение |", "| p99 | 42 ms |", "Финальный абзац"} {
		if !strings.Contains(out, good) {
			t.Errorf("legit content %q lost from: %q", good, out)
		}
	}
	if strings.Contains(out, "| --- |") {
		t.Errorf("table separator row survived: %q", out)
	}
}

// TestSanitizeRetrievalText_ReflistTail — a zero-padded "01." list past
// the first third is a headingless references tail (Aura's trick).
func TestSanitizeRetrievalText_ReflistTail(t *testing.T) {
	in := strings.Repeat("Текст статьи про базы данных и настройку памяти. ", 20) +
		"\n01. Первый источник\n02. Второй источник\n03. Третий\n"
	out := sanitizeRetrievalText(in)
	if strings.Contains(out, "источник") {
		t.Errorf("reflist tail survived: %q", out)
	}
}

// TestSanitizeFetchedText_InvisibleAndCite — zero-width chars, HTML
// comments and cite anchors die at the fetched (cache/url_read) level.
func TestSanitizeFetchedText_InvisibleAndCite(t *testing.T) {
	in := "Текст\u200b слово\ufeff продолжение\n<!--THE END-->\nСсылка[1](#cite_note-1) в тексте\n"
	out := sanitizeFetchedText(in)
	for _, bad := range []string{"\u200b", "\ufeff", "<!--", "cite_note", "[1]"} {
		if strings.Contains(out, bad) {
			t.Errorf("furniture %q survived fetched-level strip: %q", bad, out)
		}
	}
	if !strings.Contains(out, "Текст слово продолжение") || !strings.Contains(out, "Ссылка в тексте") {
		t.Errorf("content lost: %q", out)
	}
}

// TestSanitizeRetrievalText_SocialFurniture covers the residual classes
// from #290: VK-style engagement counters (every word a like/share UI
// term, the rest digits/emoji) and orphan table rows — a pipe-row run
// whose header and separator were cut away at the chunk boundary.
func TestSanitizeRetrievalText_SocialFurniture(t *testing.T) {
	in := "Башшор ибни Бурд — персидский поэт и автор газелей.\n" +
		"🏞 Лайк Показать список поделившихся 45 4\n" +
		"👍 Like Share Repost 12 3\n" +
		"Полный текст статьи продолжается дальше.\n" +
		"| Башшор ибни Бурд |\n| ар.\n" +
		"Ещё один абзац настоящего текста про поэзию."
	out := sanitizeRetrievalText(in)
	for _, bad := range []string{"Лайк", "поделившихся", "Repost", "| Башшор", "| ар."} {
		if strings.Contains(out, bad) {
			t.Errorf("furniture %q survived: %q", bad, out)
		}
	}
	for _, good := range []string{"персидский поэт", "продолжается дальше", "настоящего текста"} {
		if !strings.Contains(out, good) {
			t.Errorf("content %q lost from: %q", good, out)
		}
	}
}

// TestSanitizeRetrievalText_SocialFurnitureGuards — prose that mentions
// engagement verbs must survive: the gate is every-word-is-UI-vocab,
// not mere presence.
func TestSanitizeRetrievalText_SocialFurnitureGuards(t *testing.T) {
	in := "Комментарии к статье закрыты модератором после жалоб.\n" +
		"I like this approach and will share it with the team.\n" +
		"Как набрать followers: публикуйте контент и общайтесь с аудиторией.\n" +
		"Аккаунт получил 1.5K followers и 300 comments за неделю.\n" +
		"Поделиться результатами можно через форму обратной связи.\n" +
		"Реальная таблица:\n| Метрика | Значение |\n| --- | --- |\n| p99 | 42 ms |\n" +
		"---\nФинальный абзац."
	out := sanitizeRetrievalText(in)
	for _, good := range []string{
		"Комментарии к статье", "like this approach", "Поделиться результатами",
		"набрать followers", "1.5K followers", "300 comments",
		"| Метрика | Значение |", "| p99 | 42 ms |", "Финальный абзац",
	} {
		if !strings.Contains(out, good) {
			t.Errorf("legit content %q lost from: %q", good, out)
		}
	}
	if strings.Contains(out, "| --- |") {
		t.Errorf("separator row survived: %q", out)
	}
}

// TestSanitizeRetrievalText_ResidualFurniture covers #293: escaped-tag
// runs (tracking-pixel markup rendered as text), pure nav-link lines,
// and an extractor double-emitting the page title at body start.
func TestSanitizeRetrievalText_ResidualFurniture(t *testing.T) {
	in := "Вводный абзац про датского актёра и его роли.\n" +
		"[Официальный магазин](https://shop.x/f) [Поддержка](https://shop.x/s) [Политика конфиденциальности](https://shop.x/p) [Инструкция](https://shop.x/i) [ru](https://shop.x/ru)\n" +
		"Товары загружаются &lt;div&gt;&lt;img src=\"https://t/x\" style=\"position:absolute;left:-9999px\" alt=\"\"/&gt;&lt;/div&gt;\n" +
		"Ларс Миккельсен - актёр - биография, фото, лучшие фильмы и сериалы Ларс Миккельсен - актёр - биография, фото, лучшие фильмы и сериалы\n" +
		"Ещё один настоящий абзац статьи про актёра и карьеру в кино."
	out := sanitizeRetrievalText(in)
	for _, bad := range []string{"&lt;", "Официальный магазин", "Поддержка", "Инструкция"} {
		if strings.Contains(out, bad) {
			t.Errorf("furniture %q survived: %q", bad, out)
		}
	}
	title := "Ларс Миккельсен - актёр - биография, фото, лучшие фильмы и сериалы"
	if strings.Count(out, title) != 1 {
		t.Errorf("title dup not collapsed: %q", out)
	}
	for _, good := range []string{"Вводный абзац", "Товары загружаются", "настоящий абзац"} {
		if !strings.Contains(out, good) {
			t.Errorf("content %q lost from: %q", good, out)
		}
	}
}

// TestSanitizeRetrievalText_ResidualGuards — the same detectors must not
// touch prose: an HTML-escaping tutorial pair, a sentence with inline
// links, and a short verbatim repeat all survive.
func TestSanitizeRetrievalText_ResidualGuards(t *testing.T) {
	in := "Чтобы показать тег в тексте, пишут &lt;div&gt;&lt;/div&gt; — экранирование.\n" +
		"Подробности в [RFC 1234](https://x/1), [RFC 5678](https://x/2) и [документации](https://x/3) ниже.\n" +
		"Ура! Ура! Праздник наконец наступил для всех героев."
	out := sanitizeRetrievalText(in)
	if !strings.Contains(out, "&lt;div&gt;&lt;/div&gt;") {
		t.Errorf("escaped tutorial tags stripped: %q", out)
	}
	if !strings.Contains(out, "Подробности в RFC 1234") ||
		!strings.Contains(out, "Праздник наконец наступил") {
		t.Errorf("legit content lost: %q", out)
	}
}

// TestSanitizeRetrievalText_PlatformChrome — video-platform player
// chrome (rutube/dzen): glued buttons, subscriber counts, view-age
// stamps, "в топ" rows, bare rating badges. Observed live on
// v1.13.0-2 in a rutube fact.
func TestSanitizeRetrievalText_PlatformChrome(t *testing.T) {
	in := "Кожух для резки и штробления на болгарку.\n" +
		"92 подписчика Подписаться\n" +
		"12+ 12+\n" +
		"14 просмотров 3 месяца назад\n" +
		"Смотреть позжеПоделитьсяПожаловатьсяНарушение авторских прав\n" +
		"В топ В топ\n" +
		"Обзор и мнение Дмитрия Павлова."
	out := sanitizeRetrievalText(in)
	for _, bad := range []string{
		"подписчика", "Подписаться", "12+", "просмотров",
		"Смотреть", "Пожаловаться", "авторских", "В топ",
	} {
		if strings.Contains(out, bad) {
			t.Errorf("platform chrome %q survived: %q", bad, out)
		}
	}
	for _, good := range []string{"Кожух для резки", "Обзор и мнение Дмитрия Павлова"} {
		if !strings.Contains(out, good) {
			t.Errorf("content %q lost from: %q", good, out)
		}
	}
}

// TestSanitizeRetrievalText_LanguageFree — the structural detectors
// need no vocabulary: a link-dense line whose residue has letters (the
// letterless-residue rule misses it, density 0.83 catches it), a
// verbatim-repeated UI label in a language with no vocab entry, and a
// link-farm section under a non-template heading.
func TestSanitizeRetrievalText_LanguageFree(t *testing.T) {
	in := "Dokumentacijos turinys čia.\n" +
		"[Партнёрская программа и условия использования платформы](https://x) — подробнее\n" +
		"Zurück\n" +
		"Tikras tekstas apie paieškos sistemas ir jų veikimą.\n" +
		"Zurück\n" +
		"Dar viena tikra pastraipa su turiniu.\n" +
		"Zurück\n" +
		"## Pasirinktys\n" +
		"- [Vienas](https://a/1)\n" +
		"- [Antra](https://b/2)\n" +
		"## Tikras skyrius\n" +
		"Turinys su tikru tekstu apie straipsnį."
	out := sanitizeRetrievalText(in)
	for _, bad := range []string{
		"Партнёрская", "Zurück", "Pasirinktys", "Vienas", "Antra",
	} {
		if strings.Contains(out, bad) {
			t.Errorf("language-free furniture %q survived: %q", bad, out)
		}
	}
	for _, good := range []string{
		"Dokumentacijos turinys", "Tikras tekstas",
		"Dar viena tikra", "Tikras skyrius", "Turinys su tikru",
	} {
		if !strings.Contains(out, good) {
			t.Errorf("content %q lost from: %q", good, out)
		}
	}
}

// TestSanitizeRetrievalText_GermanWikiResidue — vocab additions from a
// live de.wikipedia probe: the German site banner (enzyklo stem) and
// collapsed interlanguage-list tails "and N more" / "und N weitere".
func TestSanitizeRetrievalText_GermanWikiResidue(t *testing.T) {
	in := "Einleitung zum Konzentrationslager-Thema.\n" +
		"aus Wikipedia, der freien Enzyklopädie\n" +
		"and 24 more\n" +
		"und 51 weitere\n" +
		"Während der Novemberpogrome wurden Tausende verhaftet.\n" +
		"Es wird angenommen, ... and 107 more\n" +
		"Zunächst wurde von … and 51 more\n" +
		"ISBN 978-3-406-52966-5.\n" +
		"Der Band behandelt die frühen Lager ausführlich.\n" +
		"## Literatur\n" +
		"Frühe Lager, Dachau, Emslandlager. ISBN 3-406-52964-X."
	out := sanitizeRetrievalText(in)
	for _, bad := range []string{
		"Enzyklopädie", "and 24 more", "weitere", "107 more",
		"51 more", "ISBN 978-3-406-52966-5", "Literatur", "Emslandlager",
	} {
		if strings.Contains(out, bad) {
			t.Errorf("furniture %q survived: %q", bad, out)
		}
	}
	for _, good := range []string{
		"Einleitung zum", "Novemberpogrome wurden",
		"Es wird angenommen", "Zunächst wurde von",
		"Der Band behandelt die frühen Lager",
	} {
		if !strings.Contains(out, good) {
			t.Errorf("content %q lost from: %q", good, out)
		}
	}
}

// TestSanitizeRetrievalText_LanguageFreeGuards — the language-free
// detectors must not touch prose: an inline-citation sentence (density
// 0.52 < 0.8), a punctuated refrain repeated 3×, a repeated bullet item,
// and a heading whose body is prose all survive.
func TestSanitizeRetrievalText_LanguageFreeGuards(t *testing.T) {
	in := "Подробности в [RFC 1234](https://x/1), [RFC 5678](https://x/2) и [документации](https://x/3) ниже.\n" +
		"И мы пойдём!\n" +
		"Купить: хлеб и молоко.\n" +
		"И мы пойдём!\n" +
		"Ещё один абзац.\n" +
		"И мы пойдём!\n" +
		"- хлеб\n- хлеб\n- хлеб\n" +
		"## Skaičiai\n" +
		"Turinys be nuorodų — tik tekstas apie skaičius ir matavimus."
	out := sanitizeRetrievalText(in)
	for _, good := range []string{
		"Подробности в RFC 1234", "И мы пойдём!",
		"хлеб", "Skaičiai", "Turinys be nuorodų",
	} {
		if !strings.Contains(out, good) {
			t.Errorf("legit content %q lost from: %q", good, out)
		}
	}
}

// TestFurnitureVocab_ShippedJSONParses guards drift between
// configs/furniture-vocab.json and the Go loader: the shipped file must
// unmarshal into furnitureVocabFile, carry non-empty lists, and compile
// into working detectors.
func TestFurnitureVocab_ShippedJSONParses(t *testing.T) {
	data, err := os.ReadFile("../../configs/furniture-vocab.json")
	if err != nil {
		t.Fatalf("read shipped vocab: %v", err)
	}
	var f furnitureVocabFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatalf("shipped vocab JSON invalid: %v", err)
	}
	lists := map[string][]string{
		"engagement_words":    f.EngagementWords,
		"wiki_project_words":  f.WikiProjectWords,
		"encyclopedia_words":  f.EncyclopediaWords,
		"html_attr_words":     f.HTMLAttrWords,
		"template_namespaces": f.TemplateNamespaces,
		"references_headings": f.ReferencesHeadings,
	}
	for name, list := range lists {
		if len(list) == 0 {
			t.Errorf("shipped list %q is empty", name)
		}
	}
	v := resolveFurnitureVocab(&f)
	if !v.templateRe.MatchString("## Шаблон:Тест") ||
		!v.referencesRe.MatchString("## Примечания") {
		t.Fatalf("compiled detectors broken on shipped vocab")
	}
}

func TestSanitizeRetrievalText_BlogChrome(t *testing.T) {
	in := `September 30, 2026 5 min read
mohamed-elsaadouni2026-08-096 min readrate-limitsapisecurity
Featured image — Rate Limiting comparison
Token bucket permits bursts up to bucket capacity while refilling at a fixed rate.
On May 1, 2026 the regulation entered into force across the union.`
	got := sanitizeRetrievalText(in)
	for _, bad := range []string{"min read", "Featured image", "September 30"} {
		if strings.Contains(got, bad) {
			t.Fatalf("blog chrome %q kept: %q", bad, got)
		}
	}
	if !strings.Contains(got, "Token bucket permits bursts") {
		t.Fatalf("prose lost: %q", got)
	}
	// A real sentence starting with a date survives — it continues past the
	// byline length bound.
	if !strings.Contains(got, "regulation entered into force") {
		t.Fatalf("date-led prose dropped: %q", got)
	}
}
