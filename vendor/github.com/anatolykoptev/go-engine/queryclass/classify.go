package queryclass

import (
	"context"
	"sort"
	"strings"
	"time"
	"unicode"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

// Metric names. Labels come from closed sets (method, tag); the query text is
// never a label.
const (
	metricTotal       = "queryclass_total"
	metricTagTotal    = "queryclass_tag_total"
	metricDuration    = "queryclass_duration_seconds"
	metricShadowTotal = "queryclass_shadow_total"
	metricShadowDiff  = "queryclass_shadow_disagree_total"
	metricEmbedError  = "queryclass_embed_error_total"
	labelMethod       = "method"
	labelTag          = "tag"
	labelNone         = "none"
	langRU            = "ru"
	langEN            = "en"
)

type config struct {
	embed   *EmbedLayer
	mode    EmbedMode
	metrics *kitmetrics.Registry
	timeout time.Duration
}

// Option configures Classify.
type Option func(*config)

// WithMetrics records queryclass_* counters and the duration histogram.
func WithMetrics(m *kitmetrics.Registry) Option { return func(c *config) { c.metrics = m } }

// freshTokens signal "now" on their own; "latest" is not one of them because
// it is also an ordinary word in technical queries ("latest rust features").
var (
	freshTokens  = []string{"today", "tonight", "сегодня", "сейчас", "breaking"}
	freshPhrases = compilePhrases([]string{"this week", "right now"})
)

// tagPriority breaks equal scores: allTags order, which lists the code.*
// children in the legacy DetectQueryDomain priority (wordpress, claude, repo,
// model, libdocs) so the legacy single label is always the top tag.
var tagPriority = func() map[Tag]int {
	m := make(map[Tag]int, len(allTags))
	for i, t := range allTags {
		m[t] = i
	}
	return m
}()

// Classify classifies q. It never fails: an unclassifiable query yields an
// empty Tags slice (general). The rules layer is pure string work; the
// embedding layer runs only when WithEmbedder was given, and fails open.
func Classify(ctx context.Context, q Query, opts ...Option) Result {
	start := time.Now()
	cfg := config{timeout: defaultEmbedTimeout}
	for _, o := range opts {
		o(&cfg)
	}
	lower := strings.ToLower(q.Text)
	v := newView(lower)

	res := Result{Format: detectFormat(v), Fresh: isFresh(q, v), Lang: detectLang(q)}
	asserted := validAsserted(q.Asserted)

	cands := alwaysCandidates(lower, v)
	if len(asserted) > 0 {
		for _, t := range asserted {
			cands = append(cands, TagScore{Tag: t, Score: scoreAssert, Method: MethodAsserted})
		}
	} else {
		var domain []TagScore
		domain, res.Library = domainCandidates(v)
		cands = append(cands, domain...)
	}
	res.Tags = finalize(cands)

	if len(asserted) == 0 {
		res.Tags = applyEmbed(ctx, &cfg, lower, res.Tags)
	}
	record(&cfg, res, time.Since(start))
	return res
}

// validAsserted drops unknown tags and duplicates, preserving order.
func validAsserted(in []Tag) []Tag {
	var out []Tag
	for _, t := range in {
		p, ok := ParseTag(string(t))
		if !ok || containsTag(out, p) {
			continue
		}
		out = append(out, p)
	}
	return out
}

func containsTag(ts []Tag, t Tag) bool {
	for _, x := range ts {
		if x == t {
			return true
		}
	}
	return false
}

// alwaysScored reports the tags computed even when the caller asserted a
// domain: the intent tags plus news and shopping, which decide whether a source
// such as Marginalia is the wrong one ("latest ai news today" must carry news
// next to an asserted code tag).
func alwaysScored(t Tag) bool { return t.IsIntent() || t == TagNews || t == TagShopping }

// alwaysCandidates scores the always-computed tags, including the site-name and
// site: operator checks that no lexicon rule covers.
func alwaysCandidates(lower string, v view) []TagScore {
	var out []TagScore
	if isSiteName(lower) {
		out = append(out, TagScore{Tag: TagNavigational, Score: scoreStrong, Method: MethodRules})
	}
	if hasSiteOperator(lower) {
		out = append(out, TagScore{Tag: TagSiteRestricted, Score: scoreStrong, Method: MethodRules})
	}
	for _, r := range rules {
		if !alwaysScored(r.tag) {
			continue
		}
		if s := r.score(v); s >= tau && !containsCand(out, r.tag) {
			out = append(out, TagScore{Tag: r.tag, Score: s, Method: MethodRules})
		}
	}
	return out
}

// domainCandidates scores the remaining domain rules and the library list.
func domainCandidates(v view) (cands []TagScore, library string) {
	for _, r := range rules {
		if alwaysScored(r.tag) {
			continue
		}
		if s := r.score(v); s >= tau {
			cands = append(cands, TagScore{Tag: r.tag, Score: s, Method: MethodRules})
		}
	}
	if name := libraryName(v); name != "" {
		cands = append(cands, TagScore{Tag: TagCodeLibDocs, Score: scoreStrong, Method: MethodRules})
		library = name
	}
	return cands, library
}

func containsCand(cs []TagScore, t Tag) bool {
	for _, c := range cs {
		if c.Tag == t {
			return true
		}
	}
	return false
}

// finalize orders by score then priority, keeps scores >= tau and caps at maxTags.
func finalize(cands []TagScore) []TagScore {
	out := cands[:0:0]
	for _, c := range cands {
		if c.Score >= tau {
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return tagPriority[out[i].Tag] < tagPriority[out[j].Tag]
	})
	if len(out) > maxTags {
		out = out[:maxTags]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func isFresh(q Query, v view) bool {
	return strings.TrimSpace(q.TimeRange) != "" || v.anyToken(freshTokens) || v.anyPhrase(freshPhrases)
}

// detectLang returns the caller's language when given, else "ru" when
// Cyrillic letters outnumber Latin ones, else "en".
func detectLang(q Query) string {
	if l := strings.ToLower(strings.TrimSpace(q.Lang)); l != "" {
		return l
	}
	cyr, lat := 0, 0
	for _, r := range q.Text {
		switch {
		case unicode.Is(unicode.Cyrillic, r):
			cyr++
		case unicode.Is(unicode.Latin, r):
			lat++
		}
	}
	if cyr > lat {
		return langRU
	}
	return langEN
}

func hasDomain(ts []TagScore) bool {
	for _, t := range ts {
		if !t.Tag.IsIntent() {
			return true
		}
	}
	return false
}

func topDomain(ts []TagScore) Tag {
	for _, t := range ts {
		if !t.Tag.IsIntent() {
			return t.Tag
		}
	}
	return ""
}

func record(cfg *config, res Result, d time.Duration) {
	m := cfg.metrics
	if m == nil {
		return
	}
	method := MethodFallback
	if len(res.Tags) > 0 {
		method = res.Tags[0].Method
	}
	m.Incr(kitmetrics.Label(metricTotal, labelMethod, string(method)))
	m.ObserveSeconds(kitmetrics.Label(metricDuration, labelMethod, string(method)), d)
	for _, t := range res.Tags {
		m.Incr(kitmetrics.Label(metricTagTotal, labelTag, string(t.Tag)))
	}
}
