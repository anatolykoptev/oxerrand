package main

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/anatolykoptev/go-engine/queryclass"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

type legacyRoutingReplayRow struct {
	Query         string               `json:"query"`
	SmartQueries  []engine.SearchQuery `json:"smart_queries"`
	DeepQueries   []engine.SearchQuery `json:"deep_queries"`
	RawQueries    []engine.SearchQuery `json:"raw_queries"`
	FinalLanguage string               `json:"final_language"`
	MaxPerDomain  int                  `json:"max_per_domain"`
	MinScore      float64              `json:"min_score"`
}

func smartCacheKeyForTest(t *testing.T, input engine.SmartSearchInput) string {
	t.Helper()
	_, result := prepareTestRouting(t, input)
	req := parseValidateSmartSearchInput(input, result)
	return req.cacheKey
}

func prepareTestRouting(t *testing.T, input engine.SmartSearchInput) (context.Context, queryclass.Result) {
	t.Helper()
	ctx, result, err := prepareRouting(context.Background(), input.Query, input.Language, input.TimeRange, input.Source, input.Tags)
	if err != nil {
		t.Fatalf("prepareRouting: %v", err)
	}
	return ctx, result
}

func TestLegSetReplayIdentical(t *testing.T) {
	data, err := os.ReadFile("testdata/legacy_routing_general.json")
	if err != nil {
		t.Fatalf("read replay fixture: %v", err)
	}
	var rows []legacyRoutingReplayRow
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatalf("decode replay fixture: %v", err)
	}
	if len(rows) != 200 {
		t.Fatalf("replay fixture rows = %d, want 200", len(rows))
	}

	for _, row := range rows {
		t.Run(row.Query, func(t *testing.T) {
			input := engine.SmartSearchInput{Query: row.Query}
			ctx, _ := prepareTestRouting(t, input)

			if got := buildSourceQueries(ctx, input); !reflect.DeepEqual(got, row.SmartQueries) {
				t.Errorf("smart queries mismatch\ngot:  %#v\nwant: %#v", got, row.SmartQueries)
			}
			if got := appendDeterministicSmartSearchVariants(ctx, append([]engine.SearchQuery(nil), row.SmartQueries...), row.Query); !reflect.DeepEqual(got, row.DeepQueries) {
				t.Errorf("deep queries mismatch\ngot:  %#v\nwant: %#v", got, row.DeepQueries)
			}
			if got := rawSearchQueries(ctx, engine.RawSearchInput{Query: row.Query}); !reflect.DeepEqual(got, row.RawQueries) {
				t.Errorf("raw queries mismatch\ngot:  %#v\nwant: %#v", got, row.RawQueries)
			}

			finalInput := input
			plan := smartSearchPlan{}
			finalizeSmartSearchPlan(ctx, &finalInput, &plan)
			if finalInput.Language != row.FinalLanguage {
				t.Errorf("final language = %q, want %q", finalInput.Language, row.FinalLanguage)
			}
			if plan.maxPerDomain != row.MaxPerDomain {
				t.Errorf("max per domain = %d, want %d", plan.maxPerDomain, row.MaxPerDomain)
			}
			if plan.minScore != row.MinScore {
				t.Errorf("min score = %v, want %v", plan.minScore, row.MinScore)
			}
		})
	}
}

func TestSourceAliasEqualsTags(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	tests := []struct {
		source string
		tags   []string
		query  string
	}{
		{source: "academic", tags: []string{"academic"}, query: "characterization query"},
		{source: "code", tags: []string{"code"}, query: "characterization query"},
		{source: "news", tags: []string{"news"}, query: "characterization query"},
		{source: "example-region", tags: []string{"finance"}, query: "characterization query"},
		{source: "reddit", tags: []string{"social"}, query: "reddit characterization query"},
		{source: "twitter", tags: []string{"social"}, query: "twitter characterization query"},
		{source: "youtube", tags: []string{"social"}, query: "youtube characterization query"},
	}

	for _, tt := range tests {
		t.Run(tt.source, func(t *testing.T) {
			aliasInput := engine.SmartSearchInput{Query: tt.query, Source: tt.source}
			tagsInput := engine.SmartSearchInput{Query: tt.query, Tags: tt.tags}
			aliasCtx, _ := prepareTestRouting(t, aliasInput)
			tagsCtx, _ := prepareTestRouting(t, tagsInput)

			if got, want := buildSourceQueries(aliasCtx, aliasInput), buildSourceQueries(tagsCtx, tagsInput); !reflect.DeepEqual(got, want) {
				t.Errorf("research queries mismatch: source=%#v tags=%#v", got, want)
			}
			if got, want := selectedRouteKeys(aliasCtx, aliasInput), selectedRouteKeys(tagsCtx, tagsInput); !reflect.DeepEqual(got, want) {
				t.Errorf("api legs mismatch: source=%#v tags=%#v", got, want)
			}

			aliasFinal := aliasInput
			tagsFinal := tagsInput
			aliasPlan := smartSearchPlan{}
			tagsPlan := smartSearchPlan{}
			finalizeSmartSearchPlan(aliasCtx, &aliasFinal, &aliasPlan)
			finalizeSmartSearchPlan(tagsCtx, &tagsFinal, &tagsPlan)
			if aliasPlan.instruction != tagsPlan.instruction {
				t.Errorf("instruction mismatch: source=%q tags=%q", aliasPlan.instruction, tagsPlan.instruction)
			}
			if aliasFinal.Language != tagsFinal.Language || aliasPlan.maxPerDomain != tagsPlan.maxPerDomain || aliasPlan.minScore != tagsPlan.minScore {
				t.Errorf("plan mismatch: source=(lang=%q max=%d min=%v) tags=(lang=%q max=%d min=%v)",
					aliasFinal.Language, aliasPlan.maxPerDomain, aliasPlan.minScore,
					tagsFinal.Language, tagsPlan.maxPerDomain, tagsPlan.minScore)
			}

			rawAlias := engine.RawSearchInput{Query: tt.query, Source: tt.source}
			rawTags := engine.RawSearchInput{Query: tt.query, Tags: tt.tags}
			if got, want := rawSearchQueries(aliasCtx, rawAlias), rawSearchQueries(tagsCtx, rawTags); !reflect.DeepEqual(got, want) {
				t.Errorf("raw queries mismatch: source=%#v tags=%#v", got, want)
			}
		})
	}
}

func TestAutomaticTagsAddToDefaultLegs(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	tests := []struct {
		name  string
		query string
		smart []engine.SearchQuery
		raw   []engine.SearchQuery
	}{
		{
			name:  "academic",
			query: "arxiv black holes",
			smart: []engine.SearchQuery{
				{Query: "arxiv black holes"},
				{Query: "arxiv black holes", Engines: "google"},
				{Query: "arxiv black holes", Categories: "science"},
				{Query: "arxiv black holes", Engines: "arxiv"},
				{Query: "arxiv black holes", Engines: "semantic scholar"},
				{Query: "arxiv black holes", Engines: "pubmed"},
			},
			raw: []engine.SearchQuery{{Query: "arxiv black holes"}},
		},
		{
			name:  "vertical",
			query: "stock market outlook",
			smart: []engine.SearchQuery{
				{Query: "stock market outlook"},
				{Query: "stock market outlook", Engines: "google"},
				{Query: "Regional stock market outlook"},
				{Query: "stock market outlook site:news.example.test OR site:events.example.test", DirectForm: true},
			},
			raw: []engine.SearchQuery{
				{Query: "stock market outlook"},
				{Query: "Regional stock market outlook"},
				{Query: "stock market outlook site:news.example.test OR site:events.example.test", DirectForm: true},
			},
		},
		{
			name:  "news",
			query: "news today",
			smart: []engine.SearchQuery{
				{Query: "news today"},
				{Query: "news today", Engines: "google"},
				{Query: "news today", Engines: "startpage"},
			},
			raw: []engine.SearchQuery{{Query: "news today"}},
		},
		{
			name:  "social reddit",
			query: "reddit gardening community",
			smart: []engine.SearchQuery{
				{Query: "reddit gardening community"},
				{Query: "reddit gardening community", Engines: "google"},
				{Query: "reddit gardening community", Engines: "reddit"},
			},
			raw: []engine.SearchQuery{{Query: "reddit gardening community"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := engine.SmartSearchInput{Query: tt.query}
			ctx, result := prepareTestRouting(t, input)
			if len(result.Tags) == 0 {
				t.Fatalf("query did not classify: %#v", result)
			}
			if got := buildSourceQueries(ctx, input); !reflect.DeepEqual(got, tt.smart) {
				t.Errorf("smart queries = %#v, want %#v", got, tt.smart)
			}
			if got := rawSearchQueries(ctx, engine.RawSearchInput{Query: tt.query}); !reflect.DeepEqual(got, tt.raw) {
				t.Errorf("raw queries = %#v, want %#v", got, tt.raw)
			}
		})
	}
}

func TestAssertedTagsKeepLegacyLegSet(t *testing.T) {
	input := engine.SmartSearchInput{Query: "characterization query", Tags: []string{"academic"}}
	ctx, _ := prepareTestRouting(t, input)
	wantSmart := []engine.SearchQuery{
		{Query: input.Query, Categories: "science"},
		{Query: input.Query, Engines: "arxiv"},
		{Query: input.Query, Engines: "semantic scholar"},
		{Query: input.Query, Engines: "pubmed"},
	}
	if got := buildSourceQueries(ctx, input); !reflect.DeepEqual(got, wantSmart) {
		t.Fatalf("asserted academic smart queries = %#v, want legacy %#v", got, wantSmart)
	}

	useRegionalVerticals(t, testVertical())
	verticalInput := engine.SmartSearchInput{Query: "characterization query", Tags: []string{"finance"}}
	verticalCtx, _ := prepareTestRouting(t, verticalInput)
	wantVertical := []engine.SearchQuery{
		{Query: "Regional characterization query"},
		{Query: "characterization query site:news.example.test OR site:events.example.test", DirectForm: true},
	}
	if got := rawSearchQueries(verticalCtx, engine.RawSearchInput{Query: verticalInput.Query, Tags: verticalInput.Tags}); !reflect.DeepEqual(got, wantVertical) {
		t.Fatalf("asserted vertical raw queries = %#v, want %#v", got, wantVertical)
	}
}

func TestRouteDescriptorsValid(t *testing.T) {
	if err := queryclass.Validate(routeDescriptors()); err != nil {
		t.Fatalf("route descriptors: %v", err)
	}
}

func TestConfiguredSocialVerticalSurvivesSelection(t *testing.T) {
	v := testVertical()
	v.tag = queryclass.TagSocial
	useRegionalVerticals(t, v)
	input := engine.SmartSearchInput{Query: "reddit gardening community"}
	ctx, _ := prepareTestRouting(t, input)
	// The built-in platform-variant rows stay filtered to the variant the
	// query names; the configured social vertical is not a platform variant
	// and must survive selection.
	if got := selectedRouteKeys(ctx, input); !slices.Contains(got, "vertical.example-city") {
		t.Fatalf("social vertical route missing from selection: %#v", got)
	}
}

func TestRouteSourceSelectedMetric(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	initTestEngine(t)
	key := engine.MetricRouteSourceSelected + "{source=example-city,tag=finance}"
	before := engine.GetMetrics()[key]
	_, _ = prepareTestRouting(t, engine.SmartSearchInput{Query: "characterization query", Tags: []string{"finance"}})
	if got := engine.GetMetrics()[key]; got != before+1 {
		t.Fatalf("%s = %d, want %d", key, got, before+1)
	}
}

func TestCacheKeyIncludesTags(t *testing.T) {
	inputA := engine.SmartSearchInput{Query: "same query", Tags: []string{"finance"}}
	inputB := engine.SmartSearchInput{Query: "same query", Tags: []string{"academic"}}
	_, resultA := prepareTestRouting(t, inputA)
	_, resultB := prepareTestRouting(t, inputB)
	reqA := parseValidateSmartSearchInput(inputA, resultA)
	reqB := parseValidateSmartSearchInput(inputB, resultB)
	if reqA.cacheKey == reqB.cacheKey {
		t.Fatalf("cache key ignores tags: %q", reqA.cacheKey)
	}
}

func TestRoutingModeLegacy(t *testing.T) {
	oldMode := routingMode
	t.Cleanup(func() { routingMode = oldMode })

	input := engine.SmartSearchInput{Query: "arxiv black holes"}
	ctx, _ := prepareTestRouting(t, input)

	routingMode = "legacy"
	legacyWant := []engine.SearchQuery{
		{Query: input.Query},
		{Query: input.Query, Engines: "google"},
	}
	if got := buildSourceQueries(ctx, input); !reflect.DeepEqual(got, legacyWant) {
		t.Fatalf("legacy mode queries = %#v, want %#v", got, legacyWant)
	}

	routingMode = "tags"
	if got := buildSourceQueries(ctx, input); reflect.DeepEqual(got, legacyWant) {
		t.Fatalf("tags mode still uses the legacy leg set: %#v", got)
	}
}

func TestRoutingUsesPreparedClassification(t *testing.T) {
	input := engine.SmartSearchInput{Query: "wordpress add_action hook example"}
	ctx, _ := prepareTestRouting(t, input)
	if _, ok := queryclass.FromContext(ctx); !ok {
		t.Fatal("prepared routing context does not carry the queryclass result")
	}
	if got := selectedRouteKeys(ctx, input); !slices.Contains(got, "code.wordpress") {
		t.Fatalf("wordpress domain route not selected: %#v", got)
	}
}

func TestTagsValidation(t *testing.T) {
	_, _, err := prepareRouting(context.Background(), "query", "", "", "", []string{"not-a-tag"})
	if err == nil {
		t.Fatal("unknown tag accepted")
	}
}
