package engine

import (
	"encoding/json"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// This file sanitizes extracted page text at the fetch-merge point so the
// passage CE and the embedding answer see prose, not extraction furniture.
// The artifacts come from BOTH extractors: ox-browser format:"llm" wraps
// clean body text in a `> `-prefixed metadata header and terminal
// `## Links` / `## Structured Data` sections (see ox-browser
// crates/http/src/llm/mod.rs), while trafilatura output can carry layout
// whitespace ("whitespace-art", e.g. DeepWiki). Both fed CE unchanged, so
// boilerplate chunks won scoring on keyword density and leaked into facts.

// blankRunRe matches runs of blank or whitespace-only lines. Layout noise
// (DeepWiki-style) produces sequences like "\n    \n        \n"; real
// paragraph breaks are exactly "\n\n". Collapsing any run to a single
// blank line keeps paragraph structure — unlike CleanLines, which would
// remove the break entirely. The class covers Unicode separator spaces
// (U+00A0, U+2000-200A, …) that scraper output emits inside indent art —
// [ \t] alone misses them.
var blankRunRe = regexp.MustCompile(
	`\n[ \t\x{00a0}\x{2000}-\x{200a}\x{202f}\x{205f}\x{3000}\x{feff}]*` +
		`(\n[ \t\x{00a0}\x{2000}-\x{200a}\x{202f}\x{205f}\x{3000}\x{feff}]*)+`)

// mdInlineLinkRe strips Markdown inline links/images to their text:
// "[text](url)" → "text", "![alt](src)" → "alt". The URL inside is noise
// for retrieval, and a chunk boundary landing mid-URL surfaces fragments
// like "io/docs/..." as answer facts. The destination may carry a quoted
// title or balanced parens — ("title"), a(b)c — so one nesting level is
// allowed; otherwise the tail "y)" leaks as a "resource.)"-style remnant.
var mdInlineLinkRe = regexp.MustCompile(`!?\[([^\]]*)\]\((?:[^()]|\([^()]*\))*\)`)

// bareURLRe strips bare URL tokens — "https://x/y", "host.tld/path" — from
// retrieval text. Links the extractor left as prose (footer items, copied
// canonical lines) carry no information for passage scoring or facts.
// Requiring "/path" avoids eating "config.yaml" or "v1.34"-style tokens.
var bareURLRe = regexp.MustCompile(`(?:https?://)?[\w-]+(?:\.[\w-]+)+/\S*`)

// llmHeaderLineRe matches exactly the metadata keys ox-browser emits at
// the top of format:"llm" output (build_metadata_header). Restricting the
// strip to these keys means a genuine leading Markdown blockquote — prose
// starting "> ..." — is never mistaken for the envelope.
var llmHeaderLineRe = regexp.MustCompile(
	`^> (URL|Title|Description|Author|Published|Site|Language|Length): `)

// stripLLMFurniture removes the format:"llm" envelope from ox-browser
// content: the contiguous leading `> Key: ` metadata block and the
// terminal `## Links` / `## Structured Data` sections. The metadata itself
// is not lost — callers prepend oxReadResult.metaPrefix() from struct
// fields. Jina Reader's own RAG guidance makes the same call for
// chunk→rank pipelines: URL/header furniture is "pure overhead" for
// retrieval.
//
// The tail is only cut when everything from the heading to EOF is the
// ox footer grammar — `- ` list items (plus an optional fenced-json
// `## Structured Data` block) — so a real article section named
// "## Links" followed by more prose is never truncated.
func stripLLMFurniture(s string) string {
	lines := strings.Split(s, "\n")
	i := 0
	for i < len(lines) && llmHeaderLineRe.MatchString(lines[i]) {
		i++
	}
	body := strings.TrimLeft(strings.Join(lines[i:], "\n"), "\n")
	if idx := llmTailIndex(body); idx >= 0 {
		body = body[:idx]
	}
	return body
}

// llmTailIndex returns the start of the llm tail envelope, or -1 when the
// document does not end with one.
func llmTailIndex(body string) int {
	idx := -1
	if i := strings.Index(body, "\n## Structured Data\n"); i >= 0 &&
		tailIsFencedJSON(body[i+len("\n## Structured Data\n"):]) {
		idx = i
	}
	if i := strings.Index(body, "\n## Links\n"); i >= 0 &&
		linksTailIsFurniture(body[i+len("\n## Links\n"):]) {
		if idx < 0 || i < idx {
			idx = i
		}
	}
	return idx
}

// footerLinkRe matches one ox `## Links` footer item: `- {label}: {href}`
// (crates/http/src/llm/mod.rs). Requiring the `label: https?://` shape —
// not just "- " — keeps a genuine article list ("- plain item") from being
// mistaken for the footer.
var footerLinkRe = regexp.MustCompile(`^- .+: https?://\S+`)

// linksTailIsFurniture reports whether the remainder after a `## Links`
// heading consists solely of `- label: url` footer items, blank lines,
// and an optional `## Structured Data` fenced-json tail — the exact ox
// footer shape.
func linksTailIsFurniture(tail string) bool {
	if i := strings.Index(tail, "\n## Structured Data\n"); i >= 0 {
		return linesAreFooterLinks(tail[:i]) &&
			tailIsFencedJSON(tail[i+len("\n## Structured Data\n"):])
	}
	return linesAreFooterLinks(tail)
}

func linesAreFooterLinks(s string) bool {
	saw := false
	for _, ln := range strings.Split(s, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if !footerLinkRe.MatchString(t) {
			return false
		}
		saw = true
	}
	return saw
}

// tailIsFencedJSON reports whether the remainder after a
// `## Structured Data` heading is a single fenced code block to EOF.
func tailIsFencedJSON(tail string) bool {
	t := strings.TrimSpace(tail)
	return strings.HasPrefix(t, "```") && strings.HasSuffix(t, "```") && len(t) > len("```")*2
}

// collapseBlankRuns merges runs of blank/whitespace-only lines into a
// single paragraph break.
func collapseBlankRuns(s string) string {
	return blankRunRe.ReplaceAllString(s, "\n\n")
}

// invisibleCharRe matches zero-width and invisible Unicode characters —
// ZWSP, joiners, directional marks, BOM, soft hyphen, word joiner —
// left by text-wrap balancing or copy-protection. ox's llm cleanup strips
// the same set (cleanup.rs strip_invisible_unicode), but the other
// extractors in the merge do not — a ZWSP-only fact was observed live.
// None of these are ever legitimate visible content.
var invisibleCharRe = regexp.MustCompile(
	"[\u200b-\u200f\u202a-\u202e\u2060\u2062-\u2064\u00ad\u034f\ufeff]")

// htmlCommentLineRe matches a line that is solely an HTML comment — a
// markdown-converter artifact (e.g. "<!--THE END-->"), never content.
var htmlCommentLineRe = regexp.MustCompile(`(?m)^[ \t]*<!--[^\n]*?-->[ \t]*$`)

// citeNoteRe matches a Markdown link whose target is an intra-page
// citation anchor (#cite_note-*/#cite_ref-*): "[\[1\]](#cite_note-1)",
// "[[2]](#cite_ref-x)". The label allows one nested bracket level so the
// common "[1]" superscript label dies whole instead of leaving "[]"
// residue. Wiki footnote superscripts convert to these anchors; they are
// structural, never prose (same call as Aura's cleanMarkdown).
var citeNoteRe = regexp.MustCompile(
	`\[(?:[^\[\]\\]|\\.|\[(?:[^\[\]\\]|\\.)*\])*\]\(#cite_(?:note|ref)[^)]*\)`)

// sanitizeFetchedText applies extraction-artifact cleanup to merged fetch
// content before it is cached and chunked. Safe on content from either
// extractor: with no llm envelope present it only normalizes blank runs.
// Markdown links are preserved — web_url_read returns this text and a
// reader may follow the destinations.
func sanitizeFetchedText(s string) string {
	s = stripLLMFurniture(s)
	s = invisibleCharRe.ReplaceAllString(s, "")
	s = htmlCommentLineRe.ReplaceAllString(s, "")
	s = citeNoteRe.ReplaceAllString(s, "")
	return strings.TrimSpace(collapseBlankRuns(s))
}

// mdEscapeRe unescapes CommonMark backslash escapes — `\_` → `_`, `\*`
// → `*`, etc. — in retrieval text. Extractors emit them literally
// (pgconfigurator: "effective\_cache\_size"), and the backslash is pure
// noise for CE scoring and answer sentences. The class is limited to
// ASCII punctuation, so a Windows path fragment like "C:\new" (no
// punctuation after \) is untouched.
var mdEscapeRe = regexp.MustCompile(`\\([!"#$%&'()*+,\-./:;<=>?@[\\\]^_{|}~` + "`" + `])`)

// metaPrefixLineRe matches the compact metadata line FetchURLContent
// prepends (oxReadResult.metaPrefix): "[Published: x | Author: y |
// Lang: z]\n" — only ever at offset 0, so anchored to text start. The
// line is useful to web_url_read but scores as boilerplate in passages
// ("[Lang: en]" became a top fact) and its "[Published: ...Z | ...]"
// content leaks fragments when a chunk boundary lands inside it.
var metaPrefixLineRe = regexp.MustCompile(
	`^\[[^\]\n]*(?:Published|Author|Lang):[^\]\n]*\]\n?`)

// ---------------------------------------------------------------------------
// Extraction furniture — retrieval level only
//
// Structural wiki/markdown artifacts any extractor may leave in fetched
// text. Every pattern is a structural form — a standalone boilerplate
// line, table syntax, a reference tail — never natural-language prose, so
// the pass is safe without knowing which extractor produced the text.
// It runs only on the retrieval path: web_url_read keeps valid tables,
// references sections, and template blocks intact for the reader.
// ---------------------------------------------------------------------------

// mdHeadingRe matches an ATX heading line — used to find the section end
// after a template-namespace heading.
var mdHeadingRe = regexp.MustCompile(`^#{1,6}\s`)

// ---------------------------------------------------------------------------
// Furniture vocabulary — word lists behind the structural detectors.
//
// Prod source of truth is configs/furniture-vocab.json (mounted at
// FURNITURE_VOCAB_PATH); the built-in copy in builtinFurnitureVocabFile
// is the safety net when the file is missing/invalid, so cleanup never
// dies on a missing mount (same contract as getIterateStopwords).
// ---------------------------------------------------------------------------

// furnitureVocabFile is the JSON shape of configs/furniture-vocab.json.
// A list left empty in the file keeps its built-in default.
type furnitureVocabFile struct {
	EngagementWords    []string `json:"engagement_words"`
	WikiProjectWords   []string `json:"wiki_project_words"`
	EncyclopediaWords  []string `json:"encyclopedia_words"`
	HTMLAttrWords      []string `json:"html_attr_words"`
	TemplateNamespaces []string `json:"template_namespaces"`
	ReferencesHeadings []string `json:"references_headings"`
}

// furnitureVocab is the resolved detector vocabulary: word sets plus the
// template/references regexes compiled from their word lists.
type furnitureVocab struct {
	engagement   map[string]bool
	wikiProject  []string
	encyclopedia []string
	htmlAttr     []string
	templateRe   *regexp.Regexp
	referencesRe *regexp.Regexp
}

var (
	furnitureVocabOnce sync.Once
	furnitureVocabInst *furnitureVocab
)

// builtinFurnitureVocabFile carries the compiled-in defaults — the same
// lists shipped in configs/furniture-vocab.json.
func builtinFurnitureVocabFile() *furnitureVocabFile {
	return &furnitureVocabFile{
		// engagementWords: social-UI counter vocabulary ("🏞 Лайк Показать
		// список поделившихся 45 4" — VK). A line is furniture only when
		// EVERY word on it is in this set — digits (bare counts) and emoji
		// carry no veto — so prose containing "like"/"комментарии" survives.
		EngagementWords: []string{
			"лайк", "лайки", "лайкнуть", "нравится", "мне",
			"поделиться", "поделились", "показать", "список",
			"поделившихся", "отметившихся", "комментарии", "комментарий",
			"комментариев", "репост", "подписаться", "подписчики",
			"подписчик", "подписчика", "подписчиков",
			"просмотры", "просмотров", "ответить", "ответы",
			// Video-platform player chrome (rutube/dzen/youtube):
			// subscribe/report/watch-later buttons, view-age stamps,
			// rating badges, "в топ" rows.
			"смотреть", "позже", "пожаловаться", "нарушение",
			"авторских", "прав", "топ", "в",
			"месяц", "месяца", "месяцев", "неделю", "недели",
			"назад", "день", "дня", "дней", "час", "часа", "часов",
			"минута", "минуты", "минут", "секунда", "секунды", "секунд",
			"год", "года", "лет", "сегодня", "вчера",
			"like", "likes", "share", "shares", "shared",
			"repost", "retweet", "comment", "comments",
			"reply", "replies", "subscribe", "subscribed",
			"subscribers", "followers", "views", "reactions",
			"watch", "later", "report", "top", "ago",
			// Collapsed-list residue "and N more" / "und N weitere" /
			// "и ещё N" — connector + counter words; a line made only of
			// them plus digits is a folded tail, never a sentence.
			"and", "more", "und", "weitere", "и", "ещё", "et", "plus",
		},
		// wikiProjectWords / encyclopediaWords: substrings for the wiki
		// site-banner detector — latin/cyrillic wikimedia project names and
		// "encyclopedia" across site languages ("Мавод аз Википедиа —
		// донишномаи озод", "Z Wikipedii, wolnej encyklopedii"). Both must
		// hit the same line.
		WikiProjectWords: []string{
			"wikipedi", "википеди", "wikisource", "викитека", "wiktionar",
			"викисловар", "wikivoyage", "викигид", "wikidata", "викиданные",
			"wikinews", "викиновост",
		},
		EncyclopediaWords: []string{
			// latin stems: encyclo (EN/FR/NL), encyklo (PL/CZ/SK),
			// enzyklo (DE), enciclo (ES/PT/IT/RO), enciklo
			// (HR/SR/LT/LV/ID/MS), ensiklo (AZ/UZ/FI-ish)
			"encyclo", "encyklo", "enzyklo", "enciclo", "enciklo",
			"ensiklo", "entsüklo", "ansiklo", "tietosana",
			// cyrillic: RU энцикло, UA/BG енцикло, BE энцыкло
			"энцикло", "енцикло", "энцыкло", "донишном",
			// non-latin
			"εγκυκλο", "ენციკლოპ", "հանրագիտ", "אנציקלופ",
			"موسوع", "百科", "ज्ञानकोश",
		},
		// htmlAttrWords: attribute names extractors leak as bare "attr ="
		// fragments ("style= background: … class= yes"). Decorative/layout
		// attributes only — "width"/"height" are legit prose assignments
		// ("width = 30") and stay excluded.
		HTMLAttrWords: []string{
			"style", "class", "align", "valign", "bgcolor",
			"colspan", "rowspan", "cellpadding", "cellspacing", "role",
		},
		// templateNamespaces: MediaWiki template-namespace translations —
		// a "## Шаблон:…" section is wiki chrome (the interlanguage link
		// list observed live sat under "## Шаблон:Бурд"), never prose.
		TemplateNamespaces: []string{
			"template", "шаблон", "plantilla", "modèle", "vorlage", "sjabloon",
			"szablon", "predloga", "predložak", "mall", "templat", "ŝablono",
			"πρότυπο", "mavzunomi",
		},
		// referencesHeadings: references/citations section names — the tail
		// from such a heading to EOF is footnote bulk (same call as Aura's
		// referencesTailStart; plus the RU wiki names).
		ReferencesHeadings: []string{
			"references", "notes", "citations", "bibliography", "footnotes",
			"литература", "примечания", "источники", "комментарии",
			// live-probe additions: de Literatur/Weblinks/Einzelnachweise
			// and the major european section names.
			"literatur", "weblinks", "einzelnachweise", "quellen",
			"bibliographie", "sources", "bibliografía", "referencias",
			"fuentes", "bibliografia", "riferimenti", "fonti",
			"literatuur", "bronnen", "przypisy", "źródła",
			"referências", "kaynakça", "viitteet", "lähteet",
		},
	}
}

// getFurnitureVocab lazily resolves the detector vocabulary once.
func getFurnitureVocab() *furnitureVocab {
	furnitureVocabOnce.Do(func() {
		f := builtinFurnitureVocabFile()
		if path := cfg.FurnitureVocabPath; path != "" {
			if ov := loadFurnitureVocabOverlay(path); ov != nil {
				overlayFurnitureVocab(f, ov)
			}
		}
		furnitureVocabInst = resolveFurnitureVocab(f)
	})
	return furnitureVocabInst
}

// loadFurnitureVocabOverlay reads the JSON override file, returning nil
// when it is missing or invalid.
func loadFurnitureVocabOverlay(path string) *furnitureVocabFile {
	data, err := os.ReadFile(path)
	if err != nil {
		slog.Warn("furniture vocab unreadable — using built-in lists", "path", path, "error", err)
		return nil
	}
	var ov furnitureVocabFile
	if err := json.Unmarshal(data, &ov); err != nil {
		slog.Warn("furniture vocab JSON invalid — using built-in lists", "path", path, "error", err)
		return nil
	}
	slog.Info("furniture vocab loaded", "path", path)
	return &ov
}

// overlayFurnitureVocab applies each non-empty JSON list over the
// built-in defaults.
func overlayFurnitureVocab(dst, ov *furnitureVocabFile) {
	if len(ov.EngagementWords) > 0 {
		dst.EngagementWords = ov.EngagementWords
	}
	if len(ov.WikiProjectWords) > 0 {
		dst.WikiProjectWords = ov.WikiProjectWords
	}
	if len(ov.EncyclopediaWords) > 0 {
		dst.EncyclopediaWords = ov.EncyclopediaWords
	}
	if len(ov.HTMLAttrWords) > 0 {
		dst.HTMLAttrWords = ov.HTMLAttrWords
	}
	if len(ov.TemplateNamespaces) > 0 {
		dst.TemplateNamespaces = ov.TemplateNamespaces
	}
	if len(ov.ReferencesHeadings) > 0 {
		dst.ReferencesHeadings = ov.ReferencesHeadings
	}
}

// resolveFurnitureVocab compiles the word lists into detector state.
func resolveFurnitureVocab(f *furnitureVocabFile) *furnitureVocab {
	return &furnitureVocab{
		engagement:   wordSet(f.EngagementWords),
		wikiProject:  f.WikiProjectWords,
		encyclopedia: f.EncyclopediaWords,
		htmlAttr:     f.HTMLAttrWords,
		templateRe: altWordRe(`(?i)^#{1,6}\s*(?:`, `)\s*:`,
			f.TemplateNamespaces),
		referencesRe: altWordRe(`(?im)^#{1,6}\s+(?:`, `)\s*$`,
			f.ReferencesHeadings),
	}
}

func wordSet(words []string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[strings.ToLower(w)] = true
	}
	return m
}

// altWordRe compiles prefix + "|"-alternation + suffix, quoting each word.
func altWordRe(prefix, suffix string, words []string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString(prefix)
	for i, w := range words {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteString(regexp.QuoteMeta(w))
	}
	b.WriteString(suffix)
	return regexp.MustCompile(b.String())
}

// zeroPaddedReflistRe matches a zero-padded ordered-list marker
// ("01. ", "02. ") — the structural signature of a Wikipedia reference
// list whose heading extraction dropped: CSS list-counters render
// zero-padded numbers, which prose lists never use (Aura's trick). Only
// applied past the first third of the document since reflists are tails.
var zeroPaddedReflistRe = regexp.MustCompile(`(?m)^0\d+\.\s`)

// isoDateLineRe matches a line that is only 1-3 words plus an ISO date —
// "Посетено на 2021-03-18.", "Retrieved 2024-01-01" — an access/update
// stamp boilerplate line, never a prose sentence.
var isoDateLineRe = regexp.MustCompile(
	`^\p{L}{2,30}(?:\s+\p{L}{1,15}){0,3}\s+\d{4}-\d{2}-\d{2}\.?\s*$`)

// readTimeLineRe matches blog read-time labels — "5 min read", "12 minutes
// listen" — including ones fused to author slugs or tag runs by the
// extractor ("mohamed-x2026-08-096 min readrate-limits").
var readTimeLineRe = regexp.MustCompile(
	`(?i)\b\d+\s*min(?:ute)?s?\s*(?:read|listen)`)

// monthBylineRe matches a short line starting with a month-name date —
// "September 30, 2026" — the human-format counterpart of isoDateLineRe.
// Line-length bound: a real sentence about a date continues past it.
var monthBylineRe = regexp.MustCompile(
	`(?i)^(?:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)\w*\s+\d{1,2},?\s+\d{4}\b`)

const bylineLineMax = 80

// featuredMediaRe matches "Featured image/photo/video …" alt-text lines
// extractors leak as prose.
var featuredMediaRe = regexp.MustCompile(`(?i)^featured\s+(?:image|photo|video)\b`)

// isTableSepRow reports whether a line is a Markdown table separator row
// — "| --- | --- |", "|---|", "| :-: |" — pure syntax carrying no
// content. A char-set test is more precise than regex: a prose line with
// a "|" ("a | b") fails on the letters, while a "---" thematic break has
// no "|" and is kept.
func isTableSepRow(t string) bool {
	if !strings.Contains(t, "|") || !strings.Contains(t, "-") {
		return false
	}
	for _, r := range t {
		if r != '|' && r != '-' && r != ':' && r != ' ' && r != '\t' {
			return false
		}
	}
	return true
}

// furnitureLineMax bounds the standalone boilerplate-line detectors —
// banner/counter chrome lines are short.
const furnitureLineMax = 160

// isWikiBannerLine reports whether a standalone short line is a "from
// Wikipedia, the free encyclopedia"-style site banner. Both a wikimedia
// project name AND an "encyclopedia"-class word must appear on the same
// line, so a bare prose mention of Wikipedia survives.
func isWikiBannerLine(t string) bool {
	if len(t) == 0 || len(t) > furnitureLineMax || strings.HasPrefix(t, "#") {
		return false
	}
	l := strings.ToLower(t)
	v := getFurnitureVocab()
	return containsAny(l, v.wikiProject) && containsAny(l, v.encyclopedia)
}

// htmlAttrFragRe matches one leaked attribute fragment: an attr name
// followed by "=" and a space — "style= background:", "class= yes".
// The space after "=" is the extraction signature: real markup writes
// attr=value or attr="value" with no gap.
var htmlAttrFragRe = regexp.MustCompile(`(\w+)\s*=\s+\S`)

// htmlAttrFragMin is the fragment count that marks a line as leaked
// HTML-attribute text — one "attr =" pair can be a real assignment.
const htmlAttrFragMin = 2

// isHTMLAttrLine reports whether a line is predominantly leaked HTML
// attribute fragments — ≥ htmlAttrFragMin "attr =" fragments whose names
// are HTML attributes. The template-name residue attached to them
// ("Шаблон:Бурд style= …") is furniture, not prose.
func isHTMLAttrLine(t string) bool {
	v := getFurnitureVocab()
	count := 0
	for _, m := range htmlAttrFragRe.FindAllStringSubmatch(t, -1) {
		if containsAny(strings.ToLower(m[1]), v.htmlAttr) {
			count++
		}
	}
	return count >= htmlAttrFragMin
}

// cssDeclRe matches one CSS declaration "prop: value;" — the extraction
// form of inline style attributes.
var cssDeclRe = regexp.MustCompile(`[\w-]+\s*:\s+[^;:\n]{1,40};`)

// cssDeclLineMin is the declaration count that marks a line as a leaked
// style attribute — prose uses "; " between clauses, not repeated
// "prop: value;" pairs.
const cssDeclLineMin = 3

// isCSSDeclLine reports whether a line is a run of ≥ cssDeclLineMin CSS
// declarations — a leaked style attribute, never prose.
func isCSSDeclLine(t string) bool {
	return len(cssDeclRe.FindAllString(t, -1)) >= cssDeclLineMin
}

// engagementWordRe extracts word tokens for the engagement check,
// splitting glued button text at lowercase→uppercase boundaries:
// "Смотреть позжеПоделитьсяПожаловаться" → four words.
var engagementWordRe = regexp.MustCompile(`[\p{Lu}\p{Lt}]?\p{Ll}+|[\p{Lu}\p{Lt}]+`)

// isEngagementLine reports whether a short standalone line is a social
// engagement counter row — every word a like/share/comment UI term,
// anything else digits or emoji.
func isEngagementLine(t string) bool {
	if len(t) == 0 || len(t) > furnitureLineMax || strings.HasPrefix(t, "#") {
		return false
	}
	vocab := getFurnitureVocab().engagement
	hit := false
	for _, w := range engagementWordRe.FindAllString(t, -1) {
		if !vocab[strings.ToLower(w)] {
			return false
		}
		hit = true
	}
	return hit
}

// escapedTagRunRe matches a contiguous run of ≥3 entity-escaped HTML
// tags — "&lt;div&gt;&lt;img src=…/&gt;&lt;/div&gt;" — the extraction
// form of hidden markup (tracking pixels, container wrappers) rendered
// as text. A lone "&lt;div&gt;" mention or an escaping-tutorial pair is
// prose ABOUT html and survives; three adjacent tags never are.
var escapedTagRunRe = regexp.MustCompile(`(?:&lt;/?[a-zA-Z][^&]{0,200}?&gt;\s*){3,}`)

// navLinkMin is the inline-link count marking a line as a nav/menu
// strip under the letterless-residue rule — pure link soup, no prose.
const navLinkMin = 3

// Link-density thresholds from trafilatura's link_density_test: a short
// line whose text is ≥ navDensityRatio link labels is navigation
// chrome; at/above navDensityShortMax chars only a real link farm dies
// (> navFarmMinLinks links covering ≥ navFarmRatio of the text). The
// measure is character density — no vocabulary — so nav soup is caught
// in any language.
const (
	navDensityShortMax = 100
	navDensityRatio    = 0.8
	navFarmMinLinks    = 4
	navFarmRatio       = 0.9
)

// isNavLinkLine reports whether a line is navigation/menu chrome, in
// either observed shape: ≥ navLinkMin links with a letterless residue
// ("[Shop](…) | [Support](…) | [Terms](…)" — separators dilute density
// but leave no letters), or a link-density hit — mostly link-label text
// regardless of residue ("[Long label link](…) — read more"). Prose
// with inline citations ("see [RFC 1], [RFC 2] and [docs]") fails both
// gates and survives.
func isNavLinkLine(t string) bool {
	if len(t) == 0 || strings.HasPrefix(t, "#") {
		return false
	}
	links := mdInlineLinkRe.FindAllStringSubmatch(t, -1)
	if len(links) == 0 {
		return false
	}
	if len(links) >= navLinkMin && !lettersOutsideLinks(t) {
		return true
	}
	rendered := strings.TrimSpace(mdInlineLinkRe.ReplaceAllString(t, "$1"))
	total := utf8.RuneCountInString(rendered)
	if total == 0 {
		return false
	}
	linkChars := 0
	for _, m := range links {
		linkChars += utf8.RuneCountInString(m[1])
	}
	density := float64(linkChars) / float64(total)
	if total < navDensityShortMax {
		return density >= navDensityRatio
	}
	return len(links) > navFarmMinLinks && density >= navFarmRatio
}

// lettersOutsideLinks reports whether a line carries letters beyond its
// inline-link labels — what remains after stripping the links is
// punctuation/whitespace, not prose.
func lettersOutsideLinks(t string) bool {
	for _, r := range mdInlineLinkRe.ReplaceAllString(t, "") {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// ratingBadgeLineRe matches a line of bare age-rating badges —
// "12+ 12+", "18+" — video-platform player chrome, never prose.
var ratingBadgeLineRe = regexp.MustCompile(`^(?:\d+\+\s*)+$`)

// isbnLineRe matches a line that is only an ISBN token —
// "ISBN 978-3-406-52966-5." — bibliography-list bulk, never a prose
// sentence. Language-free: ISBN is an international identifier.
var isbnLineRe = regexp.MustCompile(`(?i)^ISBN[-: ]?[0-9Xx][-0-9Xx ]{8,18}\.?$`)

// collapsedListTailRe matches the "show N more" button text extractors
// glue onto the end of a real text line: "… and 24 more" /
// "... und 51 weitere" — wiki interlanguage-switcher and folded-list
// residue. The ellipsis prefix is the fingerprint — a bare prose tail
// "seit 1933 und 5 Jahre" has no ellipsis and survives. Removes the
// tail only, keeping the sentence before it. A whole line reading just
// "and N more" is already dead via the engagement vocab.
//
// Only spaces and tabs are consumed around the tail, never newlines: a
// greedy `\s*$` ate one "\n" of the blank line after the stub and fused it
// with the next paragraph, so the paragraph boundary the block splitter
// (extractiveSentences) relies on was gone.
var collapsedListTailRe = regexp.MustCompile(
	`(?m)[ \t]*(?:\.{2,3}|…)[ \t]*(?:and|und|et|и|y|e|och|og|és|ir|ve|ja|și|plus|a)\s+\d+\s+\p{L}{1,15}\.?[ \t]*$`)

// Repeated-chrome thresholds. A verbatim repeat of a short
// punctuation-free line ≥ chromeRepeatMin times in one document is a
// recurring UI element — real prose sentences do not recur
// character-for-character; a "В топ" / "Zurück"-style control does.
// Language-free by construction: the signal is repetition, not words.
const (
	chromeRepeatMin     = 3
	chromeRepeatLineMax = 80
)

// isRepeatedChromeLine reports whether a short line seen freq times in
// the document is repeated chrome. Sentence punctuation (".!?:;,")
// vetoes — refrains and emphatic repeats are prose; UI labels carry
// none. Lines opening with list/quote/table/heading markers or a dash
// are excluded — those shapes repeat legitimately.
func isRepeatedChromeLine(t string, freq int) bool {
	if freq < chromeRepeatMin || len(t) > chromeRepeatLineMax {
		return false
	}
	if strings.ContainsAny(t, ".!?:;,") {
		return false
	}
	switch r, _ := utf8.DecodeRuneInString(t); r {
	case '-', '*', '+', '#', '>', '|', '—', '–':
		return false
	}
	return true
}

// listItemRe matches a Markdown list marker at line start — "- ",
// "* ", "+ ", or a numbered "12. ".
var listItemRe = regexp.MustCompile(`^(?:[-*+]\s+|\d{1,3}[.)]\s+)`)

// isChromeListItem reports whether a line is a list item whose entire
// payload is link labels — "- [x](u)", "1. [ref](u)". The shape of
// navigation, interlanguage and citation lists in every language; an
// item with prose outside the links ("- [x](u) — a description") is
// content and survives.
func isChromeListItem(t string) bool {
	return listItemRe.MatchString(t) &&
		mdInlineLinkRe.MatchString(t) &&
		!lettersOutsideLinks(t)
}

// chromeRunMin is the link-item count marking a heading's body as a
// link farm — a lone link item under a heading can be legitimate.
const chromeRunMin = 2

// chromeSectionEnd inspects the section body after a heading at
// lines[i]: if the body opens with ≥ chromeRunMin consecutive chrome
// link items (list markers or bare link-only lines), the heading is a
// navigation/references label in any language and the run through
// next is dropped. Returns the heading index when the body is prose.
func chromeSectionEnd(lines []string, i int) int {
	items := 0
	j := i + 1
	for j < len(lines) {
		t := strings.TrimSpace(lines[j])
		if t == "" || isNavLinkLine(t) || isChromeListItem(t) {
			if t != "" {
				items++
			}
			j++
			continue
		}
		break
	}
	if items < chromeRunMin {
		return i
	}
	return j
}

// dupLineMin is the length at which an adjacent repeat counts as an
// extraction duplicate — shorter verbatim repeats occur in real prose.
const dupLineMin = 40

// collapseTwinRepeat collapses a line that is exactly the same long
// span twice ("Title Title" — an extractor double-emitting the page
// title at body start) into one copy.
func collapseTwinRepeat(t string) string {
	for i := dupLineMin; i <= len(t)/2; i++ {
		p := t[:i]
		if strings.TrimLeft(t[i:], " \t") == p {
			return p
		}
	}
	return t
}

// isPipeRow reports whether a trimmed line is a Markdown table row or
// row fragment — it begins with "|".
func isPipeRow(t string) bool {
	return strings.HasPrefix(t, "|")
}

// emitPipeRun scans the contiguous run of pipe-led lines starting at
// lines[i]. A run containing a separator row is a real table — returns
// its data rows with the separators dropped. A run without one is an
// orphan chunk fragment ("| Башшор ибни Бурд |", "| ар." — header cut
// away, uninterpretable cells) and returns nil. next is the index of
// the first line after the run.
func emitPipeRun(lines []string, i int) (rows []string, next int) {
	j := i
	hasSep := false
	for j < len(lines) {
		t := strings.TrimSpace(lines[j])
		if !isPipeRow(t) {
			break
		}
		if isTableSepRow(t) {
			hasSep = true
		}
		j++
	}
	if !hasSep {
		return nil, j
	}
	for k := i; k < j; k++ {
		if !isTableSepRow(strings.TrimSpace(lines[k])) {
			rows = append(rows, lines[k])
		}
	}
	return rows, j
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// extractionTailStart returns the offset where the references/citations
// tail begins — the earliest references heading or zero-padded reflist
// marker — or len(s) when neither is present.
func extractionTailStart(s string) int {
	cut := len(s)
	if loc := getFurnitureVocab().referencesRe.FindStringIndex(s); loc != nil && loc[0] < cut {
		cut = loc[0]
	}
	if loc := zeroPaddedReflistRe.FindStringIndex(s); loc != nil &&
		loc[0] > len(s)/3 && loc[0] < cut {
		cut = loc[0]
	}
	return cut
}

// stripExtractionFurniture removes structural wiki/markdown noise from
// retrieval text: template-namespace sections (through the next heading),
// standalone wiki banner lines, table separator rows and orphan table
// fragments, social engagement counters, ISO-date stamp lines, and the
// references/citations tail. Three detectors need no vocabulary at all —
// link density (nav lines and link-farm sections) and verbatim repeats
// (recurring UI labels) catch chrome in any language.
//
// Pipe-led lines are handled as runs: a contiguous run containing a
// separator row is a real table — the separator drops and the data rows
// stay. A run without one is a truncated chunk artifact ("| Башшор ибни
// Бурд |" or "| ар." with the header cut away) — uninterpretable cells,
// dropped whole.
func stripExtractionFurniture(s string) string {
	lines := strings.Split(s, "\n")
	f := &furnitureStripper{
		vocab:    getFurnitureVocab(),
		lines:    lines,
		lineFreq: countTrimmedLines(lines),
		out:      make([]string, 0, len(lines)),
	}
	for i := 0; i < len(lines); {
		i = f.step(i)
	}
	s = strings.Join(f.out, "\n")
	return collapseBlankRuns(s[:extractionTailStart(s)])
}

func countTrimmedLines(lines []string) map[string]int {
	lineFreq := make(map[string]int, len(lines))
	for _, l := range lines {
		if t := strings.TrimSpace(l); t != "" {
			lineFreq[t]++
		}
	}
	return lineFreq
}

// furnitureStripper is the per-call state of stripExtractionFurniture.
type furnitureStripper struct {
	vocab      *furnitureVocab
	lines      []string
	lineFreq   map[string]int
	out        []string
	inTemplate bool
	prevOut    string
}

// step consumes the line (or run of lines) at i and returns the next index.
func (f *furnitureStripper) step(i int) int {
	line := f.lines[i]
	t := strings.TrimSpace(line)
	if f.inTemplate {
		if !mdHeadingRe.MatchString(t) {
			return i + 1
		}
		f.inTemplate = false
	}
	if isPipeRow(t) {
		rows, next := emitPipeRun(f.lines, i)
		f.out = append(f.out, rows...)
		return next
	}
	// A non-template heading whose body is a link farm is a
	// nav/references label in any language — drop heading and run.
	if mdHeadingRe.MatchString(t) && !f.vocab.templateRe.MatchString(t) {
		if next := chromeSectionEnd(f.lines, i); next > i+1 {
			return next
		}
	}
	f.handleLine(line, t)
	return i + 1
}

// handleLine drops furniture lines and emits the rest, collapsing twin and
// adjacent duplicate repeats.
func (f *furnitureStripper) handleLine(line, t string) {
	if f.vocab.templateRe.MatchString(t) {
		f.inTemplate = true
		return
	}
	if isFurnitureLine(t, f.lineFreq[t]) {
		return
	}
	nt := collapseTwinRepeat(t)
	if len(nt) >= dupLineMin && nt == f.prevOut {
		return
	}
	if nt != "" {
		f.prevOut = nt
	}
	if nt != t {
		f.out = append(f.out, nt)
	} else {
		f.out = append(f.out, line)
	}
}

// isFurnitureLine reports whether t (seen freq times in the document) is
// page chrome that is dropped line by line.
func isFurnitureLine(t string, freq int) bool {
	switch {
	case isWikiBannerLine(t),
		isNavLinkLine(t),
		isRepeatedChromeLine(t, freq),
		isoDateLineRe.MatchString(t),
		readTimeLineRe.MatchString(t),
		featuredMediaRe.MatchString(t),
		len(t) <= bylineLineMax && monthBylineRe.MatchString(t),
		isHTMLAttrLine(t),
		isCSSDeclLine(t),
		ratingBadgeLineRe.MatchString(t),
		isbnLineRe.MatchString(t),
		isEngagementLine(t):
		return true
	}
	return false
}

// sanitizeRetrievalText is sanitizeFetchedText plus Markdown link
// stripping: retrieval consumers (CE passages, embedding-answer
// sentences) score plain text and slice it at chunk boundaries, where an
// inline "(url)" is pure noise and a mid-URL cut surfaces fragments.
func sanitizeRetrievalText(s string) string {
	s = metaPrefixLineRe.ReplaceAllString(sanitizeFetchedText(s), "")
	s = stripExtractionFurniture(s)
	s = collapsedListTailRe.ReplaceAllString(s, "")
	s = escapedTagRunRe.ReplaceAllString(s, "")
	s = mdInlineLinkRe.ReplaceAllString(s, "$1")
	return mdEscapeRe.ReplaceAllString(bareURLRe.ReplaceAllString(s, ""), "$1")
}

// sanitizeSnippetText is sanitizeRetrievalText for raw search-result
// snippets, which additionally carry HTML highlight tags (<strong>) and
// entities (&nbsp;). It is NOT applied to fetched content, where the
// same patterns can be legitimate code (Vec<T>, a < b && c > d) and
// extractors have already rendered markup to text.
func sanitizeSnippetText(s string) string {
	return sanitizeRetrievalText(cleanAspectText(s))
}
