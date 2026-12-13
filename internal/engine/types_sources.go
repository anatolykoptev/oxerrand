package engine

import "time"

// --- HackerNews types ---

// HNSearchInput is the input for the hn_search tool.
type HNSearchInput struct {
	Query     string `json:"query" jsonschema:"Search query for HackerNews discussions"`
	Language  string `json:"language,omitempty" jsonschema:"Language code for the answer (default: all)"`
	TimeRange string `json:"time_range,omitempty" jsonschema:"Time filter: day, week, month, year"`
}

// HNResult represents a single HackerNews result.
type HNResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Author      string `json:"author"`
	Points      int    `json:"points"`
	NumComments int    `json:"num_comments"`
	CreatedAt   string `json:"created_at"`
	Snippet     string `json:"snippet,omitempty"`
	ObjectID    string `json:"-"` // internal: HN story ID for comment fetching
}

// HNSearchOutput is the structured output for hn_search.
type HNSearchOutput struct {
	Query   string     `json:"query"`
	Results []HNResult `json:"results"`
	Summary string     `json:"summary"`
}

// --- HuggingFace types ---

// HFModelSearchInput is the input for the hf_model_search tool.
type HFModelSearchInput struct {
	Query    string `json:"query" jsonschema:"Search query (e.g. 'Russian speech recognition', 'small vision language model', 'image segmentation')"`
	Task     string `json:"task,omitempty" jsonschema:"Filter by task: text-generation, automatic-speech-recognition, image-classification, text-to-image, image-to-text, text2text-generation, token-classification, sentence-similarity, etc."`
	Library  string `json:"library,omitempty" jsonschema:"Filter by library: transformers, diffusers, gguf, llama.cpp, timm, sentence-transformers, etc. Use 'gguf' to find quantized models for local inference."`
	Sort     string `json:"sort,omitempty" jsonschema:"Sort by: trending (default), likes, downloads, updated"`
	Limit    int    `json:"limit,omitempty" jsonschema:"Max results (default: 20, max: 50)"`
	Language string `json:"language,omitempty" jsonschema:"Language code for the answer (default: all)"`
}

// HFDatasetSearchInput is the input for the hf_dataset_search tool.
type HFDatasetSearchInput struct {
	Query    string `json:"query" jsonschema:"Search query (e.g. 'Russian speech dataset', 'instruction tuning', 'code generation')"`
	Sort     string `json:"sort,omitempty" jsonschema:"Sort by: trending (default), likes, downloads, updated"`
	Limit    int    `json:"limit,omitempty" jsonschema:"Max results (default: 20, max: 50)"`
	Language string `json:"language,omitempty" jsonschema:"Language code for the answer (default: all)"`
}

// HFDataset is a structured representation of a HuggingFace dataset.
type HFDataset struct {
	ID        string   `json:"id"`
	Author    string   `json:"author"`
	URL       string   `json:"url"`
	Likes     int      `json:"likes"`
	Downloads int      `json:"downloads"`
	Tags      []string `json:"tags,omitempty"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

// HFDatasetSearchOutput is the structured output for hf_dataset_search.
type HFDatasetSearchOutput struct {
	Query    string      `json:"query"`
	Datasets []HFDataset `json:"datasets"`
	Summary  string      `json:"summary"`
}

// HFModel is a structured representation of a HuggingFace model.
type HFModel struct {
	ID        string   `json:"id"`
	Author    string   `json:"author"`
	Task      string   `json:"task,omitempty"`
	URL       string   `json:"url"`
	Likes     int      `json:"likes"`
	Downloads int      `json:"downloads"`
	Tags      []string `json:"tags,omitempty"`
	Library   string   `json:"library,omitempty"`
	Gated     bool     `json:"gated,omitempty"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

// HFModelSearchOutput is the structured output for hf_model_search.
type HFModelSearchOutput struct {
	Query   string    `json:"query"`
	Models  []HFModel `json:"models"`
	Summary string    `json:"summary"`
}

// --- YouTube types ---

type YouTubeSearchInput struct {
	Query    string `json:"query" jsonschema:"Search query"`
	Language string `json:"language,omitempty" jsonschema:"Transcript language code (default: en). Also used for search language."`
	Limit    int    `json:"limit,omitempty" jsonschema:"Max videos to fetch transcripts for (default: 3, max: 5)"`
}

type YouTubeVideo struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	URL        string `json:"url"`
	Snippet    string `json:"snippet,omitempty"`
	Transcript string `json:"transcript,omitempty"`
	ChunkCount int    `json:"chunk_count,omitempty"`
	// UploadedAt is the canonical publish time parsed from the YouTube Data API
	// (snippet.publishedAt, RFC3339) or yt-dlp (YYYYMMDD, added in P1).
	// Zero value means the date was unavailable or failed to parse (graceful: no date → no recency boost).
	UploadedAt time.Time `json:"uploaded_at,omitempty"`
	// Views is the canonical view count.
	// Scrape path: populated from viewCountText.simpleText via parseViewCount (P1).
	// Data-API path: 0 unless enriched by fetchVideoStatistics (dormant without YOUTUBE_API_KEY).
	// Zero value means the count was unavailable; authorityBoost returns 1.0 (neutral) for Views=0.
	Views int64 `json:"views,omitempty"`
}

type YouTubeSearchOutput struct {
	Query   string         `json:"query"`
	Videos  []YouTubeVideo `json:"videos"`
	Summary string         `json:"summary"`
}

// --- YouTube Transcript types ---

// TranscriptInput is the input for the youtube_transcript tool.
type TranscriptInput struct {
	VideoID  string `json:"video_id" jsonschema:"YouTube video ID (e.g. dQw4w9WgXcQ)"`
	Query    string `json:"query,omitempty" jsonschema:"Search query to find relevant transcript sections. Returns most relevant chunks by semantic similarity."`
	Language string `json:"language,omitempty" jsonschema:"Transcript language code (default: en)"`
	Offset   int    `json:"offset,omitempty" jsonschema:"Chunk offset for pagination (default: 0)"`
	Limit    int    `json:"limit,omitempty" jsonschema:"Max chunks to return (default: 5 for search mode or 10 for pagination)"`
}

// TranscriptOutput is the output of the youtube_transcript tool.
type TranscriptOutput struct {
	VideoID    string                  `json:"video_id"`
	Summary    string                  `json:"summary,omitempty"`
	Chunks     []TranscriptOutputChunk `json:"chunks,omitempty"`
	ChunkCount int                     `json:"chunk_count"`
	HasMore    bool                    `json:"has_more,omitempty"`
}

// TranscriptOutputChunk is a chunk without embedding (for output).
type TranscriptOutputChunk struct {
	Index int    `json:"index"`
	Text  string `json:"text"`
}

// --- YouTube Metadata types ---

// YouTubeMetadataInput is the input for the youtube_metadata tool.
type YouTubeMetadataInput struct {
	Target string `json:"target" jsonschema:"YouTube video URL, video ID, playlist URL, channel URL, or bare @handle"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Max playlist/channel entries to return (default: 50, max: 200). Ignored for single-video targets."`
}

// YouTubeMetadataOutput is the structured output for the youtube_metadata tool.
// For single-video targets (Kind=\"video\"): video metadata fields are populated.
// For playlist/channel targets (Kind=\"playlist\" or \"channel\"): Entries is populated.
type YouTubeMetadataOutput struct {
	Kind        string                 `json:"kind"`
	VideoID     string                 `json:"video_id,omitempty"`
	Title       string                 `json:"title,omitempty"`
	Channel     string                 `json:"channel,omitempty"`
	ChannelID   string                 `json:"channel_id,omitempty"`
	UploadDate  string                 `json:"upload_date,omitempty"`
	Duration    int                    `json:"duration,omitempty"`
	ViewCount   int64                  `json:"view_count,omitempty"`
	LikeCount   int64                  `json:"like_count,omitempty"`
	Description string                 `json:"description,omitempty"`
	Tags        []string               `json:"tags,omitempty"`
	Categories  []string               `json:"categories,omitempty"`
	WebpageURL  string                 `json:"webpage_url,omitempty"`
	Entries     []YouTubeMetadataEntry `json:"entries,omitempty"`
}

// YouTubeMetadataEntry is a single item in a playlist or channel listing.
type YouTubeMetadataEntry struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	Duration int    `json:"duration,omitempty"`
	// ViewCount is the view count reported by yt-dlp's flat-playlist listing.
	// nil when yt-dlp did not report a count for this entry (channel-tab
	// entries, or an extractor that omits it). Added for outlier_posts, which
	// also fixes a pre-existing gap in the general youtube action=metadata
	// channel listing (it never surfaced views before).
	ViewCount *int64 `json:"view_count,omitempty"`
}

// --- YouTube Channel Harvest types ---

// ChannelHarvestInput is the input for the youtube_channel_harvest tool.
type ChannelHarvestInput struct {
	// Target is the YouTube channel URL, @handle, or playlist URL to harvest.
	Target string `json:"target" jsonschema:"YouTube channel URL, @handle, or playlist URL to harvest"`
	// Limit is the max number of videos to enumerate (default 50, max 200).
	Limit int `json:"limit,omitempty" jsonschema:"Max videos to enumerate (default 50, max 200)"`
	// Concurrency is the number of parallel transcript fetches (default 4, max 8).
	Concurrency int `json:"concurrency,omitempty" jsonschema:"Parallel transcript fetches (default 4, max 8)"`
	// Language is the transcript language preference.
	Language string `json:"language,omitempty" jsonschema:"Transcript language code (default: en)"`
	// Query enables corpus-level synthesis: the LLM synthesises an answer across all transcripts.
	Query string `json:"query,omitempty" jsonschema:"Optional: synthesize a corpus-level answer across all transcripts"`
	// Refresh is reserved for P1 metadata-cache bypass (currently a no-op — enumerate is always live).
	Refresh bool `json:"refresh,omitempty" jsonschema:"Reserved for P1: bypass enumeration cache (currently no-op)"`
}

// ChannelHarvestOutput is the structured output for the youtube_channel_harvest tool.
type ChannelHarvestOutput struct {
	// Target is the original harvest target passed in.
	Target string `json:"target"`
	// Kind is the detected target type: "channel", "playlist", or "video".
	Kind string `json:"kind"`
	// Discovered is the count of video entries returned by the enumeration.
	Discovered int `json:"discovered"`
	// Items holds the per-video harvest result (one per discovered video).
	Items []HarvestItem `json:"items"`
	// OK is the count of successfully transcribed videos.
	OK int `json:"ok"`
	// Skipped is the count of permanently skipped videos (no subtitles, private, etc.).
	Skipped int `json:"skipped"`
	// Failed is the count of transiently-failed videos.
	Failed int `json:"failed"`
	// Partial is true when any item is non-ok (Skipped > 0 or Failed > 0).
	Partial bool `json:"partial"`
	// Synthesis is the corpus-level LLM answer when query was provided. Empty on LLM failure.
	Synthesis string `json:"synthesis,omitempty"`
}

// HarvestItem is the per-video result of a channel harvest.
type HarvestItem struct {
	// VideoID is the YouTube video ID.
	VideoID string `json:"video_id"`
	// Title is the video title from the channel listing.
	Title string `json:"title"`
	// Status is "ok", "skipped" (permanent), or "failed" (transient).
	Status string `json:"status"`
	// Reason qualifies the non-ok status: "no_subs", "private", "unavailable",
	// "bot_blocked", "timeout", or "pipeline_fail".
	Reason string `json:"reason,omitempty"`
	// Summary is the transcript summary (populated on status="ok").
	Summary string `json:"summary,omitempty"`
	// ChunkCount is the number of transcript chunks produced (populated on status="ok").
	ChunkCount int `json:"chunk_count,omitempty"`
}

// --- YouTube consolidated tool types ---
//
// The 4 former youtube_search/youtube_transcript/youtube_metadata/
// youtube_channel_harvest MCP tools were consolidated into one "youtube"
// tool dispatched by Action. YouTubeInput/YouTubeOutput wrap the 8 existing
// per-action Input/Output structs verbatim — no changes to their fields or
// to internal/engine/sources, which still returns the per-action Output
// types directly.

// YouTubeInput is the input for the consolidated "youtube" tool. Exactly one
// of Search/Transcript/Metadata/Harvest must be set, matching Action.
type YouTubeInput struct {
	Action     string                `json:"action" jsonschema:"One of: search, transcript, metadata, harvest"`
	Search     *YouTubeSearchInput   `json:"search,omitempty" jsonschema:"Required when action=search"`
	Transcript *TranscriptInput      `json:"transcript,omitempty" jsonschema:"Required when action=transcript"`
	Metadata   *YouTubeMetadataInput `json:"metadata,omitempty" jsonschema:"Required when action=metadata"`
	Harvest    *ChannelHarvestInput  `json:"harvest,omitempty" jsonschema:"Required when action=harvest"`
}

// YouTubeOutput is the output of the consolidated "youtube" tool. Exactly one
// of Search/Transcript/Metadata/Harvest is populated, matching Action.
type YouTubeOutput struct {
	Action     string                 `json:"action"`
	Search     *YouTubeSearchOutput   `json:"search,omitempty"`
	Transcript *TranscriptOutput      `json:"transcript,omitempty"`
	Metadata   *YouTubeMetadataOutput `json:"metadata,omitempty"`
	Harvest    *ChannelHarvestOutput  `json:"harvest,omitempty"`
}

// --- outlier_posts types ---

// OutlierAccountInput is one account to fetch and score.
type OutlierAccountInput struct {
	Platform string `json:"platform" jsonschema:"Platform: tiktok or youtube"`
	Handle   string `json:"handle" jsonschema:"Account handle (with or without a leading @) or, for youtube, a UC... channel id"`
}

// OutlierPostsInput is the input for the outlier_posts tool.
type OutlierPostsInput struct {
	Accounts []OutlierAccountInput `json:"accounts" jsonschema:"1-10 accounts (after dedupe on platform+canonical handle) to fetch and score"`
	Posts    int                   `json:"posts,omitempty" jsonschema:"Recent posts per account, clamped to [20,50] (default 30)"`
	// MinLift is a pointer so an explicit 0 ("every row") is distinguishable
	// from the field being omitted (default 1.5).
	MinLift *float64 `json:"min_lift,omitempty" jsonschema:"Minimum lift to include a post, clamped to [0,100] (default 1.5). 0 includes every row, including posts with no lift."`
}

// OutlierPost is one scored post in an account's listing.
type OutlierPost struct {
	ID          string   `json:"id"`
	URL         string   `json:"url"`
	PublishedAt string   `json:"published_at,omitempty"` // RFC3339; empty when unknown
	AgeHours    *float64 `json:"age_hours"`
	DurationS   *int     `json:"duration_s"`
	Views       *int64   `json:"views"`
	// ViewsApprox marks a rounded view count (no exact enrichment for this
	// row); such a row is excluded from the baseline and has no lift.
	ViewsApprox bool     `json:"views_approx,omitempty"`
	Likes       *int64   `json:"likes"`
	Comments    *int64   `json:"comments"`
	Shares      *int64   `json:"shares"`
	Saves       *int64   `json:"saves"`
	Lift        *float64 `json:"lift"`
	Label       string   `json:"label,omitempty"`
	// Caption is set only on labelled (mild/strong/huge) rows, to bound
	// response size — sanitised (control/bidi/zero-width stripped) and
	// truncated to <=200 runes. Untrusted third-party text.
	Caption string `json:"caption,omitempty"`
}

// OutlierAccountResult is one account's fetch+score result.
type OutlierAccountResult struct {
	Platform   string `json:"platform"`
	Handle     string `json:"handle"`
	ProfileURL string `json:"profile_url,omitempty"`
	// Status is one of: ok, not_found, timeout, error.
	Status string `json:"status"`
	// Error is the first line of the failure, redacted and truncated,
	// populated only when Status != "ok".
	Error string `json:"error,omitempty"`
	// Degraded is "" or "youtube_stats_unavailable". Always present (never
	// omitted) so a caller can rely on degraded=="" meaning "not degraded"
	// without also checking for key absence.
	Degraded string `json:"degraded"`
	Metric   string `json:"metric,omitempty"`
	// N is the number of posts in the median baseline (posts with the
	// metric present). Median is nil when N == 0. Median is a float64, not
	// an integer: an even-n baseline's true median is frequently a .5 value.
	N      int      `json:"n"`
	Median *float64 `json:"median"`
	// Posts is always present (never omitted) on an "ok" account — an
	// empty slice (min_lift filtered every row) marshals as [], not a
	// dropped key, so a caller can distinguish "no rows passed the filter"
	// from "this account was never fetched".
	Posts []OutlierPost `json:"posts"`
}

// OutlierPostsOutput is the structured output for outlier_posts.
type OutlierPostsOutput struct {
	Accounts []OutlierAccountResult `json:"accounts"`
}
