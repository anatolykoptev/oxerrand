package engine

import (
	"testing"
	"time"

	"github.com/markusmobius/go-dateparser/date"
)

func TestExtractNumericDatesCharacterization(t *testing.T) {
	now := time.Date(2026, 7, 13, 20, 0, 0, 0, time.UTC)
	utc := func(year int, month time.Month, day int) time.Time {
		return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	}

	tests := []struct {
		name string
		text string
		lang string
		want []date.Date
	}{
		{
			name: "empty input",
			text: "",
			lang: "en",
			want: nil,
		},
		{
			name: "unicode delimited year-first date also yields coarser dates",
			text: "«2026-07-12»",
			lang: "en",
			want: []date.Date{
				{Period: date.Day, Time: utc(2026, 7, 12)},
				{Period: date.Month, Time: utc(2026, 7, 1)},
				{Period: date.Year, Time: utc(2026, 1, 1)},
			},
		},
		{
			name: "compact dates in russian keep extraction order by format family",
			text: "RIA 20260712; WP 202607; ticket 28062026",
			lang: "ru",
			want: []date.Date{
				{Period: date.Day, Time: utc(2026, 7, 12)},
				{Period: date.Month, Time: utc(2026, 7, 1)},
				{Period: date.Day, Time: utc(2026, 6, 28)},
			},
		},
		{
			name: "compact ddmmyyyy is suppressed outside russian",
			text: "RIA 20260712; WP 202607; ticket 28062026",
			lang: "en",
			want: []date.Date{
				{Period: date.Day, Time: utc(2026, 7, 12)},
				{Period: date.Month, Time: utc(2026, 7, 1)},
			},
		},
		{
			name: "separated day month year uses locale parser then year fallback",
			text: "событие 30.06.2026",
			lang: "ru",
			want: []date.Date{
				{Locale: "ru", Period: date.Day, Time: utc(2026, 6, 30)},
				{Period: date.Year, Time: utc(2026, 1, 1)},
			},
		},
		{
			name: "mixed year-first separators skip day but keep month and year",
			text: "2026-07/12",
			lang: "en",
			want: []date.Date{
				{Period: date.Month, Time: utc(2026, 7, 1)},
				{Period: date.Year, Time: utc(2026, 1, 1)},
			},
		},
		{
			name: "year sanity bounds and zero year",
			text: "years 2015 2029 2026 0000",
			lang: "en",
			want: []date.Date{
				{Period: date.Year, Time: utc(2026, 1, 1)},
			},
		},
		{
			name: "invalid year-first day still exposes month and year matches",
			text: "2026-02-31",
			lang: "en",
			want: []date.Date{
				{Period: date.Month, Time: utc(2026, 2, 1)},
				{Period: date.Year, Time: utc(2026, 1, 1)},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractNumericDates(tt.text, tt.lang, now)
			if !sameDates(got, tt.want) {
				t.Fatalf("extractNumericDates() mismatch\ngot:  %#v\nwant: %#v", got, tt.want)
			}
		})
	}
}

func sameDates(got, want []date.Date) bool {
	if len(got) != len(want) {
		return false
	}
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	for i := range got {
		if got[i].Locale != want[i].Locale || got[i].Period != want[i].Period {
			return false
		}
		if !got[i].Time.Equal(want[i].Time) || got[i].Time.Location().String() != want[i].Time.Location().String() {
			return false
		}
	}
	return true
}
