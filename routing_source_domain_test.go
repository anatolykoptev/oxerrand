package main

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// sourceDomainRow is one recorded origin/main result for a (source, query)
// pair. testdata/legacy_source_domain_matrix.json was produced by running
// main's own routing code (no tag classifier) with every network leg dead, so
// the expected values do not come from the code under test.
type sourceDomainRow struct {
	Source        string               `json:"source"`
	Query         string               `json:"query"`
	Smart         []engine.SearchQuery `json:"smart_queries"`
	Deep          []engine.SearchQuery `json:"deep_queries"`
	Raw           []engine.SearchQuery `json:"raw_queries"`
	PlanQueries   []engine.SearchQuery `json:"plan_queries"`
	Instruction   string               `json:"instruction"`
	ContentLimit  int                  `json:"content_limit"`
	HasRewriter   bool                 `json:"has_rewriter"`
	MaxPerDomain  int                  `json:"max_per_domain"`
	MinScore      float64              `json:"min_score"`
	FinalLanguage string               `json:"final_language"`
}

func loadSourceDomainMatrix(t *testing.T) []sourceDomainRow {
	t.Helper()
	data, err := os.ReadFile("testdata/legacy_source_domain_matrix.json")
	if err != nil {
		t.Fatalf("read matrix: %v", err)
	}
	var rows []sourceDomainRow
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatalf("decode matrix: %v", err)
	}
	return rows
}

func findSourceDomainRow(t *testing.T, rows []sourceDomainRow, source, query string) sourceDomainRow {
	t.Helper()
	for _, row := range rows {
		if row.Source == source && row.Query == query {
			return row
		}
	}
	t.Fatalf("no recorded row for source=%q query=%q", source, query)
	return sourceDomainRow{}
}

// planForTest runs the research plan path with dead network legs: the handler
// legs still append their queries, instruction and caps.
func planForTest(t *testing.T, input engine.SmartSearchInput) (smartSearchPlan, engine.SmartSearchInput, context.Context) {
	t.Helper()
	initTestEngine(t)
	ctx, _ := prepareTestRouting(t, input)
	dead, cancel := context.WithCancel(ctx)
	cancel()
	queries := buildSourceQueries(ctx, input)
	extra, instruction, contentLimit, rewriter, maxPerDomain, minScore := resolveDomainOpts(dead, input, &queries)
	if len(extra) != 0 {
		t.Fatalf("dead context returned extra results: %d", len(extra))
	}
	plan := smartSearchPlan{
		queries: queries, instruction: instruction, contentLimit: contentLimit,
		maxPerDomain: maxPerDomain, minScore: minScore,
	}
	if rewriter != nil {
		plan.urlRewriter = rewriter
	}
	final := input
	finalizeSmartSearchPlan(ctx, &final, &plan)
	return plan, final, ctx
}

// addsLegsQuery is a general query whose inferred vertical tag adds legs on
// top of the two default ones on purpose; the default legs must stay as the
// prefix and nothing else may change.
const addsLegsQuery = "stock market outlook"

func sameLegs(t *testing.T, row sourceDomainRow, name string, got, want []engine.SearchQuery) {
	t.Helper()
	// The recorded matrix predates direct dispatch of the regional site leg.
	if row.Source == "example-region" {
		want[1].DirectForm = true
	}
	if (row.Source == "" || row.Source == "web") && row.Query == addsLegsQuery {
		if len(got) < len(want) || !reflect.DeepEqual(got[:len(want)], want) {
			t.Errorf("%s: main's legs are not the prefix\ngot:  %#v\nwant: %#v", name, got, want)
		}
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s\ngot:  %#v\nwant: %#v", name, got, want)
	}
}

func TestSourceDomainMatrixEqualsMain(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	rows := loadSourceDomainMatrix(t)
	if len(rows) < 6*8 {
		t.Fatalf("matrix has %d rows, want every legacy source x 6+ domain queries", len(rows))
	}
	for _, row := range rows {
		t.Run(row.Source+"/"+row.Query, func(t *testing.T) {
			input := engine.SmartSearchInput{Query: row.Query, Source: row.Source}
			plan, final, ctx := planForTest(t, input)

			sameLegs(t, row, "smart queries", buildSourceQueries(ctx, input), row.Smart)
			// Deep variants are appended after the source legs, so feed the same base.
			sameLegs(t, row, "deep queries",
				appendDeterministicSmartSearchVariants(ctx, append([]engine.SearchQuery(nil), row.Smart...), row.Query), row.Deep)
			sameLegs(t, row, "raw queries", rawSearchQueries(ctx, engine.RawSearchInput{Query: row.Query, Source: row.Source}), row.Raw)
			sameLegs(t, row, "plan queries after handler legs", plan.queries, row.PlanQueries)
			if plan.instruction != row.Instruction {
				t.Errorf("instruction\ngot:  %q\nwant: %q", plan.instruction, row.Instruction)
			}
			if plan.contentLimit != row.ContentLimit || (plan.urlRewriter != nil) != row.HasRewriter ||
				plan.maxPerDomain != row.MaxPerDomain || plan.minScore != row.MinScore || final.Language != row.FinalLanguage {
				t.Errorf("plan caps = (content=%d rewriter=%v maxPerDomain=%d minScore=%v lang=%q), want (%d %v %d %v %q)",
					plan.contentLimit, plan.urlRewriter != nil, plan.maxPerDomain, plan.minScore, final.Language,
					row.ContentLimit, row.HasRewriter, row.MaxPerDomain, row.MinScore, row.FinalLanguage)
			}
		})
	}
}

// An inferred vertical tag only adds legs: language and the per-domain cap
// stay open. Asserting the same route by tag or alias applies the vertical's
// configured finalization.
func TestInferredVerticalKeepsLanguageAndCap(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	const query = "stock market outlook"
	want := findSourceDomainRow(t, loadSourceDomainMatrix(t), "", query)
	_, final, _ := planForTest(t, engine.SmartSearchInput{Query: query})
	plan, _, _ := planForTest(t, engine.SmartSearchInput{Query: query})
	if final.Language != want.FinalLanguage || plan.maxPerDomain != want.MaxPerDomain {
		t.Fatalf("inferred vertical: language=%q maxPerDomain=%d, want main's %q and %d",
			final.Language, plan.maxPerDomain, want.FinalLanguage, want.MaxPerDomain)
	}

	for _, input := range []engine.SmartSearchInput{
		{Query: query, Tags: []string{"finance"}},
		{Query: query, Source: "example-region"},
	} {
		plan, final, _ := planForTest(t, input)
		if final.Language != "ru" || plan.maxPerDomain != 3 {
			t.Errorf("asserted vertical %+v: language=%q maxPerDomain=%d, want ru and 3", input, final.Language, plan.maxPerDomain)
		}
	}
}

// Several code.* rows used to fire together; the legacy priority picks one.
func TestMultiDomainQueriesPickMainsSingleDomain(t *testing.T) {
	rows := loadSourceDomainMatrix(t)
	probes := map[string]string{
		"best library for claude code hooks": "code.claude",
		"hugging face model for fastapi":     "code.model",
		"wp_query react component library":   "code.wordpress",
	}
	for query, wantKey := range probes {
		t.Run(query, func(t *testing.T) {
			want := findSourceDomainRow(t, rows, "", query)
			plan, _, ctx := planForTest(t, engine.SmartSearchInput{Query: query})
			if plan.instruction != want.Instruction || !reflect.DeepEqual(plan.queries, want.PlanQueries) {
				t.Errorf("handler legs differ from main\ngot:  %q %#v\nwant: %q %#v", plan.instruction, plan.queries, want.Instruction, want.PlanQueries)
			}
			var codeKeys []string
			for _, key := range selectedRouteKeys(ctx, engine.SmartSearchInput{Query: query}) {
				if len(key) > 5 && key[:5] == "code." {
					codeKeys = append(codeKeys, key)
				}
			}
			if !reflect.DeepEqual(codeKeys, []string{wantKey}) {
				t.Errorf("code.* handlers = %v, want only %s", codeKeys, wantKey)
			}
		})
	}
}

func TestSocialRouteVariantMatchesWholeTokens(t *testing.T) {
	rows := loadSourceDomainMatrix(t)
	for _, query := range []string{"linux.com best distro", "box.com pricing", "twitter vs reddit"} {
		t.Run("main/"+query, func(t *testing.T) {
			want := findSourceDomainRow(t, rows, "", query)
			input := engine.SmartSearchInput{Query: query}
			ctx, _ := prepareTestRouting(t, input)
			if got := buildSourceQueries(ctx, input); !reflect.DeepEqual(got, want.Smart) {
				t.Errorf("smart queries differ from main\ngot:  %#v\nwant: %#v", got, want.Smart)
			}
			if got := selectedRouteKeys(ctx, input); len(got) != 0 {
				t.Errorf("social route selected for %q: %v", query, got)
			}
		})
	}

	tests := []struct {
		query, source, want string
	}{
		{"linux.com", "", ""},
		{"box.com", "", ""},
		{"fedex.com tracking", "", ""},
		{"twitter vs reddit", "", ""},
		{"x.com elon", "", routeKeySocialTwitter},
		{"see https://x.com/user/status/1", "", routeKeySocialTwitter},
		{"mobile.twitter.com thread", "", routeKeySocialTwitter},
		{"best subreddit tools", "", ""},
		{"reddit gardening", "", routeKeySocialReddit},
		{"youtu.be clip", "", routeKeySocialYouTube},
		{"twitter vs reddit", "reddit", routeKeySocialReddit},
	}
	for _, tt := range tests {
		if got := socialRouteVariant(tt.query, tt.source); got != tt.want {
			t.Errorf("socialRouteVariant(%q, %q) = %q, want %q", tt.query, tt.source, got, tt.want)
		}
	}
}

// The raw path marks a vertical as language-defaulting only when the route is
// asserted. An inferred vertical tag only adds legs.
func TestRawVerticalLanguageOnlyWhenAsserted(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	const query = "stock market outlook"
	tests := []struct {
		name  string
		input engine.RawSearchInput
		want  bool
	}{
		{"inferred", engine.RawSearchInput{Query: query}, false},
		{"tags", engine.RawSearchInput{Query: query, Tags: []string{"finance"}}, true},
		{"source alias", engine.RawSearchInput{Query: query, Source: "example-region"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _, err := prepareRouting(context.Background(), tt.input.Query, tt.input.Language, tt.input.TimeRange, tt.input.Source, tt.input.Tags)
			if err != nil {
				t.Fatalf("prepareRouting: %v", err)
			}
			v, got := rawVerticalAsserted(ctx, tt.input)
			if got != tt.want {
				t.Errorf("rawVerticalAsserted = %v, want %v", got, tt.want)
			}
			if got && v.alias != "example-region" {
				t.Errorf("vertical alias = %q, want example-region", v.alias)
			}
		})
	}
}
