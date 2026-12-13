// marginalia_language_gate_test.go — Marginalia indexes English text only, so a
// non-English query must never start the Marginalia leg: gating at the config
// level means the capped daily budget is never consulted for a query the
// engine cannot usefully answer (#239 item 3).
package engine

import (
	"context"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/go-engine/metrics"
	"github.com/anatolykoptev/go-engine/search"
)

// captureSearchDirect records the DirectConfig SearchDirect hands to the
// vendored fan-out and returns immediately, so no network leg runs.
func captureSearchDirect(t *testing.T) func() search.DirectConfig {
	t.Helper()
	orig := searchDirectFn
	captured := make(chan search.DirectConfig, 1)
	searchDirectFn = func(_ context.Context, dcfg search.DirectConfig, _, _ string) ([]SearxngResult, search.DirectStats) {
		captured <- dcfg
		return nil, search.DirectStats{}
	}
	t.Cleanup(func() { searchDirectFn = orig })
	return func() search.DirectConfig { return <-captured }
}

func setupMarginaliaGateFetchers(t *testing.T) {
	t.Helper()
	origDirect := fetcherDirect
	origProxy := fetcherProxy
	origCfg := cfg
	t.Cleanup(func() {
		fetcherDirect = origDirect
		fetcherProxy = origProxy
		cfg = origCfg
	})
	fetcherDirect = fetch.New(
		fetch.WithTimeout(5*time.Second),
		fetch.WithDirectFirst(true),
	)
	fetcherProxy = fetch.New(fetch.WithTimeout(5 * time.Second))
	cfg.DirectFallbackBrowser = false
	cfg.DirectMarginalia = true
}

// TestSearchDirect_MarginaliaLanguageGate_NonEnglish asserts that Russian and
// other non-English queries reach the vendored fan-out with Marginalia
// disabled, so the leg never starts and never consults the daily budget.
//
// Falsification: delete the `if !isEnglishQuery(...) { dcfg.Marginalia = false }`
// block in SearchDirect and every case below goes RED.
// Falsification: deleting the ASCII-letter check makes the empty, digits and
// emoji rows RED.
func TestSearchDirect_MarginaliaLanguageGate_NonEnglish(t *testing.T) {
	setupMarginaliaGateFetchers(t)

	cases := []struct {
		name     string
		query    string
		language string
	}{
		{"russian query text", "лучшие рестораны в большом городе", ""},
		{"russian explicit language", "best restaurants", "ru"},
		{"russian explicit language ru-RU", "best restaurants", "ru-RU"},
		{"spanish query text", "¿cómo llegar al aeropuerto más cercano?", ""},
		{"chinese query text", "北京最好的餐厅是哪家", ""},
		{"non-english explicit language", "best restaurants in berlin", "de"},
		{"iso three-letter eng", "best coffee shops", "eng"},
		{"empty query", "", ""},
		{"empty query all language", "", "all"},
		{"digits only", "12345", ""},
		{"digits only all language", "12345", "all"},
		{"emoji only", "😀🚀✨", ""},
		{"emoji only all language", "😀🚀✨", "all"},
		{"arabic query text", "أفضل المطاعم", ""},
		{"arabic query text all language", "أفضل المطاعم", "all"},
		{"hebrew query text", "מסעדות טובות", ""},
		{"hebrew query text all language", "מסעדות טובות", "all"},
		{"greek query text", "καλύτερα εστιατόρια", ""},
		{"greek query text all language", "καλύτερα εστιατόρια", "all"},
		{"thai query text", "ร้านอาหารที่ดีที่สุด", ""},
		{"thai query text all language", "ร้านอาหารที่ดีที่สุด", "all"},
		{"korean query text", "최고의 레스토랑", ""},
		{"korean query text all language", "최고의 레스토랑", "all"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			get := captureSearchDirect(t)
			_, _ = SearchDirect(context.Background(), tc.query, tc.language, "")
			dcfg := get()
			if dcfg.Marginalia {
				t.Errorf("Marginalia must be disabled for %s (query %q, language %q)", tc.name, tc.query, tc.language)
			}
		})
	}
}

// TestSearchDirect_MarginaliaLanguageGate_EligibleEnglish is the positive
// control: an English query keeps the operator-enabled Marginalia leg on.
func TestSearchDirect_MarginaliaLanguageGate_EligibleEnglish(t *testing.T) {
	setupMarginaliaGateFetchers(t)

	cases := []struct {
		name     string
		query    string
		language string
	}{
		{"english query text", "best coffee shops in london", ""},
		{"english explicit language", "best coffee shops", "en"},
		{"all language english query", "best coffee shops", "all"},
		{"uppercase EN-US language", "best coffee shops", "EN-US"},
		{"lowercase en-GB language", "best coffee shops", "en-GB"},
		{"mixed symbols and latin", "C++ memory model", ""},
		{"digits and latin letters", "rtx 4090 review", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			get := captureSearchDirect(t)
			_, _ = SearchDirect(context.Background(), tc.query, tc.language, "")
			dcfg := get()
			if !dcfg.Marginalia {
				t.Errorf("Marginalia must stay enabled for %s (query %q, language %q)", tc.name, tc.query, tc.language)
			}
		})
	}
}

func TestMarginaliaSkipReason(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		language string
		want     string
	}{
		{"greek only all language", "καλύτερα εστιατόρια", "all", outcomeNoASCIILetter},
		{"digits only", "12345", "", outcomeNoASCIILetter},
		{"explicit russian", "best restaurants", "ru", outcomeNonEnglish},
		{"detected russian with latin", "linux лучшие рестораны", "", outcomeNonEnglish},
		{"detected spanish", "¿cómo llegar al aeropuerto más cercano?", "", outcomeNonEnglish},
		{"detected chinese with latin", "linux 北京最好的餐厅", "", outcomeNonEnglish},
		{"english query", "best coffee shops in london", "", ""},
		{"english explicit language", "best coffee shops", "en", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := marginaliaSkipReason(tc.query, tc.language); got != tc.want {
				t.Errorf("marginaliaSkipReason(%q, %q) = %q, want %q", tc.query, tc.language, got, tc.want)
			}
		})
	}
}

// Mutation: removing the count call in SearchDirect makes the enabled cases
// fail by assertion; counting when Marginalia was already disabled makes the
// operator-disabled case fail by assertion.
func TestSearchDirect_MarginaliaLanguageGateSkipCounted(t *testing.T) {
	setupMarginaliaGateFetchers(t)
	origReg := reg
	t.Cleanup(func() { reg = origReg })

	cases := []struct {
		name             string
		query            string
		language         string
		marginaliaConfig bool
		outcome          string
		want             int64
	}{
		{"enabled no ascii letter", "καλύτερα εστιατόρια", "all", true, outcomeNoASCIILetter, 1},
		{"enabled non english", "best restaurants", "ru", true, outcomeNonEnglish, 1},
		{"operator disabled", "καλύτερα εστιατόρια", "all", false, outcomeNoASCIILetter, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg = metrics.New()
			cfg.DirectMarginalia = tc.marginaliaConfig
			get := captureSearchDirect(t)
			_, _ = SearchDirect(context.Background(), tc.query, tc.language, "")
			_ = get()
			key := "source_result_total{source=marginalia,outcome=" + tc.outcome + "}"
			if got := reg.Value(key); got != tc.want {
				t.Errorf("%s = %d, want %d", key, got, tc.want)
			}
		})
	}
}
