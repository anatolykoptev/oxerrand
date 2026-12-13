package engine

import (
	"github.com/anatolykoptev/go-engine/llm"
	"github.com/anatolykoptev/go-engine/pipeline"
	"github.com/anatolykoptev/go-engine/queryclass"
	"github.com/anatolykoptev/go-engine/sources"
	"github.com/anatolykoptev/go-engine/text"
)

// --- Type aliases mapping go-search types to go-engine types ---

type SearxngResult = sources.Result
type LLMStructuredOutput = llm.StructuredOutput
type FactItem = llm.FactItem
type SourceItem = pipeline.SourceItem
type SmartSearchOutput = pipeline.SearchOutput
type OutputOpts = pipeline.OutputOpts
type QueryType = text.QueryType
type QueryDomain = text.QueryDomain

// Constant aliases for query types.
const (
	QtGeneral    = text.QtGeneral
	QtFact       = text.QtFact
	QtComparison = text.QtComparison
	QtList       = text.QtList
	QtHowTo      = text.QtHowTo
)

// Constant aliases for query domains.
const (
	QdGeneral     = text.QdGeneral
	QdWordPress   = text.QdWordPress
	QdClaudeCode  = text.QdClaudeCode
	QdGitHubRepo  = text.QdGitHubRepo
	QdLibDocs     = text.QdLibDocs
	QdHuggingFace = text.QdHuggingFace
)

// QueryTypeForFormat adapts the queryclass format axis to the legacy query
// type used by the LLM instruction table.
func QueryTypeForFormat(format queryclass.Format) QueryType {
	switch format {
	case queryclass.FormatFact:
		return QtFact
	case queryclass.FormatComparison:
		return QtComparison
	case queryclass.FormatList:
		return QtList
	case queryclass.FormatHowTo:
		return QtHowTo
	default:
		return QtGeneral
	}
}

// --- Domain-specific input types (go-search only) ---

type YouTubeOpts struct {
	VideoLimit   int `json:"video_limit,omitempty" jsonschema:"Max videos to search (default 5, cap 10)"`
	ProcessLimit int `json:"process_limit,omitempty" jsonschema:"Max videos to fetch transcripts for (default 3, cap 5)"`
}

type SmartSearchInput struct {
	Query          string       `json:"query" jsonschema:"Search query"`
	Tags           []string     `json:"tags,omitempty" jsonschema:"Optional routing tags (validated closed vocabulary)"`
	Language       string       `json:"language,omitempty" jsonschema:"Language code (default: all)"`
	TimeRange      string       `json:"time_range,omitempty" jsonschema:"Time filter: day, month, year"`
	Depth          string       `json:"depth,omitempty" jsonschema:"Search depth: fast (snippets only, ~2s), medium (fetched sources + extractive answer, ~5s), deep (iterative follow-ups + deepest rerank, ~8s). Default: balanced"`
	Source         string       `json:"source,omitempty" jsonschema:"Search source: web (default), academic (arXiv + Scholar + PubMed), news, code (GitHub + StackOverflow + Context7), reddit, twitter, youtube (video transcripts), or a configured regional vertical alias"`
	YouTube        *YouTubeOpts `json:"youtube,omitempty" jsonschema:"YouTube source tuning (only when source=youtube)"`
	IncludeMedia   bool         `json:"include_media,omitempty" jsonschema:"Allow image/video/social domains (IMDB, Instagram, TikTok, Pinterest, Facebook, X/Twitter, YouTube) in results. Default false: those domains are filtered as non-informational. Set true for entertainment/celebrity/pop-culture queries where they are the primary source."`
	BoardDiscovery bool         `json:"board_discovery,omitempty" jsonschema:"Relax per-domain dedup cap for ATS board-host discovery (jobs.lever.co, boards.greenhouse.io, job-boards.greenhouse.io, jobs.ashbyhq.com). When true, many results from the same board host survive dedup instead of being capped at 2. Use for ATS slug discovery; leave false for general research queries."`
}

type RawSearchInput struct {
	Query        string   `json:"query" jsonschema:"Search query"`
	Tags         []string `json:"tags,omitempty" jsonschema:"Optional routing tags (validated closed vocabulary)"`
	Language     string   `json:"language,omitempty" jsonschema:"Language code (default: all)"`
	TimeRange    string   `json:"time_range,omitempty" jsonschema:"Time filter: day, month, year"`
	Source       string   `json:"source,omitempty" jsonschema:"Search source: web (default, SERP only), academic (arXiv), code (GitHub repositories + StackOverflow + Context7 — repo links, not code fragments), twitter, youtube (video search, no transcripts). When set, API sources are merged into SERP results before the limit cap. Default web: SERP-only, unchanged behavior."`
	Limit        int      `json:"limit,omitempty" jsonschema:"Max results to return (default: 20, hard cap: 100)"`
	IncludeMedia bool     `json:"include_media,omitempty" jsonschema:"Allow image/video/social domains (IMDB, Instagram, TikTok, Pinterest, Facebook, X/Twitter, YouTube, etc.) in results. Default false: those domains are filtered as non-informational. Set true for entertainment/celebrity/pop-culture queries where they are the primary source."`
}

type URLReadInput struct {
	URL       string `json:"url" jsonschema:"URL to fetch"`
	MaxLength int    `json:"max_length,omitempty" jsonschema:"Max characters (default: 4000, hard cap: 20000)"`
}

type WPDevSearchInput struct {
	Query     string `json:"query" jsonschema:"WordPress development search query"`
	Language  string `json:"language,omitempty" jsonschema:"Language code (default: all)"`
	TimeRange string `json:"time_range,omitempty" jsonschema:"Time filter: day, month, year"`
}

// --- Domain-specific output types (go-search only) ---

// RoutingInfo echoes the classifier decision that routed the request.
type RoutingInfo struct {
	Tags       []string `json:"tags"`
	Method     string   `json:"method"`
	Confidence float64  `json:"confidence"`
}

// ResearchOutput is the research tool output: the pipeline answer plus the
// routing decision that selected its sources.
type ResearchOutput struct {
	Query           string       `json:"query"`
	Answer          string       `json:"answer"`
	Facts           []FactItem   `json:"facts"`
	Sources         []SourceItem `json:"sources"`
	LLMSkipped      bool         `json:"llm_skipped,omitempty"`
	DegradeReason   string       `json:"degrade_reason,omitempty"`
	CoveredAspects  []string     `json:"covered_aspects,omitempty"`
	IteratedQueries []string     `json:"iterated_queries,omitempty"`
	Routing         RoutingInfo  `json:"routing"`
}

// NewResearchOutput carries a pipeline output into the research tool's public shape.
func NewResearchOutput(out SmartSearchOutput, routing RoutingInfo) ResearchOutput {
	return ResearchOutput{
		Query:           out.Query,
		Answer:          out.Answer,
		Facts:           out.Facts,
		Sources:         out.Sources,
		LLMSkipped:      out.LLMSkipped,
		DegradeReason:   out.DegradeReason,
		CoveredAspects:  out.CoveredAspects,
		IteratedQueries: out.IteratedQueries,
		Routing:         routing,
	}
}

type RawSearchOutput struct {
	Query   string          `json:"query"`
	Routing RoutingInfo     `json:"routing"`
	Total   int             `json:"total"`
	Results []RawResultItem `json:"results"`
	// Degraded is the in-band failure signal: HTTP stays 200, but the result set
	// could not be trusted as authoritative. It is set ONLY for failures the
	// collection seam can observe in-band (see DegradeReason for the causes), and
	// is NEVER set for a healthy zero-hit (sources answered, nothing matched →
	// Total=0, Degraded=false; this is what kills the prior false-422).
	//
	// Degraded=true fires on two observable conditions:
	//   - ctx expired / cancelled before any source returned → ctx_deadline
	//   - Collect returned a hard error, which covers:
	//       • all direct scraper legs blocked (DirectStats.Attempted>0 && OK==0,
	//         DC-IP / ТСПУ censorship block) → sources_failed
	//       • a configured SearXNG leg failed and nothing came back → sources_failed
	//
	// Consumer guidance: treat Degraded=true as "do not trust this
	// result set". Degraded=false with Total=0 is a genuine zero-hit (sources
	// answered, nothing matched) — not a failure. Note: Total=0 alone is NOT a
	// reliable healthy-zero signal — an all-Empty direct fan-out (soft-block /
	// ТСПУ) yields Degraded=true with Total=0. Always check Degraded first.
	Degraded bool `json:"degraded"`
	// DegradeReason is the machine-readable cause when Degraded is true, drawn
	// from the snake_case DegradeReason vocabulary (DegradeReasonSourcesFailed /
	// DegradeReasonContextDeadline). Empty when Degraded is false.
	DegradeReason string `json:"degrade_reason,omitempty"`
}

// DegradeReason values for raw_web_search collection-stage failures. They extend
// the machine-readable DegradeReason vocabulary the research pipeline already
// uses on SmartSearchOutput (rerank_scored_zero / llm_unavailable / llm_empty —
// see pipeline_degrade.go). raw_web_search degrades only at source collection
// (it never reranks or calls an LLM), so it needs collection-level reasons the
// existing LLM/rerank tags do not cover. Same snake_case string vocabulary — not
// a parallel enum type.
const (
	// DegradeReasonSourcesFailed: Collect returned a hard error — either a
	// configured SearXNG leg failed, OR every direct scraper leg was blocked
	// (DirectStats.Attempted>0 && OK==0, DC-IP / censorship degraded mode).
	// The latter path is now LIVE even when SEARXNG_URL is empty (go-engine
	// v1.50.0 DirectStats closes the formerly-dormant direct-scraper gap).
	DegradeReasonSourcesFailed = "sources_failed"
	// DegradeReasonContextDeadline: the request context expired / was cancelled
	// before any source returned (no results came back).
	DegradeReasonContextDeadline = "ctx_deadline"
)

type RawResultItem struct {
	Title       string  `json:"title"`
	Description string  `json:"description"`
	URL         string  `json:"url"`
	Score       float64 `json:"score"`
}

type URLReadOutput struct {
	URL       string `json:"url"`
	Title     string `json:"title,omitempty"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
}

// --- Flight search types ---

type FlightSearchInput struct {
	From     string `json:"from" jsonschema:"Origin airport IATA code (e.g. SFO)"`
	To       string `json:"to" jsonschema:"Destination airport IATA code (e.g. DCA, IAD, BWI)"`
	Depart   string `json:"depart" jsonschema:"Departure date (YYYY-MM-DD)"`
	Return   string `json:"return,omitempty" jsonschema:"Return date for roundtrip (YYYY-MM-DD). Omit for one-way."`
	Adults   int    `json:"adults,omitempty" jsonschema:"Number of adult passengers (default: 1)"`
	Class    string `json:"cabin,omitempty" jsonschema:"Cabin class: economy (default), business, first, premium_economy"`
	Currency string `json:"currency,omitempty" jsonschema:"Currency code (default: USD)"`
	Language string `json:"language,omitempty" jsonschema:"Language code for the answer (default: all)"`
}

type FlightOffer struct {
	FromAirport     string   `json:"from_airport"`
	ToAirport       string   `json:"to_airport"`
	Departure       string   `json:"departure"`
	Arrival         string   `json:"arrival"`
	Duration        string   `json:"duration"`
	Stops           int      `json:"stops"`
	Airlines        []string `json:"airlines"`
	PriceTotal      string   `json:"price_total"`
	Currency        string   `json:"currency"`
	ReturnDeparture string   `json:"return_departure,omitempty"`
	ReturnArrival   string   `json:"return_arrival,omitempty"`
	ReturnDuration  string   `json:"return_duration,omitempty"`
	ReturnStops     int      `json:"return_stops,omitempty"`
	BookingURL      string   `json:"booking_url"`
}

type FlightSearchOutput struct {
	Query  string        `json:"query"`
	Offers []FlightOffer `json:"offers"`
	Source string        `json:"source"`
}

// --- Twitter types ---

// TwitterSearchInput is the legacy twitter_search tool input — kept as a
// compat alias over the consolidated `twitter` tool's search_tweets action.
type TwitterSearchInput struct {
	Query string `json:"query" jsonschema:"Twitter search query"`
	Limit int    `json:"limit,omitempty" jsonschema:"Max tweets to return (default: 20, max: 50)"`
}

type TwitterSearchOutput struct {
	Query  string      `json:"query"`
	Total  int         `json:"total"`
	Tweets []TweetItem `json:"tweets"`
}

type TweetItem struct {
	ID       string `json:"id"`
	AuthorID string `json:"author_id"`
	Author   string `json:"author,omitempty"` // @handle
	Text     string `json:"text"`
	URL      string `json:"url"`
	Likes    int    `json:"likes"`
	Retweets int    `json:"retweets"`
	Replies  int    `json:"replies,omitempty"`
	Views    int    `json:"views,omitempty"`
	// "" when the tweet carries no timestamp — never a fake year-0001 value.
	CreatedAt string `json:"created_at"`
}

type TwitterInput struct {
	Action   string `json:"action" jsonschema:"One of: search_tweets, search_users, user, user_tweets, tweet"`
	Query    string `json:"query,omitempty" jsonschema:"search_tweets / search_users: search text"`
	Mode     string `json:"mode,omitempty" jsonschema:"search_tweets: latest (default) or top"`
	Username string `json:"username,omitempty" jsonschema:"user / user_tweets: handle without @"`
	URL      string `json:"url,omitempty" jsonschema:"tweet: post URL https://x.com/user/status/ID"`
	TweetID  string `json:"tweet_id,omitempty" jsonschema:"tweet: numeric tweet ID (alternative to url)"`
	Limit    int    `json:"limit,omitempty" jsonschema:"max items (default 10, max 25)"`
}

type TwitterUserItem struct {
	ID        string `json:"id"`
	Handle    string `json:"handle"`
	Name      string `json:"name"`
	Bio       string `json:"bio,omitempty"`
	Followers int    `json:"followers"`
	Following int    `json:"following"`
	Tweets    int    `json:"tweets"`
	Verified  bool   `json:"verified"`
	URL       string `json:"url"`
}

type TwitterOutput struct {
	Action  string            `json:"action"`
	User    *TwitterUserItem  `json:"user,omitempty"`
	Users   []TwitterUserItem `json:"users,omitempty"`
	Tweets  []TweetItem       `json:"tweets,omitempty"`
	Replies []TweetItem       `json:"replies,omitempty"`
}

// --- Threads types ---

type ThreadsInput struct {
	Action   string `json:"action" jsonschema:"One of: search_posts, search_users, user, user_threads, thread"`
	Query    string `json:"query,omitempty" jsonschema:"search_posts / search_users: search text"`
	Mode     string `json:"mode,omitempty" jsonschema:"search_posts: top (default) or recent"`
	Username string `json:"username,omitempty" jsonschema:"user / user_threads: handle without @"`
	URL      string `json:"url,omitempty" jsonschema:"thread: post URL https://www.threads.com/@user/post/CODE"`
	Limit    int    `json:"limit,omitempty" jsonschema:"max items (default 10, max 25)"`
}

type ThreadsPostItem struct {
	URL         string `json:"url"`
	Author      string `json:"author"`
	Text        string `json:"text"`
	CreatedAt   string `json:"created_at"`
	Likes       int    `json:"likes"`
	Replies     int    `json:"replies"`
	Reposts     int    `json:"reposts"`
	ChainLength int    `json:"chain_length"`
}

type ThreadsUserItem struct {
	Username  string `json:"username"`
	FullName  string `json:"full_name"`
	Bio       string `json:"bio,omitempty"`
	Followers int    `json:"followers"`
	Verified  bool   `json:"verified"`
	URL       string `json:"url"`
}

type ThreadsOutput struct {
	Action  string            `json:"action"`
	User    *ThreadsUserItem  `json:"user,omitempty"`
	Users   []ThreadsUserItem `json:"users,omitempty"`
	Posts   []ThreadsPostItem `json:"posts,omitempty"`
	Replies []ThreadsPostItem `json:"replies,omitempty"`
}
