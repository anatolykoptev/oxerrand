package engine

import (
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/anatolykoptev/go-kit/strutil"
	"github.com/markusmobius/go-dateparser"
	"github.com/markusmobius/go-dateparser/date"
)

// filterByRecency drops results whose title/URL/content contain dates that are
// clearly outside the requested time_range window. It is a guard layer on top
// of the source-level date filters (Bing/Yandex/DDG freshness), which are
// best-effort and frequently let archive pages through.
//
// The filter is fail-closed: when dates are found but none can prove the
// result is inside the window, the result is dropped. Only a result with no
// parseable date at all is kept (lack of evidence is not evidence of
// staleness).
//
// Rules:
//   - Title + URL are strong signals: if any date found there is outside the
//     window, the result is dropped immediately.
//   - If title/URL contain no dates, the description (Content) is parsed.
//     If any date in the description is outside the window, drop.
//   - If no dates are found at all, keep the result.
//
// Period coarseness is fail-closed: dates coarser than the range's maxPeriod
// (e.g. a year-only date for a day/week/month range) do not prove recency and
// are ignored; if only such coarse dates are present, the result is dropped
// (no date that can prove recency was found). The time_range mapping limits
// which periods are trusted:
//   - day, week   -> Second..Day
//   - month       -> Second..Month
//   - year        -> Second..Year
func filterByRecency(results []SearxngResult, timeRange, lang string) []SearxngResult {
	return filterByRecencyWithTime(results, timeRange, lang, time.Now())
}

func filterByRecencyWithTime(results []SearxngResult, timeRange, lang string, now time.Time) []SearxngResult {
	window, maxPeriod, ok := recencyWindow(timeRange, now)
	if !ok {
		return results
	}

	filtered := make([]SearxngResult, 0, len(results))
	for _, r := range results {
		if keepResult(&r, window, maxPeriod, lang, now) {
			filtered = append(filtered, r)
		}
	}

	dropped := len(results) - len(filtered)
	if dropped > 0 {
		slog.Info("pipeline: recency filter",
			slog.String("time_range", timeRange),
			slog.Int("dropped", dropped),
			slog.Int("kept", len(filtered)),
		)
	}
	return filtered
}

// recencyWindow returns the [start, end) window and the coarsest allowed period
// for the given SearXNG-style timeRange. ok is false when timeRange is empty
// or unrecognized.
func recencyWindow(timeRange string, now time.Time) (window timeRangeWindow, maxPeriod date.Period, ok bool) {
	now = now.UTC()
	switch strings.ToLower(timeRange) {
	case "day":
		return timeRangeWindow{start: now.AddDate(0, 0, -1), end: now}, date.Day, true
	case "week":
		return timeRangeWindow{start: now.AddDate(0, 0, -7), end: now}, date.Day, true
	case "month":
		return timeRangeWindow{start: now.AddDate(0, 0, -30), end: now}, date.Month, true
	case "year":
		return timeRangeWindow{start: now.AddDate(0, 0, -365), end: now}, date.Year, true
	}
	return timeRangeWindow{}, date.None, false
}

// timeRangeWindow is a half-open [start, end) recency interval.
type timeRangeWindow struct {
	start, end time.Time
}

// overlaps reports whether [start, end) overlaps [w.start, w.end).
func (w timeRangeWindow) overlaps(start, end time.Time) bool {
	return start.Before(w.end) && end.After(w.start)
}

// keepResult decides whether a single result survives the recency filter.
func keepResult(r *SearxngResult, window timeRangeWindow, maxPeriod date.Period, lang string, now time.Time) bool {
	// Strong signals first: title and URL. The parser locale is derived from
	// title/content (URLs are mostly ASCII and would bias detection to English).
	parserLang := resolveDateParserLang(r.Title+"\n"+r.Content, lang)
	strongText := r.Title + "\n" + r.URL
	status := classifyDates(strongText, window, maxPeriod, parserLang, now)
	if status == dateStatusOutside {
		return false
	}
	if status == dateStatusInside {
		return true
	}

	// No date in title/URL: inspect the description using its own language.
	parserLang = resolveDateParserLang(r.Content, parserLang)
	status = classifyDates(r.Content, window, maxPeriod, parserLang, now)
	return status != dateStatusOutside
}

type dateStatus int

const (
	dateStatusNone dateStatus = iota
	dateStatusInside
	dateStatusOutside
)

// classifyDates parses dates in text and returns whether at least one is
// inside the window, at least one is outside, or none were found.
func classifyDates(text string, window timeRangeWindow, maxPeriod date.Period, lang string, now time.Time) dateStatus {
	if strings.TrimSpace(text) == "" {
		return dateStatusNone
	}

	dates := extractDates(text, lang, now)
	if len(dates) == 0 {
		return dateStatusNone
	}

	hasInside := false
	for _, d := range dates {
		if d.Period == date.None {
			continue
		}
		if d.Period > maxPeriod {
			// Coarser than the requested range: cannot prove it fits.
			continue
		}
		start, end := periodRange(d.Time.UTC(), d.Period)
		if window.overlaps(start, end) {
			hasInside = true
		} else {
			return dateStatusOutside
		}
	}
	if hasInside {
		return dateStatusInside
	}
	return dateStatusOutside
}

// resolveDateParserLang picks a go-dateparser locale. The dominant language of
// the text is preferred over the caller-supplied lang, because per-result
// snippets can be in a different language than the original query.
func resolveDateParserLang(text, lang string) string {
	detected := strutil.DetectLang(text)
	switch detected {
	case strutil.LangRU:
		return "ru"
	case strutil.LangEN:
		return "en"
	}
	if lang != "" && lang != "all" && dateparser.IsKnownLocale(lang) {
		return lang
	}
	return "en"
}

// --- date extraction --------------------------------------------------------

// date-like patterns used in URLs and search snippets. They are intentionally
// narrow to avoid parsing version numbers like 1.2601.0 as years.
//
//nolint:gochecknoglobals
var (
	yearFirstDateRe = regexp.MustCompile(`(?i)(?:^|\D)(\d{4})([-/])(\d{1,2})([-/])(\d{1,2})(?:\D|$)`)
	yearMonthRe     = regexp.MustCompile(`(?i)(?:^|\D)(\d{4})([-/])(\d{1,2})(?:\D|$)`)
	yearOnlyRe      = regexp.MustCompile(`(?i)(?:^|\D)(\d{4})(?:\D|$)`)
	yyyymmRe        = regexp.MustCompile(`(?i)(?:^|\D)(\d{4})(\d{2})(?:\D|$)`)
	yyyymmddRe      = regexp.MustCompile(`(?i)(?:^|\D)(\d{4})(\d{2})(\d{2})(?:\D|$)`)
	ddmmyyyyRe      = regexp.MustCompile(`(?i)(?:^|\D)(\d{2})(\d{2})(\d{4})(?:\D|$)`)
	dayMonthYearRe  = regexp.MustCompile(`(?i)(?:^|\D)(\d{1,2})[-/.](\d{1,2})[-/.](\d{4})(?:\D|$)`)
)

const (
	minYearOffset = -10
	maxYearOffset = 2
)

// extractDates extracts all dates from text using go-dateparser for natural
// language plus deterministic regex parsing for numeric URL/snippet dates.
// A new parser is created per call because go-dateparser's state is not safe
// to share across goroutines.
func extractDates(text, lang string, now time.Time) []date.Date {
	dates := searchWithLanguage(text, lang, now)
	dates = append(dates, extractNumericDates(text, lang, now)...)
	return dates
}

// searchWithLanguage extracts natural-language dates ("July 2026", "9 июля 2026",
// "2026-06-30" as a word, etc.) with go-dateparser. NoSpacesTime is disabled
// because it aggressively mis-preads numbers like 2601.03267 as dates.
func searchWithLanguage(text, lang string, now time.Time) []date.Date {
	parser := &dateparser.Parser{
		ParserTypes: []dateparser.ParserType{
			dateparser.RelativeTime,
			dateparser.AbsoluteTime,
		},
	}
	cfg := &dateparser.Configuration{
		CurrentTime:        now,
		DefaultTimezone:    time.UTC,
		TryPreviousLocales: false,
	}

	results, err := parser.SearchWithLanguage(cfg, lang, text)
	if err != nil || len(results) == 0 {
		return nil
	}

	dates := make([]date.Date, 0, len(results))
	for _, r := range results {
		if isSaneDate(r.Date, cfg.CurrentTime) {
			dates = append(dates, r.Date)
		}
	}
	return dates
}

// extractNumericDates parses numeric date forms that go-dateparser's search
// misses when embedded in URLs or punctuation: 2026-06-30, 2026/06/30,
// 2026-06, 20260712, 30.06.2026, etc.
func extractNumericDates(text, lang string, now time.Time) []date.Date {
	var dates []date.Date

	// YYYY-MM-DD, YYYY/MM/DD, YYYY-MM-01, YYYY/MM/01 (word boundaries).
	dates = append(dates, matchLayoutDates(yearFirstDateRe, text, now, date.Day, func(m []string) (string, string) {
		if m[2] != m[4] {
			return "", ""
		}
		return "2006" + m[2] + "01" + m[4] + "02", m[1] + m[2] + m[3] + m[4] + m[5]
	})...)

	// YYYY-MM, YYYY/MM (month precision).
	dates = append(dates, matchLayoutDates(yearMonthRe, text, now, date.Month, func(m []string) (string, string) {
		return "2006" + m[2] + "01", m[1] + m[2] + m[3]
	})...)

	// YYYYMMDD without separators (e.g. RIA Novosti "20260712").
	dates = append(dates, matchLayoutDates(yyyymmddRe, text, now, date.Day, func(m []string) (string, string) {
		return "20060102", m[1] + m[2] + m[3]
	})...)

	// YYYYMM without separators (e.g. WordPress-style slugs like "202607").
	dates = append(dates, matchLayoutDates(yyyymmRe, text, now, date.Month, func(m []string) (string, string) {
		return "200601", m[1] + m[2]
	})...)

	// DDMMYYYY without separators (e.g. Russian ticket sites "28062026").
	// Restricted to Russian because it is ambiguous with MMDDYYYY.
	if lang == "ru" {
		dates = append(dates, matchLayoutDates(ddmmyyyyRe, text, now, date.Day, func(m []string) (string, string) {
			return "02012006", m[1] + m[2] + m[3]
		})...)
	}

	// DD.MM.YYYY, DD/MM/YYYY, DD-MM-YYYY (locale-aware).
	dates = append(dates, dayMonthYearDates(text, lang, now)...)

	// Stand-alone 4-digit years (last, so they do not shadow more precise matches).
	dates = append(dates, yearOnlyDates(text, now)...)

	return dates
}

// matchLayoutDates collects dates of the given period from every match of re.
// layoutOf maps a submatch to a time.Parse layout and value; an empty layout
// skips the match. Dates failing the sanity window are dropped.
func matchLayoutDates(re *regexp.Regexp, text string, now time.Time, p date.Period, layoutOf func(m []string) (layout, value string)) []date.Date {
	var dates []date.Date
	for _, m := range re.FindAllStringSubmatch(text, -1) {
		layout, value := layoutOf(m)
		if layout == "" {
			continue
		}
		t, err := time.Parse(layout, value)
		if err == nil && isSaneDate(date.Date{Period: p, Time: t}, now) {
			dates = append(dates, date.Date{Period: p, Time: t})
		}
	}
	return dates
}

func dayMonthYearDates(text, lang string, now time.Time) []date.Date {
	var dates []date.Date
	for _, m := range dayMonthYearRe.FindAllStringSubmatch(text, -1) {
		s := m[1] + "." + m[2] + "." + m[3]
		dt, err := parseDateWithLocale(s, lang, now)
		if err == nil && isSaneDate(date.Date{Period: dt.Period, Time: dt.Time}, now) {
			dates = append(dates, dt)
		}
	}
	return dates
}

func yearOnlyDates(text string, now time.Time) []date.Date {
	var dates []date.Date
	nowYear := now.Year()
	for _, m := range yearOnlyRe.FindAllStringSubmatch(text, -1) {
		year := 0
		if _, err := parseIntBounded(m[1], 0, 9999); err == nil {
			year = parseIntFast(m[1])
		}
		if year == 0 {
			continue
		}
		if year >= nowYear+minYearOffset && year <= nowYear+maxYearOffset {
			t := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
			dates = append(dates, date.Date{Period: date.Year, Time: t})
		}
	}
	return dates
}

// parseDateWithLocale uses go-dateparser.Parse with the locale set; it handles
// ambiguous day/month ordering by locale.
func parseDateWithLocale(s, lang string, now time.Time) (date.Date, error) {
	parser := &dateparser.Parser{
		ParserTypes: []dateparser.ParserType{
			dateparser.RelativeTime,
			dateparser.AbsoluteTime,
		},
	}
	cfg := &dateparser.Configuration{
		CurrentTime:        now,
		DefaultTimezone:    time.UTC,
		TryPreviousLocales: false,
		Languages:          []string{lang},
	}
	if !dateparser.IsKnownLocale(lang) {
		cfg.Languages = []string{"en"}
	}
	return parser.Parse(cfg, s)
}

// isSaneDate rejects obviously bogus/future dates (arXiv IDs, version numbers)
// while allowing the normal recency range plus a small future tolerance.
func isSaneDate(d date.Date, now time.Time) bool {
	if d.IsZero() {
		return false
	}
	t := d.Time.UTC()
	year := t.Year()
	nowYear := now.Year()
	if year < nowYear+minYearOffset || year > nowYear+maxYearOffset {
		return false
	}
	return true
}

// periodRange returns the half-open [start, end) interval that the parsed date
// with the given period covers. For a Day period it is the full day; for a
// Month period it is the full month; for a Year period it is the full year.
func periodRange(t time.Time, p date.Period) (start, end time.Time) {
	t = t.UTC()
	switch p {
	case date.Second:
		return t.Truncate(time.Second), t.Truncate(time.Second).Add(time.Second)
	case date.Minute:
		return t.Truncate(time.Minute), t.Truncate(time.Minute).Add(time.Minute)
	case date.Hour:
		return t.Truncate(time.Hour), t.Truncate(time.Hour).Add(time.Hour)
	case date.Day:
		d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		return d, d.AddDate(0, 0, 1)
	case date.Month:
		d := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
		return d, d.AddDate(0, 1, 0)
	case date.Year:
		d := time.Date(t.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
		return d, d.AddDate(1, 0, 0)
	default:
		return t, t
	}
}

// parseIntBounded and parseIntFast are small helpers for year parsing.
func parseIntBounded(s string, min, max int) (int, error) {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, strconv.ErrRange
		}
		n = n*10 + int(c-'0')
		if n > max {
			return 0, strconv.ErrRange
		}
	}
	if n < min {
		return 0, strconv.ErrRange
	}
	return n, nil
}

func parseIntFast(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
