package queryclass

import "strings"

// Tag names one routing facet of a query. The set is closed and part of the
// public contract: callers may persist tags, so names are never renamed (add
// an alias instead) and unknown strings are rejected by ParseTag.
type Tag string

// Domain tags. A dot separates a child from its parent: a source serving
// "code" serves every "code.*".
const (
	TagCode          Tag = "code"
	TagCodeWordPress Tag = "code.wordpress"
	TagCodeClaude    Tag = "code.claude"
	TagCodeRepo      Tag = "code.repo"
	TagCodeLibDocs   Tag = "code.libdocs"
	TagCodeModel     Tag = "code.model"
	TagFinance       Tag = "finance"
	TagSPB           Tag = "spb"
	TagAcademic      Tag = "academic"
	TagSocial        Tag = "social"
	TagShopping      Tag = "shopping"
	TagNews          Tag = "news"
)

// Intent tags describe what the user wants done with the query rather than
// what it is about.
const (
	TagNavigational   Tag = "navigational"    // a site name or URL, "youtube login"
	TagLocal          Tag = "local"           // maps intent: "near me", opening hours
	TagSiteRestricted Tag = "site-restricted" // the query already carries site:
)

// allTags is the closed vocabulary; its order is the tie-break order of equal
// scores (see tagPriority).
var allTags = []Tag{
	TagCode, TagCodeWordPress, TagCodeClaude, TagCodeRepo, TagCodeModel, TagCodeLibDocs,
	TagFinance, TagSPB, TagAcademic, TagSocial, TagShopping, TagNews,
	TagNavigational, TagLocal, TagSiteRestricted,
}

// Tags returns the closed tag vocabulary, parents before children.
func Tags() []Tag { return append([]Tag(nil), allTags...) }

// ParseTag validates a caller-supplied tag string (case-insensitive).
func ParseTag(s string) (Tag, bool) {
	t := Tag(strings.ToLower(strings.TrimSpace(s)))
	for _, v := range allTags {
		if v == t {
			return t, true
		}
	}
	return "", false
}

// Within reports whether t equals parent or is one of its dotted children.
func (t Tag) Within(parent Tag) bool {
	return t == parent || strings.HasPrefix(string(t), string(parent)+".")
}

// IsIntent reports whether t is an intent tag (not a domain tag).
func (t Tag) IsIntent() bool {
	return t == TagNavigational || t == TagLocal || t == TagSiteRestricted
}

// Method records which layer produced a tag.
type Method string

// Methods.
const (
	MethodRules    Method = "rules"
	MethodEmbed    Method = "embed"
	MethodAsserted Method = "asserted"
	// MethodFallback is the metric label for a query that got no tag at all.
	MethodFallback Method = "fallback"
)

// TagScore is one tag with its confidence and origin.
type TagScore struct {
	Tag    Tag
	Score  float64
	Method Method
}

// Format is the answer shape the query asks for (the old DetectQueryType axis).
type Format int

// Formats.
const (
	FormatGeneral Format = iota
	FormatFact
	FormatComparison
	FormatList
	FormatHowTo
)

// String returns a stable lowercase name.
func (f Format) String() string {
	switch f {
	case FormatFact:
		return "fact"
	case FormatComparison:
		return "comparison"
	case FormatList:
		return "list"
	case FormatHowTo:
		return "howto"
	default:
		return "general"
	}
}

// Query is the classifier input. Only Text is required.
type Query struct {
	Text      string
	Lang      string // optional caller language; detected from Text when empty
	TimeRange string // optional freshness window ("day", "week", ...); non-empty sets Fresh
	// Asserted tags come from the caller (an explicit tags parameter or a
	// legacy source alias). They win outright with score 1.0 and skip the
	// domain rules; intent tags and Format are still computed. Unknown tags
	// are dropped.
	Asserted []Tag
}

// Result is the classification of one query.
type Result struct {
	Format Format
	// Tags are ordered by score, at most maxTags. Empty means "general".
	Tags  []TagScore
	Fresh bool
	Lang  string
	// Library is the canonical library ID when a code.libdocs tag came from
	// the rules ("react", "next.js"); empty otherwise. It replaces
	// text.ExtractLibraryName for callers that resolve library docs.
	Library string
}

// Has reports whether the result carries t or one of its children.
func (r Result) Has(t Tag) bool {
	for _, ts := range r.Tags {
		if ts.Tag.Within(t) {
			return true
		}
	}
	return false
}

// Top returns the highest-scoring tag, or "" for a general query.
func (r Result) Top() Tag {
	if len(r.Tags) == 0 {
		return ""
	}
	return r.Tags[0].Tag
}
