package engine

import (
	"testing"
	"time"

	"github.com/markusmobius/go-dateparser/date"
)

func mustParse(t *testing.T, layout, s string) time.Time {
	t.Helper()
	v, err := time.Parse(layout, s)
	if err != nil {
		t.Fatalf("parse %q with %q: %v", s, layout, err)
	}
	return v
}

func TestRecencyWindow(t *testing.T) {
	now := mustParse(t, "2006-01-02 15:04", "2026-07-13 20:00")

	w, p, ok := recencyWindow("day", now)
	if !ok || p != date.Day {
		t.Fatalf("expected day window, got ok=%v p=%v", ok, p)
	}
	if w.start != mustParse(t, "2006-01-02 15:04", "2026-07-12 20:00") {
		t.Fatalf("day start wrong: %v", w.start)
	}

	w, p, ok = recencyWindow("month", now)
	if !ok || p != date.Month {
		t.Fatalf("expected month window, got ok=%v p=%v", ok, p)
	}
	if w.start != mustParse(t, "2006-01-02 15:04", "2026-06-13 20:00") {
		t.Fatalf("month start wrong: %v", w.start)
	}

	_, _, ok = recencyWindow("", now)
	if ok {
		t.Fatalf("expected empty time_range to be ignored")
	}
}

func TestFilterByRecencyKeepsRecentDropsOld(t *testing.T) {
	now := mustParse(t, "2006-01-02 15:04", "2026-07-13 20:00")

	results := []SearxngResult{
		{Title: "Город, Июль 2026", URL: "https://events.example.test/"},
		{Title: "Билеты на концерты, Июль 2025", URL: "https://tickets.example.test/events/archive/2025/7"},
		{Title: "Афиша города", URL: "https://news.example.test/articles/2026-06-30/afisha"},
		{Title: "Концерт 9 июля 2026", URL: "https://example.com/"},
		{Title: "OpenAI GPT-5", URL: "https://example.com/openai"},
		{Title: "Updated on July 9, 2026", URL: "https://publicnow.com/"},
	}

	filtered := filterByRecencyWithTime(results, "month", "ru", now)
	if len(filtered) != 5 {
		t.Fatalf("expected 5 kept for month, got %d: %+v", len(filtered), titles(filtered))
	}

	filtered = filterByRecencyWithTime(results, "day", "ru", now)
	if len(filtered) != 1 {
		t.Fatalf("expected 1 kept for day, got %d: %+v", len(filtered), titles(filtered))
	}
}

func TestFilterByRecencyKeepsWhenNoDate(t *testing.T) {
	now := mustParse(t, "2006-01-02 15:04", "2026-07-13 20:00")
	results := []SearxngResult{
		{Title: "OpenAI Finally Launched GPT-5", URL: "https://example.com/"},
	}

	filtered := filterByRecencyWithTime(results, "day", "en", now)
	if len(filtered) != 1 {
		t.Fatalf("expected result without dates to be kept for day, got %d", len(filtered))
	}
}

func TestFilterByRecencyRespectsPeriodCoarseness(t *testing.T) {
	now := mustParse(t, "2006-01-02 15:04", "2026-07-13 20:00")

	// Title has only a year; for day/week/month it is too coarse to prove
	// recency, so the result should be dropped.
	results := []SearxngResult{
		{Title: "Chatbase [2026]", URL: "https://example.com/"},
	}

	for _, tr := range []string{"day", "week", "month"} {
		filtered := filterByRecencyWithTime(results, tr, "en", now)
		if len(filtered) != 0 {
			t.Fatalf("expected year-only title to be dropped for %s, got %d", tr, len(filtered))
		}
	}

	// For year range the year 2026 is inside the window.
	filtered := filterByRecencyWithTime(results, "year", "en", now)
	if len(filtered) != 1 {
		t.Fatalf("expected year-only title to be kept for year, got %d", len(filtered))
	}
}

func TestFilterByRecencyURLDate(t *testing.T) {
	now := mustParse(t, "2006-01-02 15:04", "2026-07-13 20:00")

	results := []SearxngResult{
		{Title: "Афиша", URL: "https://news.example.test/articles/2026-06-30/afisha-goroda-na-iyul-2026"},
		{Title: "Афиша", URL: "https://news.example.test/articles/2026-07-12/afisha-goroda-na-iyul-2026"},
	}

	filtered := filterByRecencyWithTime(results, "day", "ru", now)
	if len(filtered) != 1 || filtered[0].URL != results[1].URL {
		t.Fatalf("expected only 2026-07-12 URL for day, got %+v", filtered)
	}

	filtered = filterByRecencyWithTime(results, "month", "ru", now)
	if len(filtered) != 2 {
		t.Fatalf("expected both URLs for month, got %d", len(filtered))
	}
}

func TestFilterByRecencyNumericDDMMYYYY(t *testing.T) {
	now := mustParse(t, "2006-01-02 15:04", "2026-07-13 20:00")

	results := []SearxngResult{
		{Title: "Билеты на концерты 06.12.2025 19:00", URL: "https://tickets.example.test/"},
		{Title: "Афиша 12.07.2026 19:00", URL: "https://events.example.test/"},
	}

	filtered := filterByRecencyWithTime(results, "month", "ru", now)
	if len(filtered) != 1 || filtered[0].Title != results[1].Title {
		t.Fatalf("expected only 12.07.2026 for month, got %+v", filtered)
	}
}

func TestFilterByRecencyArxivIDNotMisparsed(t *testing.T) {
	now := mustParse(t, "2006-01-02 15:04", "2026-07-13 20:00")

	results := []SearxngResult{
		{Title: "arXiv:2601.03267", URL: "https://arxiv.org/abs/2601.03267"},
		{Title: "arXiv:2501.03267", URL: "https://arxiv.org/abs/2501.03267"},
	}

	// arXiv IDs contain years, but the IDs themselves are not publication
	// dates. The filter should not find a date and keep the result.
	for _, tr := range []string{"day", "month", "year"} {
		filtered := filterByRecencyWithTime(results, tr, "en", now)
		if len(filtered) != 2 {
			t.Fatalf("expected arXiv IDs to be kept for %s, got %d", tr, len(filtered))
		}
	}
}

func TestFilterByRecencyNoSeparatorDates(t *testing.T) {
	now := mustParse(t, "2006-01-02 15:04", "2026-07-13 03:00")

	results := []SearxngResult{
		{Title: "RIA 20260712", URL: "https://ria.ru/20260712/afisha"},
		{Title: "OpenAI GPT-5.6 Full Release 202607", URL: "https://example.com/"},
		{Title: "JDFlag в городе 28062026", URL: "https://tickets.example.test/237419-jdflag-rip-rep-v-gorode-28062026"},
	}

	// 20260712 (July 12) inside day window (July 12 03:00 .. July 13 03:00).
	filtered := filterByRecencyWithTime(results, "day", "ru", now)
	if len(filtered) != 1 || filtered[0].Title != results[0].Title {
		t.Fatalf("expected only YYYYMMDD for day, got %+v", titles(filtered))
	}

	// 202607 (July 2026) and 28062026 (June 28) are inside month window
	// (June 13 .. July 13).
	filtered = filterByRecencyWithTime(results, "month", "ru", now)
	if len(filtered) != 3 {
		t.Fatalf("expected all 3 for month, got %d: %+v", len(filtered), titles(filtered))
	}

	// 28062026 (June 28) is outside week window (July 6 .. July 13), and
	// 202607 is too coarse for week (maxPeriod=Day).
	filtered = filterByRecencyWithTime(results, "week", "ru", now)
	if len(filtered) != 1 {
		t.Fatalf("expected week to keep only RIA, got %d: %+v", len(filtered), titles(filtered))
	}

	// 202607 (Month) is too coarse for day/week and should be dropped when
	// no finer date is present.
	filtered = filterByRecencyWithTime([]SearxngResult{results[1]}, "day", "en", now)
	if len(filtered) != 0 {
		t.Fatalf("expected YYYYMM to be dropped for day, got %d", len(filtered))
	}
}

// TestFilterByRecencyMixedDateDescriptionIsFailClosed covers #176: when a
// description (Content) contains a mix of inside-window and outside-window
// dates and title/URL have no dates, the result is DROPPED (fail-closed —
// any outside date in the description drops the result, matching the
// title/URL rule and the doc on filterByRecency).
func TestFilterByRecencyMixedDateDescriptionIsFailClosed(t *testing.T) {
	now := mustParse(t, "2006-01-02 15:04", "2026-07-13 20:00")

	results := []SearxngResult{
		// Title has no date; description has July 2026 (inside month) and
		// July 2025 (outside month). Fail-closed: drop.
		{
			Title:   "Концерты в городе",
			URL:     "https://events.example.test/",
			Content: "Билеты на концерт 12 июля 2026. Архив: июль 2025.",
		},
	}

	filtered := filterByRecencyWithTime(results, "month", "ru", now)
	if len(filtered) != 0 {
		t.Fatalf("expected mixed-date description to be dropped (fail-closed), got %d: %+v",
			len(filtered), titles(filtered))
	}
}

func titles(rs []SearxngResult) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Title
	}
	return out
}
