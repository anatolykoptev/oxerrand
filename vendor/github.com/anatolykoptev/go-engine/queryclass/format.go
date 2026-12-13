package queryclass

// formatRule is one answer-format lexicon. Checked in formatOrder; the first
// match wins.
type formatRule struct {
	format   Format
	tokens   []string
	prefixes []string
	phrases  []phrase
}

func (r formatRule) matches(v view) bool {
	return v.anyToken(r.tokens) || v.anyPrefix(r.prefixes) || v.anyPhrase(r.phrases)
}

// Format lexicons, whole-token (the legacy text.DetectQueryType matched
// substrings, so "курсы английского" read as a price fact). Russian stems that
// carry endings are prefixes on purpose.
//
// Order differs from the legacy function in one place, deliberately: explicit
// comparison words are checked BEFORE fact, so "what is the difference
// between X and Y" is a comparison, not a fact. go-search carries its own
// isComparisonQuery to patch exactly that; this removes the need for it.
// "курс" alone is no longer a fact word ("курс python" is a course); it counts
// only in a currency phrase.
//
// The weak comparison words ("или", "лучше") still rank after fact, as before.
var (
	formatComparisonStrong = formatRule{
		format:   FormatComparison,
		tokens:   []string{"vs", "versus", "difference", "differences", "compare", "comparison", "разница", "разницу"},
		prefixes: []string{"сравн", "отличи"},
		phrases:  compilePhrases([]string{"чем отличается", "что лучше", "что выбрать"}),
	}
	formatFact = formatRule{
		format:   FormatFact,
		tokens:   []string{"цена", "стоимость", "когда", "дата", "население"},
		prefixes: []string{"price"},
		phrases:  compilePhrases([]string{"курс доллара", "курс евро", "курс валют", "курс рубля", "курс биткоина", "сколько стоит", "какой год", "who is", "кто такой", "кто это", "what is the", "какой размер"}),
	}
	formatComparisonWeak = formatRule{
		format: FormatComparison,
		tokens: []string{"или", "лучше"},
	}
	formatList = formatRule{
		format: FormatList,
		tokens: []string{
			"какие", "перечисли", "список", "назови", "топ", "top", "лучшие", "best", "list", "enumerate",
			"фреймворки", "frameworks", "инструменты", "tools", "альтернативы", "alternatives",
		},
	}
	formatHowTo = formatRule{
		format:   FormatHowTo,
		tokens:   []string{"как", "настроить", "установить", "сделать", "создать", "setup", "пошагово", "guide", "tutorial"},
		prefixes: []string{"install", "configur"},
		phrases:  compilePhrases([]string{"how to", "how do", "step by step"}),
	}
)

var formatOrder = []formatRule{formatComparisonStrong, formatFact, formatComparisonWeak, formatList, formatHowTo}

// DetectFormat returns the answer shape the query asks for.
func DetectFormat(text string) Format { return detectFormat(newView(text)) }

func detectFormat(v view) Format {
	for _, r := range formatOrder {
		if r.matches(v) {
			return r.format
		}
	}
	return FormatGeneral
}
