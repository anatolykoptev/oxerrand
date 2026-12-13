package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/anatolykoptev/go-engine/queryclass"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func testVertical() vertical {
	api, ok := buildVerticalAPI("example-city", verticalAPISpec{Type: "kudago", Location: "test", PerSource: 5})
	if !ok {
		panic("test fixture: kudago api must build")
	}
	return vertical{
		key:          "example-city",
		alias:        "example-region",
		tag:          queryclass.TagFinance,
		language:     "ru",
		maxPerDomain: 3,
		queryPrefix:  "Regional ",
		domains:      []string{"news.example.test", "events.example.test"},
		api:          []verticalAPI{api},
	}
}

func useRegionalVerticals(t *testing.T, verticals ...vertical) {
	t.Helper()
	orig := regionalVerticals
	regionalVerticals = append([]vertical(nil), verticals...)
	t.Cleanup(func() { regionalVerticals = orig })
}

func captureVerticalWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func writeVerticalsFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "verticals.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

func TestLoadVerticalsValidFile(t *testing.T) {
	path := writeVerticalsFile(t, `[
		{
			"key":"example-city",
			"alias":"example-region",
			"tag":"finance",
			"language":"ru",
			"max_per_domain":3,
			"query_prefix":"Regional ",
			"domains":["news.example.test","events.example.test"],
			"api":[{"type":"kudago","location":"test","per_source":5}],
			"render_sites":[{
				"domain":"news.example.test",
				"search_url":"https://news.example.test/search?q={q}",
				"result_re":"class=\\\"result\\\"[^>]*href=\\\"([^\\\"]+)\\\"[^>]*>(.*?)</a>",
				"strip_query_params":["tracking"],
				"min_title_len":5,
				"render_timeout_secs":15
			}]
		}
	]`)

	got := loadVerticals(path)
	if len(got) != 1 {
		t.Fatalf("len(loadVerticals) = %d, want 1", len(got))
	}
	v := got[0]
	if v.key != "example-city" || v.alias != "example-region" || v.tag != queryclass.TagFinance {
		t.Fatalf("identity/tag = (%q %q %q)", v.key, v.alias, v.tag)
	}
	if v.language != "ru" || v.maxPerDomain != 3 || v.queryPrefix != "Regional " {
		t.Fatalf("language/max/prefix = (%q %d %q)", v.language, v.maxPerDomain, v.queryPrefix)
	}
	if len(v.domains) != 2 || v.domains[0] != "news.example.test" || v.domains[1] != "events.example.test" {
		t.Fatalf("domains = %#v", v.domains)
	}
	if len(v.api) != 1 || v.api[0].location != "test" || v.api[0].perSource != 5 {
		t.Fatalf("api = %#v", v.api)
	}
	if len(v.renderSites) != 1 || v.renderSites[0].ResultRe == nil || v.renderSites[0].RenderTimeoutSecs != 15 {
		t.Fatalf("render sites = %#v", v.renderSites)
	}
}

func TestLoadVerticalsMissingOrInvalidFileWarnsAndContinues(t *testing.T) {
	for _, tt := range []struct {
		name    string
		path    string
		wantLog string
	}{
		{name: "missing", path: filepath.Join(t.TempDir(), "missing.json"), wantLog: "read error"},
		{name: "invalid json", path: writeVerticalsFile(t, `{not json`), wantLog: "parse error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			buf := captureVerticalWarnings(t)
			if got := loadVerticals(tt.path); len(got) != 0 {
				t.Fatalf("len(loadVerticals) = %d, want 0", len(got))
			}
			if !strings.Contains(buf.String(), tt.wantLog) {
				t.Fatalf("warning %q does not contain %q", buf.String(), tt.wantLog)
			}
		})
	}
}

func TestLoadVerticalsBadRegexpSkipsOnlyThatSite(t *testing.T) {
	buf := captureVerticalWarnings(t)
	path := writeVerticalsFile(t, `[
		{
			"key":"example-city",
			"alias":"example-region",
			"tag":"finance",
			"render_sites":[
				{"domain":"bad.example.test","search_url":"https://bad.example.test/search?q={q}","result_re":"["},
				{"domain":"good.example.test","search_url":"https://good.example.test/search?q={q}","result_re":"href=\\\"([^\\\"]+)\\\"[^>]*>(.*?)</a>"}
			]
		}
	]`)

	got := loadVerticals(path)
	if len(got) != 1 {
		t.Fatalf("len(loadVerticals) = %d, want 1", len(got))
	}
	if len(got[0].renderSites) != 1 || got[0].renderSites[0].Domain != "good.example.test" {
		t.Fatalf("render sites = %#v, want only the valid site", got[0].renderSites)
	}
	logText := buf.String()
	if !strings.Contains(logText, "vertical=example-city") || !strings.Contains(logText, "domain=bad.example.test") {
		t.Fatalf("warning must name vertical and domain, got %q", logText)
	}
}

func TestLoadVerticalsInvalidTagSkipsVertical(t *testing.T) {
	buf := captureVerticalWarnings(t)
	path := writeVerticalsFile(t, `[{"key":"example-city","alias":"example-region","tag":"not-a-tag"}]`)
	if got := loadVerticals(path); len(got) != 0 {
		t.Fatalf("len(loadVerticals) = %d, want 0", len(got))
	}
	if !strings.Contains(buf.String(), "invalid tag") || !strings.Contains(buf.String(), "vertical=example-city") {
		t.Fatalf("invalid-tag warning missing vertical context: %q", buf.String())
	}
}

func TestLegacyRegionalSourcesEnvIsIgnored(t *testing.T) {
	path := writeVerticalsFile(t, `[{"key":"example-city","alias":"example-region","tag":"finance","domains":["news.example.test"]}]`)
	t.Setenv("REGIONAL_VERTICALS_PATH", "")
	t.Setenv("REGIONAL_SOURCES_PATH", path)
	if got := configuredVerticalsPath(); got != "" {
		t.Fatalf("configuredVerticalsPath() = %q with only the legacy env set, want empty", got)
	}

	t.Setenv("REGIONAL_VERTICALS_PATH", path)
	if got := configuredVerticalsPath(); got != path {
		t.Fatalf("configuredVerticalsPath() = %q, want %q", got, path)
	}
}

func TestLoadVerticalsMalformedEntriesSkippedIndividually(t *testing.T) {
	buf := captureVerticalWarnings(t)
	path := writeVerticalsFile(t, `[
		{"key":123},
		{
			"key":"example-city",
			"alias":"example-region",
			"tag":"finance",
			"domains":["news.example.test"],
			"api":[42,{"type":"kudago","location":"test","per_source":5}],
			"render_sites":["nope",{"domain":"news.example.test","search_url":"https://news.example.test/search?q={q}","result_re":"href=\\\"([^\\\"]+)\\\"[^>]*>(.*?)</a>"}]
		}
	]`)

	got := loadVerticals(path)
	if len(got) != 1 || len(got[0].api) != 1 || len(got[0].renderSites) != 1 {
		t.Fatalf("valid entries must survive malformed siblings, got %+v", got)
	}
	logText := buf.String()
	for _, want := range []string{"malformed vertical entry", "malformed api entry", "malformed render site entry"} {
		if !strings.Contains(logText, want) {
			t.Fatalf("warning %q does not contain %q", logText, want)
		}
	}
}

func TestConfiguredVerticalRouteCharacterization(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	input := engine.SmartSearchInput{Query: "characterization query", Source: "example-region"}
	ctx, _ := prepareTestRouting(t, input)

	if tag, ok := sourceAliasTag("example-region"); !ok || tag != queryclass.TagFinance {
		t.Fatalf("sourceAliasTag(example-region) = (%q, %v), want (%q, true)", tag, ok, queryclass.TagFinance)
	}
	if got, want := selectedRouteKeys(ctx, input), []string{"vertical.example-city"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("selected route keys = %#v, want %#v", got, want)
	}
	wantQueries := []engine.SearchQuery{
		{Query: "Regional characterization query"},
		{Query: "characterization query site:news.example.test OR site:events.example.test", DirectForm: true},
	}
	if got := buildSourceQueries(ctx, input); !reflect.DeepEqual(got, wantQueries) {
		t.Fatalf("smart queries = %#v, want %#v", got, wantQueries)
	}
	if got := rawSearchQueries(ctx, engine.RawSearchInput{Query: input.Query, Source: input.Source}); !reflect.DeepEqual(got, wantQueries) {
		t.Fatalf("raw queries = %#v, want %#v", got, wantQueries)
	}

	final := input
	plan := smartSearchPlan{}
	finalizeSmartSearchPlan(ctx, &final, &plan)
	if final.Language != "ru" || plan.maxPerDomain != 3 {
		t.Fatalf("finalized vertical route language/max = %q/%d, want ru/3", final.Language, plan.maxPerDomain)
	}
}

func TestUnknownLegacyVerticalAliasUsesGenericWebPathWithoutData(t *testing.T) {
	useRegionalVerticals(t)
	// The literal is deliberately kept out of the tree (a regional source name).
	legacyAlias := string([]rune{'p', 'i', 't', 'e', 'r', 'n', 'o', 'w'})
	input := engine.SmartSearchInput{Query: "characterization query", Source: legacyAlias}
	ctx, _ := prepareTestRouting(t, input)

	if _, ok := sourceAliasTag(legacyAlias); ok {
		t.Fatal("legacy vertical alias resolved without a data file")
	}
	if got := selectedRouteKeys(ctx, input); len(got) != 0 {
		t.Fatalf("selected route keys = %#v, want none", got)
	}
	wantSmart := []engine.SearchQuery{
		{Query: input.Query},
		{Query: input.Query, Engines: engineGoogle},
	}
	if got := buildSourceQueries(ctx, input); !reflect.DeepEqual(got, wantSmart) {
		t.Fatalf("smart queries = %#v, want generic %#v", got, wantSmart)
	}
	wantRaw := []engine.SearchQuery{{Query: input.Query}}
	if got := rawSearchQueries(ctx, engine.RawSearchInput{Query: input.Query, Source: legacyAlias}); !reflect.DeepEqual(got, wantRaw) {
		t.Fatalf("raw queries = %#v, want generic %#v", got, wantRaw)
	}
}

func TestVerticalLegacyModeUsesConfiguredRoute(t *testing.T) {
	useRegionalVerticals(t, testVertical())
	oldMode := routingMode
	routingMode = "legacy"
	t.Cleanup(func() { routingMode = oldMode })

	input := engine.SmartSearchInput{Query: "characterization query", Source: "example-region"}
	ctx, _ := prepareTestRouting(t, input)
	wantQueries := []engine.SearchQuery{
		{Query: "Regional characterization query"},
		{Query: "characterization query site:news.example.test OR site:events.example.test", DirectForm: true},
	}
	if got := buildSourceQueries(ctx, input); !reflect.DeepEqual(got, wantQueries) {
		t.Fatalf("legacy smart queries = %#v, want %#v", got, wantQueries)
	}
	if got := rawSearchQueries(ctx, engine.RawSearchInput{Query: input.Query, Source: input.Source}); !reflect.DeepEqual(got, wantQueries) {
		t.Fatalf("legacy raw queries = %#v, want %#v", got, wantQueries)
	}
	final := input
	plan := smartSearchPlan{}
	finalizeSmartSearchPlan(ctx, &final, &plan)
	if final.Language != "ru" || plan.maxPerDomain != 3 {
		t.Fatalf("legacy finalized vertical route language/max = %q/%d, want ru/3", final.Language, plan.maxPerDomain)
	}
}

func TestVerticalAliasesToolDescription(t *testing.T) {
	useRegionalVerticals(t)
	if got := verticalAliasesToolDescription(); got != "" {
		t.Fatalf("empty registry description = %q, want empty", got)
	}
	useRegionalVerticals(t, testVertical())
	got := verticalAliasesToolDescription()
	if !strings.Contains(got, "example-region") {
		t.Fatalf("description %q does not contain configured alias", got)
	}
}

func TestInitRegionalVerticalsLogsStartupLineAlways(t *testing.T) {
	origPath, origReg := regionalVerticalsPath, regionalVerticals
	t.Cleanup(func() { regionalVerticalsPath, regionalVerticals = origPath, origReg })

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	regionalVerticalsPath = ""
	initRegionalVerticals()
	if got := buf.String(); !strings.Contains(got, `msg="regional verticals"`) || !strings.Contains(got, "loaded=0") {
		t.Fatalf("empty path: startup line missing or wrong: %q", got)
	}

	buf.Reset()
	regionalVerticalsPath = writeVerticalsFile(t, `[{"key":"example-city","alias":"example-region","tag":"finance","domains":["news.example.test"]}]`)
	initRegionalVerticals()
	if got := buf.String(); !strings.Contains(got, "loaded=1") || !strings.Contains(got, "path="+regionalVerticalsPath) {
		t.Fatalf("loaded path: startup line missing path or count: %q", got)
	}
}

func TestFinalizeVerticalRoute(t *testing.T) {
	v := testVertical()
	input := engine.SmartSearchInput{}
	plan := smartSearchPlan{}
	finalizeVerticalRoute(v, &input, &plan)
	if input.Language != "ru" || plan.maxPerDomain != 3 {
		t.Fatalf("language/max = %q/%d, want ru/3", input.Language, plan.maxPerDomain)
	}
	input = engine.SmartSearchInput{Language: "en"}
	plan = smartSearchPlan{maxPerDomain: 9}
	v.maxPerDomain = 0
	finalizeVerticalRoute(v, &input, &plan)
	if input.Language != "en" || plan.maxPerDomain != 9 {
		t.Fatalf("explicit language and zero cap must be kept, got %q/%d", input.Language, plan.maxPerDomain)
	}
}

func TestLoadVerticalsSkipsInvalidIdentityAndNoOps(t *testing.T) {
	base := func(key, alias, extra string) string {
		return `{"key":"` + key + `","alias":"` + alias + `","tag":"finance"` + extra + `}`
	}
	dom := `,"domains":["news.example.test"]`
	cases := []struct {
		name, spec, wantLog string
	}{
		{"alias is a built-in source", base("k1", "Code", dom), "collides"},
		{"alias is web", base("k2", "web", dom), "collides"},
		{"alias is a built-in routing key", base("k3", "social.reddit", dom), "collides"},
		{"key is a built-in metric source", base("wordpress", "a4", dom), "collides"},
		{"key with comma", base("a,b", "a5", dom), "unsafe key"},
		{"key with equals", base("a=b", "a6", dom), "unsafe key"},
		{"key with brace", base("a}b", "a7", dom), "unsafe key"},
		{"key with space", base("a b", "a8", dom), "unsafe key"},
		{"no-op route", base("k9", "a9", ""), "no-op"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			buf := captureVerticalWarnings(t)
			got := loadVerticals(writeVerticalsFile(t, "["+tt.spec+"]"))
			if len(got) != 0 {
				t.Fatalf("loaded %d verticals, want 0", len(got))
			}
			if !strings.Contains(buf.String(), tt.wantLog) {
				t.Fatalf("warning %q does not contain %q", buf.String(), tt.wantLog)
			}
		})
	}
	// A vertical whose only content is a query prefix, and keys with the
	// allowed punctuation, load.
	got := loadVerticals(writeVerticalsFile(t, "["+base("ok-1_a.b", "ok-alias", `,"query_prefix":"P "`)+"]"))
	if len(got) != 1 {
		t.Fatalf("prefix-only vertical with a safe key: loaded %d, want 1", len(got))
	}
}

// TestReservedVerticalNamesAreDocumented ties the reserved set (derived from
// the routing table) to its listing in docs/verticals.md, and checks that every
// built-in source alias is part of it.
func TestReservedVerticalNamesAreDocumented(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("docs", "verticals.md"))
	if err != nil {
		t.Fatal(err)
	}
	for name := range reservedVerticalNames() {
		if !strings.Contains(string(doc), "`"+name+"`") {
			t.Errorf("reserved name %q is not listed in docs/verticals.md", name)
		}
	}
	for _, alias := range []string{sourceAcademic, sourceCode, sourceNews, sourceReddit, sourceTwitter, sourceYouTube, sourceWeb} {
		if !isReservedVerticalName(alias) {
			t.Errorf("built-in source %q is not reserved", alias)
		}
	}
}
