package engine

import (
	"errors"
	"time"
)

// ErrAccountNotFound is the sentinel a PostListing adapter's List func wraps
// (via %w) when the upstream account/handle does not exist. outlier_posts
// maps it to status="not_found" via errors.Is — never by matching error text,
// which would also match an unrelated "not found" message from a different
// failure and misclassify it.
var ErrAccountNotFound = errors.New("account not found")

// ShortPost is one short-form video/post from a platform adapter, normalised
// into the outlier-scoring domain.
//
// Value is the metric being scored (views in v1). A nil Value means the
// metric was unavailable for this post (e.g. the yt-dlp flat listing dropped
// it, or Data-API enrichment failed) — the post is excluded from the
// account's median baseline and its Lift, so downstream (ScoreAccount)
// treats a missing metric as "out of baseline", never as a false 0.
type ShortPost struct {
	ID          string
	URL         string
	PublishedAt time.Time // zero = unknown/unavailable
	DurationS   *int
	Value       *int64 // the scored metric (views in v1); nil excludes this post from ScoreAccount's baseline
	// ApproxValue holds an unreliable estimate (e.g. a TikTok-style rounded
	// count, or a YouTube flat-listing count for an id that videos.list
	// didn't return) for DISPLAY when Value is nil for that reason — never
	// for scoring. Set only when Value is nil specifically because exact
	// enrichment was unavailable for this one post, not for every "no
	// metric at all" case.
	ApproxValue *int64
	Likes       *int64
	Comments    *int64
	Shares      *int64
	Saves       *int64
	Caption     string // raw, untrusted third-party text — sanitised at assembly
}

// PostListing is the result of listing one account's recent posts.
type PostListing struct {
	Posts      []ShortPost
	Degraded   string // "" | "youtube_stats_unavailable"
	ProfileURL string
	Metric     string // MetricViews in v1
}

// MetricViews is the only scored metric in v1 (both TikTok and YouTube
// Shorts adapters score on views).
const MetricViews = "views"

// OutlierAccountResult.Status values.
const (
	OutlierStatusOK       = "ok"
	OutlierStatusNotFound = "not_found"
	OutlierStatusTimeout  = "timeout"
	OutlierStatusError    = "error"
)

// PostListing.Degraded values.
const (
	// DegradedYouTubeStatsUnavailable: the videos.list enrichment call
	// failed entirely — every row uses the flat listing's rounded views.
	DegradedYouTubeStatsUnavailable = "youtube_stats_unavailable"
	// DegradedYouTubeStatsPartial: videos.list succeeded, but at least one
	// id came back without exact statistics (deleted/private video, or a
	// partial-batch gap) — that row is excluded from the median baseline.
	DegradedYouTubeStatsPartial = "youtube_stats_partial"
)
