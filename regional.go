package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"strings"

	"github.com/anatolykoptev/go-engine/queryclass"
	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
)

// regionalVerticals is the deployment-configured vertical registry. It is
// built once at startup; an empty registry means the service has no regional
// routes at all.
var regionalVerticals []vertical

// verticalSpec is the JSON shape of one regional vertical in the data file.
// api and render_sites entries stay raw messages so one malformed entry is
// skipped independently instead of failing its vertical.
type verticalSpec struct {
	Key          string            `json:"key"`
	Alias        string            `json:"alias"`
	Tag          string            `json:"tag"`
	Language     string            `json:"language"`
	MaxPerDomain int               `json:"max_per_domain"`
	QueryPrefix  string            `json:"query_prefix"`
	Domains      []string          `json:"domains"`
	API          []json.RawMessage `json:"api"`
	RenderSites  []json.RawMessage `json:"render_sites"`
}

type verticalAPISpec struct {
	Type      string `json:"type"`
	Location  string `json:"location"`
	PerSource int    `json:"per_source"`
}

type verticalRenderSiteSpec struct {
	Domain             string   `json:"domain"`
	SearchURL          string   `json:"search_url"`
	ResultRe           string   `json:"result_re"`
	BlockRe            string   `json:"block_re"`
	HrefRe             string   `json:"href_re"`
	TitleRe            string   `json:"title_re"`
	AcceptPathPrefixes []string `json:"accept_path_prefixes"`
	AcceptContains     string   `json:"accept_contains"`
	RejectSuffixes     []string `json:"reject_suffixes"`
	StripQueryParams   []string `json:"strip_query_params"`
	MinTitleLen        int      `json:"min_title_len"`
	RenderTimeoutSecs  int      `json:"render_timeout_secs"`
}

// vertical is the validated, compiled runtime form of a verticalSpec.
type vertical struct {
	key          string
	alias        string
	tag          queryclass.Tag
	language     string
	maxPerDomain int
	queryPrefix  string
	domains      []string
	api          []verticalAPI
	renderSites  []sources.RenderSite
}

type verticalAPI struct {
	typeName  string
	location  string
	perSource int
	fetch     func(ctx context.Context, query, timeRange, location string, perSource int) ([]engine.SearxngResult, error)
}

// initRegionalVerticals builds the registry from the configured path and logs
// one startup line in every case (empty path, load failure, or success) so a
// deployment that lost its data file is visible rather than silently verticalless.
func initRegionalVerticals() {
	regionalVerticals = loadConfiguredVerticals()
	slog.Info("regional verticals",
		slog.String("path", regionalVerticalsPath), slog.Int("loaded", len(regionalVerticals)))
}

// finalizeVerticalRoute applies a vertical's per-domain cap and default
// language to a research request. It is the single copy of these rules for the
// routing-row finalize hook and the legacy-mode branch. raw_web_search decides
// its language separately in rawSearch (see the comment there).
func finalizeVerticalRoute(v vertical, input *engine.SmartSearchInput, plan *smartSearchPlan) {
	if v.maxPerDomain > 0 {
		plan.maxPerDomain = v.maxPerDomain
	}
	if input.Language == "" && v.language != "" {
		input.Language = v.language
	}
}

// reservedVerticalNames returns the lower-cased names a vertical must not take
// as alias or key: "web", and every built-in routing row's key and metric
// source (which includes the built-in source aliases). Derived from the real
// routing table, not a hand list.
func reservedVerticalNames() map[string]bool {
	names := map[string]bool{sourceWeb: true}
	for _, row := range routingTable {
		names[strings.ToLower(row.key)] = true
		names[strings.ToLower(row.metricSource)] = true
	}
	return names
}

func isReservedVerticalName(name string) bool {
	name = strings.ToLower(name)
	if _, builtin := builtinSourceAliasTag(name); builtin {
		return true
	}
	return reservedVerticalNames()[name]
}

// isSafeVerticalKey allows letters, digits, '-', '_' and '.'. The key becomes a
// route key and a /metrics label value, so separators of the metric key format
// (',', '=', '}', space) must never appear.
func isSafeVerticalKey(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// loadConfiguredVerticals reads the path selected by configuration. Only
// REGIONAL_VERTICALS_PATH participates; see TestLegacyRegionalSourcesEnvIsIgnored.
func loadConfiguredVerticals() []vertical {
	return loadVerticals(regionalVerticalsPath)
}

// loadVerticals reads a JSON list of verticals. Every error degrades to a
// warning and an empty/partial registry: a bad deployment data file must never
// prevent the search service from starting.
func loadVerticals(path string) []vertical {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		slog.Warn("regional verticals: read error", slog.String("path", path), slog.Any("error", err))
		return nil
	}
	var rawSpecs []json.RawMessage
	if err := json.Unmarshal(data, &rawSpecs); err != nil {
		slog.Warn("regional verticals: parse error", slog.String("path", path), slog.Any("error", err))
		return nil
	}

	out := make([]vertical, 0, len(rawSpecs))
	seenKeys := make(map[string]bool, len(rawSpecs))
	seenAliases := make(map[string]bool, len(rawSpecs))
	for _, rawSpec := range rawSpecs {
		var spec verticalSpec
		if err := json.Unmarshal(rawSpec, &spec); err != nil {
			slog.Warn("regional verticals: malformed vertical entry skipped",
				slog.String("path", path), slog.Any("error", err))
			continue
		}
		v, ok := buildVertical(spec)
		if !ok {
			continue
		}
		keyFold := strings.ToLower(v.key)
		aliasFold := strings.ToLower(v.alias)
		if seenKeys[keyFold] || seenAliases[aliasFold] {
			slog.Warn("regional verticals: duplicate key or alias skipped",
				slog.String("vertical", v.key), slog.String("alias", v.alias))
			continue
		}
		seenKeys[keyFold] = true
		seenAliases[aliasFold] = true
		out = append(out, v)
	}
	return out
}

// validVerticalIdentity checks a vertical's key, alias and tag, logging why an entry is skipped.
func validVerticalIdentity(key, alias, rawTag string) (queryclass.Tag, bool) {
	if key == "" || alias == "" {
		slog.Warn("regional verticals: vertical with empty key or alias skipped",
			slog.String("vertical", key), slog.String("alias", alias))
		return "", false
	}
	if !isSafeVerticalKey(key) {
		slog.Warn("regional verticals: unsafe key skipped (allowed: letters, digits, '-', '_', '.')",
			slog.String("vertical", key))
		return "", false
	}
	if isReservedVerticalName(alias) || isReservedVerticalName(key) {
		slog.Warn("regional verticals: alias or key collides with a built-in source name, skipped",
			slog.String("vertical", key), slog.String("alias", alias))
		return "", false
	}
	tag, ok := queryclass.ParseTag(rawTag)
	if !ok {
		slog.Warn("regional verticals: invalid tag skipped",
			slog.String("vertical", key), slog.String("tag", rawTag))
		return "", false
	}
	return tag, true
}

func buildVertical(spec verticalSpec) (vertical, bool) {
	key := strings.TrimSpace(spec.Key)
	alias := strings.TrimSpace(spec.Alias)
	tag, ok := validVerticalIdentity(key, alias, spec.Tag)
	if !ok {
		return vertical{}, false
	}

	v := vertical{
		key:          key,
		alias:        alias,
		tag:          tag,
		language:     strings.TrimSpace(spec.Language),
		maxPerDomain: spec.MaxPerDomain,
		queryPrefix:  spec.QueryPrefix,
		domains:      append([]string(nil), spec.Domains...),
	}
	for _, rawAPI := range spec.API {
		var apiSpec verticalAPISpec
		if err := json.Unmarshal(rawAPI, &apiSpec); err != nil {
			slog.Warn("regional verticals: malformed api entry skipped",
				slog.String("vertical", key), slog.Any("error", err))
			continue
		}
		api, ok := buildVerticalAPI(key, apiSpec)
		if ok {
			v.api = append(v.api, api)
		}
	}
	for _, rawSite := range spec.RenderSites {
		var siteSpec verticalRenderSiteSpec
		if err := json.Unmarshal(rawSite, &siteSpec); err != nil {
			slog.Warn("regional verticals: malformed render site entry skipped",
				slog.String("vertical", key), slog.Any("error", err))
			continue
		}
		site, ok := buildVerticalRenderSite(key, siteSpec)
		if ok {
			v.renderSites = append(v.renderSites, site)
		}
	}
	if len(v.domains) == 0 && len(v.api) == 0 && len(v.renderSites) == 0 && v.queryPrefix == "" {
		slog.Warn("regional verticals: vertical with no domains, api, render sites or query prefix is a no-op, skipped",
			slog.String("vertical", key))
		return vertical{}, false
	}
	return v, true
}

func buildVerticalAPI(verticalKey string, spec verticalAPISpec) (verticalAPI, bool) {
	location := strings.TrimSpace(spec.Location)
	if spec.Type != "kudago" {
		slog.Warn("regional verticals: unsupported api type skipped",
			slog.String("vertical", verticalKey), slog.String("type", spec.Type))
		return verticalAPI{}, false
	}
	if location == "" {
		slog.Warn("regional verticals: api entry with empty location skipped",
			slog.String("vertical", verticalKey), slog.String("type", spec.Type))
		return verticalAPI{}, false
	}
	return verticalAPI{typeName: spec.Type, location: location, perSource: spec.PerSource, fetch: sources.SearchKudago}, true
}

func buildVerticalRenderSite(verticalKey string, spec verticalRenderSiteSpec) (sources.RenderSite, bool) {
	site := sources.RenderSite{
		Domain:             strings.TrimSpace(spec.Domain),
		SearchURL:          strings.TrimSpace(spec.SearchURL),
		AcceptPathPrefixes: append([]string(nil), spec.AcceptPathPrefixes...),
		AcceptContains:     spec.AcceptContains,
		RejectSuffixes:     append([]string(nil), spec.RejectSuffixes...),
		StripQueryParams:   append([]string(nil), spec.StripQueryParams...),
		MinTitleLen:        spec.MinTitleLen,
		RenderTimeoutSecs:  spec.RenderTimeoutSecs,
	}
	if site.Domain == "" || site.SearchURL == "" || !strings.Contains(site.SearchURL, "{q}") {
		warnInvalidRenderSite(verticalKey, site.Domain, errors.New("domain and search_url with {q} are required"))
		return sources.RenderSite{}, false
	}
	if err := compileRenderSiteRegexps(&site, spec); err != nil {
		warnInvalidRenderSite(verticalKey, site.Domain, err)
		return sources.RenderSite{}, false
	}
	return site, true
}

// compileRenderSiteRegexps compiles either the single result_re form or the
// block_re + href_re + title_re form into site, validating capture groups.
func compileRenderSiteRegexps(site *sources.RenderSite, spec verticalRenderSiteSpec) error {
	hasBlockPart := spec.BlockRe != "" || spec.HrefRe != "" || spec.TitleRe != ""
	if spec.ResultRe != "" {
		if hasBlockPart {
			return errors.New("result_re cannot be combined with block_re/href_re/title_re")
		}
		re, err := compileWithGroups(spec.ResultRe, sources.RenderSiteResultGroups, "result_re must capture href and title")
		site.ResultRe = re
		return err
	}
	if spec.BlockRe == "" || spec.HrefRe == "" || spec.TitleRe == "" {
		return errors.New("either result_re or block_re+href_re+title_re is required")
	}
	var err error
	if site.BlockRe, err = regexp.Compile(spec.BlockRe); err != nil {
		return err
	}
	if site.HrefRe, err = compileWithGroups(spec.HrefRe, 1, "href_re must capture the href"); err != nil {
		return err
	}
	site.TitleRe, err = compileWithGroups(spec.TitleRe, 1, "title_re must capture the title")
	return err
}

func compileWithGroups(expr string, minGroups int, groupErr string) (*regexp.Regexp, error) {
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, err
	}
	if re.NumSubexp() < minGroups {
		return nil, errors.New(groupErr)
	}
	return re, nil
}

func warnInvalidRenderSite(verticalKey, domain string, err error) {
	slog.Warn("regional verticals: invalid render site skipped",
		slog.String("vertical", verticalKey), slog.String("domain", domain), slog.Any("error", err))
}

func verticalByAlias(source string) (vertical, bool) {
	source = strings.ToLower(strings.TrimSpace(source))
	for _, v := range regionalVerticals {
		if strings.ToLower(v.alias) == source {
			return v, true
		}
	}
	return vertical{}, false
}

func verticalSiteRestriction(v vertical) string {
	if len(v.domains) == 0 {
		return ""
	}
	parts := make([]string, 0, len(v.domains))
	for _, domain := range v.domains {
		parts = append(parts, "site:"+domain)
	}
	return strings.Join(parts, " OR ")
}

// verticalSourceQueries builds the two vertical SERP legs: the regional
// prefix leg followed by the domain-restricted leg. The concatenation order
// and joiner reproduce the former fixed regional route exactly.
func verticalSourceQueries(v vertical, query string) []engine.SearchQuery {
	return []engine.SearchQuery{
		{Query: v.queryPrefix + query},
		{Query: query + " " + verticalSiteRestriction(v), DirectForm: len(v.domains) > 0},
	}
}

// verticalAliasesToolDescription lists configured aliases in tool descriptions
// at registration time. With no data file there is no vertical text at all.
func verticalAliasesToolDescription() string {
	if len(regionalVerticals) == 0 {
		return ""
	}
	aliases := make([]string, 0, len(regionalVerticals))
	for _, v := range regionalVerticals {
		aliases = append(aliases, v.alias)
	}
	return " Configured regional vertical source aliases: " + strings.Join(aliases, ", ") + "."
}
