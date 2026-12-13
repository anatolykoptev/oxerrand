package main

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/anatolykoptev/go-engine/queryclass"
	"github.com/anatolykoptev/go-kit/embed"
	"github.com/anatolykoptev/go-kit/env"

	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
)

// Routing configuration. ROUTING_MODE=legacy is the rollback path;
// ROUTING_EMBED_MODE is off unless explicitly enabled because the embedding
// layer is still being calibrated.
var (
	routingMode       = env.Str("ROUTING_MODE", "tags")
	routingEmbedMode  = env.Str("ROUTING_EMBED_MODE", "off")
	routingEmbedLayer *queryclass.EmbedLayer
)

const (
	sourceAcademic = "academic"
	sourceNews     = "news"
	sourceReddit   = "reddit"
	sourceTwitter  = "twitter"

	engineGoogle = "google"

	routeKeySocialReddit  = "social.reddit"
	routeKeySocialTwitter = "social.twitter"
	routeKeySocialYouTube = "social.youtube"
)

type domainRouteOpts struct {
	extra        []engine.SearxngResult
	instruction  string
	contentLimit int
	urlRewriter  func(string) string
	maxPerDomain int
	minScore     float64
}

type domainRouteHandler func(context.Context, engine.SmartSearchInput, *[]engine.SearchQuery) domainRouteOpts

type routeProfile struct {
	key          string
	tag          queryclass.Tag
	metricSource string
	cost         queryclass.Cost
	smartQueries func(string) []engine.SearchQuery
	rawQueries   func(string) []engine.SearchQuery
	smartAPI     func(context.Context, engine.SmartSearchInput) []engine.SearxngResult
	rawAPI       func(context.Context, engine.SmartSearchInput) []engine.SearxngResult
	variants     []string
	handler      domainRouteHandler
	finalize     func(*engine.SmartSearchInput, *smartSearchPlan)
	vertical     *vertical
}

func academicSourceQueries(query string) []engine.SearchQuery {
	return []engine.SearchQuery{
		{Query: query, Categories: "science"},
		{Query: query, Engines: "arxiv"},
		{Query: query, Engines: "semantic scholar"},
		{Query: query, Engines: "pubmed"},
	}
}

func codeSourceQueries(query string) []engine.SearchQuery {
	return []engine.SearchQuery{
		{Query: query, Engines: "github"},
		{Query: query, Engines: "stackoverflow"},
		{Query: query, Engines: "hackernews"},
		{Query: query},
	}
}

func redditSourceQueries(query string) []engine.SearchQuery {
	return []engine.SearchQuery{{Query: query, Engines: sourceReddit}}
}

func newsSourceQueries(query string) []engine.SearchQuery {
	return []engine.SearchQuery{{Query: query, Engines: "startpage"}}
}

func youtubeSourceQueries(query string) []engine.SearchQuery {
	return []engine.SearchQuery{{Query: query}}
}

func noSourceQueries(string) []engine.SearchQuery { return nil }

func fetchAcademicAPISources(ctx context.Context, input engine.SmartSearchInput) []engine.SearxngResult {
	return searchRegistrySource(ctx, input.Query, "smart_search", "arxiv api", sources.SearchArxiv)
}

func fetchResearchCodeAPISources(ctx context.Context, input engine.SmartSearchInput) []engine.SearxngResult {
	return flattenSearxngResultSlots(runParallelTasks(researchCodeSourceTasks(ctx, input.Query)))
}

func fetchRawCodeAPISources(ctx context.Context, input engine.SmartSearchInput) []engine.SearxngResult {
	return flattenSearxngResultSlots(runParallelTasks(rawCodeSourceTasks(ctx, input.Query)))
}

func fetchTwitterAPISources(ctx context.Context, input engine.SmartSearchInput) []engine.SearxngResult {
	return fetchTwitterSources(ctx, input.Query)
}

func fetchYouTubeAPISources(ctx context.Context, input engine.SmartSearchInput) []engine.SearxngResult {
	return fetchYouTubeSources(ctx, input.Query, input.Language, input.TimeRange, input.YouTube)
}

// verticalRouteProfile adapts one deployment-configured vertical to the same
// routeProfile shape as the built-in rows. Vertical rows are evaluated after
// the built-ins, so built-in routing keeps its existing priority.
func verticalRouteProfile(v vertical) routeProfile {
	queries := func(query string) []engine.SearchQuery {
		return verticalSourceQueries(v, query)
	}
	fetchAPI := func(ctx context.Context, input engine.SmartSearchInput) []engine.SearxngResult {
		return fetchVerticalSources(ctx, input.Query, input.TimeRange, v)
	}
	finalize := func(input *engine.SmartSearchInput, plan *smartSearchPlan) {
		finalizeVerticalRoute(v, input, plan)
	}
	verticalCopy := v
	return routeProfile{
		key: "vertical." + v.key, tag: v.tag, metricSource: v.key, cost: queryclass.Expensive,
		smartQueries: queries, rawQueries: queries,
		smartAPI: fetchAPI, rawAPI: fetchAPI, finalize: finalize, vertical: &verticalCopy,
	}
}

func allRouteProfiles() []routeProfile {
	rows := make([]routeProfile, 0, len(routingTable)+len(regionalVerticals))
	rows = append(rows, routingTable...)
	for _, v := range regionalVerticals {
		rows = append(rows, verticalRouteProfile(v))
	}
	return rows
}

func wordPressRouteHandler(ctx context.Context, input engine.SmartSearchInput, queries *[]engine.SearchQuery) domainRouteOpts {
	extra, instruction, contentLimit, minScore := resolveWordPressDomain(ctx, input, queries)
	return domainRouteOpts{extra: extra, instruction: instruction, contentLimit: contentLimit, minScore: minScore}
}

func claudeCodeRouteHandler(ctx context.Context, input engine.SmartSearchInput, queries *[]engine.SearchQuery) domainRouteOpts {
	extra, instruction, urlRewriter, maxPerDomain, minScore := resolveClaudeCodeDomain(ctx, input, queries)
	return domainRouteOpts{extra: extra, instruction: instruction, urlRewriter: urlRewriter, maxPerDomain: maxPerDomain, minScore: minScore}
}

func gitHubRepoRouteHandler(_ context.Context, input engine.SmartSearchInput, queries *[]engine.SearchQuery) domainRouteOpts {
	return domainRouteOpts{instruction: resolveGitHubRepoDomain(queries, input.Query)}
}

func libDocsRouteHandler(ctx context.Context, input engine.SmartSearchInput, _ *[]engine.SearchQuery) domainRouteOpts {
	extra, instruction, contentLimit, minScore := resolveLibDocsDomain(ctx, input)
	return domainRouteOpts{extra: extra, instruction: instruction, contentLimit: contentLimit, minScore: minScore}
}

func huggingFaceRouteHandler(ctx context.Context, input engine.SmartSearchInput, _ *[]engine.SearchQuery) domainRouteOpts {
	extra, instruction, minScore := resolveHuggingFaceDomain(ctx, input)
	return domainRouteOpts{extra: extra, instruction: instruction, minScore: minScore}
}

// routingTable is the single tag-to-source mapping. Rows are evaluated in this
// order; the five code.* rows preserve the legacy domain priority, and
// singleCodeChild keeps only the first of them per query.
var routingTable = []routeProfile{
	{
		key: "code.wordpress", tag: queryclass.TagCodeWordPress, metricSource: "wordpress",
		variants: []string{"wordpress %s hook filter action", "wp %s developer documentation"},
		handler:  wordPressRouteHandler,
	},
	{
		key: "code.claude", tag: queryclass.TagCodeClaude, metricSource: "claude_code",
		variants: []string{"claude code %s plugin MCP", "anthropic %s CLI extension"},
		handler:  claudeCodeRouteHandler,
	},
	{
		key: "code.repo", tag: queryclass.TagCodeRepo, metricSource: "github_repo",
		variants: []string{"%s github repository library", "%s open source alternative"},
		handler:  gitHubRepoRouteHandler,
	},
	{
		key: "code.model", tag: queryclass.TagCodeModel, metricSource: "huggingface",
		handler: huggingFaceRouteHandler,
	},
	{
		key: "code.libdocs", tag: queryclass.TagCodeLibDocs, metricSource: "libdocs",
		variants: []string{"%s API reference documentation", "%s getting started tutorial"},
		handler:  libDocsRouteHandler,
	},
	{
		key: sourceCode, tag: queryclass.TagCode, metricSource: sourceCode,
		smartQueries: codeSourceQueries, smartAPI: fetchResearchCodeAPISources, rawAPI: fetchRawCodeAPISources,
	},
	{
		key: sourceAcademic, tag: queryclass.TagAcademic, metricSource: sourceAcademic,
		smartQueries: academicSourceQueries, smartAPI: fetchAcademicAPISources, rawAPI: fetchAcademicAPISources,
	},
	{
		key: sourceNews, tag: queryclass.TagNews, metricSource: sourceNews,
		smartQueries: newsSourceQueries,
	},
	{
		key: routeKeySocialReddit, tag: queryclass.TagSocial, metricSource: sourceReddit,
		smartQueries: redditSourceQueries,
	},
	{
		key: routeKeySocialTwitter, tag: queryclass.TagSocial, metricSource: sourceTwitter, cost: queryclass.Expensive,
		smartQueries: noSourceQueries, smartAPI: fetchTwitterAPISources, rawAPI: fetchTwitterAPISources,
	},
	{
		key: routeKeySocialYouTube, tag: queryclass.TagSocial, metricSource: sourceYouTube, cost: queryclass.Expensive,
		smartQueries: youtubeSourceQueries, smartAPI: fetchYouTubeAPISources, rawAPI: fetchYouTubeAPISources,
	},
}

func routingModeLegacy() bool {
	return strings.EqualFold(strings.TrimSpace(routingMode), "legacy")
}

func routingEmbedModeValue() queryclass.EmbedMode {
	switch strings.ToLower(strings.TrimSpace(routingEmbedMode)) {
	case "shadow":
		return queryclass.EmbedShadow
	case "on":
		return queryclass.EmbedOn
	default:
		return queryclass.EmbedOff
	}
}

type e5QueryEmbedder struct{}

func (e5QueryEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	prefixed := make([]string, len(texts))
	for i, text := range texts {
		prefixed[i] = embed.E5QueryPrefix + text
	}
	return engine.EmbedBatch(ctx, prefixed)
}

// initRoutingEmbedder builds the shared embedding layer once at startup. It is
// never constructed per request; off mode leaves it nil.
func initRoutingEmbedder() {
	if routingEmbedModeValue() == queryclass.EmbedOff || !engine.EmbedderAvailable() {
		return
	}
	routingEmbedLayer = queryclass.NewEmbedLayer(e5QueryEmbedder{})
}

func closeRoutingEmbedder() {
	routingEmbedLayer.Close()
}

// builtinSourceAliasTag maps the built-in legacy `source` values to the tag
// they assert. It is the single list of built-in aliases: the vertical loader
// derives its reserved alias names from it.
func builtinSourceAliasTag(source string) (queryclass.Tag, bool) {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case sourceAcademic:
		return queryclass.TagAcademic, true
	case sourceCode:
		return queryclass.TagCode, true
	case sourceNews:
		return queryclass.TagNews, true
	case sourceReddit, sourceTwitter, sourceYouTube:
		return queryclass.TagSocial, true
	default:
		return "", false
	}
}

func sourceAliasTag(source string) (queryclass.Tag, bool) {
	if tag, ok := builtinSourceAliasTag(source); ok {
		return tag, true
	}
	if v, ok := verticalByAlias(source); ok {
		return v.tag, true
	}
	return "", false
}

func parseRoutingTags(values []string, source string) ([]queryclass.Tag, error) {
	out := make([]queryclass.Tag, 0, len(values)+1)
	seen := make(map[queryclass.Tag]bool, len(values)+1)
	add := func(tag queryclass.Tag) {
		if !seen[tag] {
			seen[tag] = true
			out = append(out, tag)
		}
	}
	for _, value := range values {
		tag, ok := queryclass.ParseTag(value)
		if !ok {
			valid := make([]string, 0, len(queryclass.Tags()))
			for _, validTag := range queryclass.Tags() {
				valid = append(valid, string(validTag))
			}
			return nil, fmt.Errorf("unknown routing tag %q (valid: %s)", value, strings.Join(valid, ", "))
		}
		add(tag)
	}
	if tag, ok := sourceAliasTag(source); ok {
		add(tag)
	}
	return out, nil
}

func prepareRouting(ctx context.Context, query, language, timeRange, source string, tagValues []string) (context.Context, queryclass.Result, error) {
	asserted, err := parseRoutingTags(tagValues, source)
	if err != nil {
		return ctx, queryclass.Result{}, err
	}
	opts := make([]queryclass.Option, 0, 2)
	if registry := engine.Reg(); registry != nil {
		opts = append(opts, queryclass.WithMetrics(registry))
	}
	if mode := routingEmbedModeValue(); mode != queryclass.EmbedOff && routingEmbedLayer != nil {
		opts = append(opts, queryclass.WithEmbedder(routingEmbedLayer, mode))
	}
	result := queryclass.Classify(ctx, queryclass.Query{
		Text: query, Lang: language, TimeRange: timeRange, Asserted: asserted,
	}, opts...)
	if len(asserted) > 0 {
		result = withInferredCodeTags(result, query, language, timeRange)
	}
	ctx = queryclass.WithResult(ctx, result)
	if !routingModeLegacy() {
		emitRouteMetrics(result, query, source)
	}
	return ctx, result, nil
}

// isCodeChild reports whether tag is one of the code.* domain tags, not the
// code parent.
func isCodeChild(tag queryclass.Tag) bool {
	return tag != queryclass.TagCode && tag.Within(queryclass.TagCode)
}

// withInferredCodeTags appends the code.* domain tags the rules infer from the
// query to a result whose domain was asserted. Classify skips the domain rules
// once a tag is asserted, but the legacy pipeline ran its domain handler for
// every source, so those tags still have to route. A rules-only pass: no
// embedder and no metrics, so the request is counted once. An asserted code.*
// child already names the domain; nothing is added then.
func withInferredCodeTags(result queryclass.Result, query, language, timeRange string) queryclass.Result {
	for _, score := range result.Tags {
		if score.Method == queryclass.MethodAsserted && isCodeChild(score.Tag) {
			return result
		}
	}
	inferred := queryclass.Classify(context.Background(), queryclass.Query{
		Text: query, Lang: language, TimeRange: timeRange,
	})
	for _, score := range inferred.Tags {
		if isCodeChild(score.Tag) && !result.Has(score.Tag) {
			result.Tags = append(result.Tags, score)
		}
	}
	return result
}

// firstCodeChild returns the code.* tag among scores that comes first in
// routingTable order (the legacy domain priority), or "".
func firstCodeChild(scores []queryclass.TagScore) queryclass.Tag {
	for _, row := range routingTable {
		if !isCodeChild(row.tag) {
			continue
		}
		for _, score := range scores {
			if score.Tag == row.tag {
				return row.tag
			}
		}
	}
	return ""
}

// singleCodeChild keeps one code.* handler per query: the first in routingTable
// order, which is the legacy domain priority. Asserted code.* tags are the
// caller's choice and all stay.
func singleCodeChild(scores []queryclass.TagScore) []queryclass.TagScore {
	assertedChild := false
	for _, score := range scores {
		if score.Method == queryclass.MethodAsserted && isCodeChild(score.Tag) {
			assertedChild = true
		}
	}
	var chosen queryclass.Tag
	if !assertedChild {
		chosen = firstCodeChild(scores)
	}
	out := make([]queryclass.TagScore, 0, len(scores))
	for _, score := range scores {
		if isCodeChild(score.Tag) && score.Method != queryclass.MethodAsserted && score.Tag != chosen {
			continue
		}
		out = append(out, score)
	}
	return out
}

// routingTagScoresForSelection is the tag set that selects routing rows. With
// asserted tags only those and the inferred code.* domain route (the legacy
// domain handler ran for every source); intent, news and shopping tags never
// join an assertion. Without them every tag counts.
func routingTagScoresForSelection(result queryclass.Result) []queryclass.TagScore {
	asserted := make([]queryclass.TagScore, 0, len(result.Tags))
	for _, score := range result.Tags {
		if score.Method == queryclass.MethodAsserted {
			asserted = append(asserted, score)
		}
	}
	if len(asserted) == 0 {
		return singleCodeChild(result.Tags)
	}
	for _, score := range result.Tags {
		if score.Method != queryclass.MethodAsserted && isCodeChild(score.Tag) {
			asserted = append(asserted, score)
		}
	}
	return singleCodeChild(asserted)
}

// routeAsserted reports whether the caller asserted the tag a row serves, as a
// tag or a legacy source alias. An inferred tag only adds legs; it never
// changes language or caps.
func routeAsserted(result queryclass.Result, row routeProfile) bool {
	for _, score := range result.Tags {
		if score.Method == queryclass.MethodAsserted && score.Tag.Within(row.tag) {
			return true
		}
	}
	return false
}

func routingTagsForSelection(result queryclass.Result) []queryclass.Tag {
	scores := routingTagScoresForSelection(result)
	tags := make([]queryclass.Tag, 0, len(scores))
	for _, score := range scores {
		tags = append(tags, score.Tag)
	}
	return tags
}

func routingHasAssertedTags(result queryclass.Result) bool {
	for _, score := range result.Tags {
		if score.Method == queryclass.MethodAsserted {
			return true
		}
	}
	return false
}

func routeDescriptors() []queryclass.Descriptor {
	out := make([]queryclass.Descriptor, 0, len(routingTable)+len(regionalVerticals))
	for _, row := range allRouteProfiles() {
		out = append(out, queryclass.Descriptor{
			ID: row.key, Serves: []queryclass.Tag{row.tag}, Cost: row.cost,
		})
	}
	return out
}

// socialRouteVariants maps a platform word or host to its social row. Words
// match whole tokens and hosts match the host or a subdomain of it, never a
// substring: "linux.com" is not x.com.
var (
	socialWordVariants = map[string]string{
		sourceReddit: routeKeySocialReddit, sourceTwitter: routeKeySocialTwitter, "tweet": routeKeySocialTwitter,
		"tweets": routeKeySocialTwitter, sourceYouTube: routeKeySocialYouTube,
	}
	socialHostVariants = map[string]string{
		"reddit.com": routeKeySocialReddit, "x.com": routeKeySocialTwitter, "twitter.com": routeKeySocialTwitter,
		"youtube.com": routeKeySocialYouTube, "youtu.be": routeKeySocialYouTube,
	}
)

// socialRouteVariant picks the social row: the asserted source first, else the
// one platform the query names. A query naming several platforms picks none, so
// the paid Twitter leg never wins by order of checks.
func socialRouteVariant(query, source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case sourceReddit:
		return routeKeySocialReddit
	case sourceTwitter:
		return routeKeySocialTwitter
	case sourceYouTube:
		return routeKeySocialYouTube
	}
	lower := strings.ToLower(query)
	found := map[string]bool{}
	for _, word := range strings.FieldsFunc(lower, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if key, ok := socialWordVariants[word]; ok {
			found[key] = true
		}
	}
	for _, field := range strings.FieldsFunc(lower, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(`,;()[]{}"'<>`, r)
	}) {
		if key, ok := socialHostVariants[queryHost(field)]; ok {
			found[key] = true
		}
	}
	if len(found) != 1 {
		return ""
	}
	for key := range found {
		return key
	}
	return ""
}

// queryHost returns the registrable host of a URL or bare host token, "" when
// the token has no dot. Subdomains collapse to their last two labels, so
// "mobile.twitter.com" is "twitter.com".
func queryHost(field string) string {
	if i := strings.Index(field, "://"); i >= 0 {
		field = field[i+3:]
	}
	if i := strings.IndexAny(field, "/?#"); i >= 0 {
		field = field[:i]
	}
	field = strings.Trim(field, ".:!?")
	labels := strings.Split(field, ".")
	if len(labels) < 2 {
		return ""
	}
	return strings.Join(labels[len(labels)-2:], ".")
}

func selectedRouteProfiles(result queryclass.Result, query, source string) []routeProfile {
	scores := routingTagScoresForSelection(result)
	if len(scores) == 0 {
		return nil
	}
	selection := result
	selection.Tags = scores
	chosen, _ := queryclass.Select(routeDescriptors(), selection)
	chosenIDs := make(map[string]bool, len(chosen))
	for _, descriptor := range chosen {
		chosenIDs[descriptor.ID] = true
	}
	socialVariant := socialRouteVariant(query, source)
	exactCode := false
	for _, score := range scores {
		if score.Tag == queryclass.TagCode {
			exactCode = true
			break
		}
	}
	out := make([]routeProfile, 0, len(chosen))
	for _, row := range allRouteProfiles() {
		if !chosenIDs[row.key] {
			continue
		}
		if row.key == sourceCode && !exactCode {
			continue
		}
		if row.tag == queryclass.TagSocial && row.vertical == nil && row.key != socialVariant {
			continue
		}
		out = append(out, row)
	}
	return out
}

func selectedRouteKeys(ctx context.Context, input engine.SmartSearchInput) []string {
	result, ok := queryclass.FromContext(ctx)
	if !ok {
		return nil
	}
	rows := selectedRouteProfiles(result, input.Query, input.Source)
	keys := make([]string, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, row.key)
	}
	return keys
}

func emitRouteMetrics(result queryclass.Result, query, source string) {
	for _, row := range selectedRouteProfiles(result, query, source) {
		engine.IncrRouteSourceSelected(row.metricSource, string(row.tag))
	}
}

func routingInfoFromResult(result queryclass.Result) engine.RoutingInfo {
	tags := make([]string, 0, len(result.Tags))
	method := string(queryclass.MethodFallback)
	confidence := 0.0
	for i, score := range result.Tags {
		tags = append(tags, string(score.Tag))
		if i == 0 {
			method = string(score.Method)
			confidence = score.Score
		}
	}
	return engine.RoutingInfo{Tags: tags, Method: method, Confidence: confidence}
}

func routeVariantQueries(rows []routeProfile, query string) []string {
	var out []string
	for _, row := range rows {
		for _, tmpl := range row.variants {
			out = append(out, fmt.Sprintf(tmpl, query))
		}
	}
	return out
}

func routingCachePart(result queryclass.Result) string {
	tags := routingTagsForSelection(result)
	parts := make([]string, 0, len(tags))
	for _, tag := range tags {
		parts = append(parts, string(tag))
	}
	return strings.Join(parts, ",")
}

func queryTypeForFormat(format queryclass.Format) engine.QueryType {
	return engine.QueryTypeForFormat(format)
}

func appendUniqueSearchQueries(base []engine.SearchQuery, additions ...engine.SearchQuery) []engine.SearchQuery {
	seen := make(map[engine.SearchQuery]bool, len(base)+len(additions))
	out := make([]engine.SearchQuery, 0, len(base)+len(additions))
	for _, query := range base {
		seen[query] = true
		out = append(out, query)
	}
	for _, query := range additions {
		if seen[query] {
			continue
		}
		seen[query] = true
		out = append(out, query)
	}
	return out
}
