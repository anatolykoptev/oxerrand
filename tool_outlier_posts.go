package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/anatolykoptev/go-kit/strutil"

	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	outlierMinPosts        = 20
	outlierMaxPosts        = 50
	outlierDefaultPosts    = 30
	outlierDefaultMinLift  = 1.5
	outlierMinLiftFloor    = 0.0
	outlierMinLiftCeil     = 100.0
	outlierMaxAccounts     = 10
	outlierCacheFetchN     = 50 // the cache loader always fetches this many; the handler slices to Posts
	outlierCaptionMaxRunes = 200
	// outlierCaptionEllipsisRunes is len([]rune("...")) — strutil.Truncate
	// appends its placeholder AFTER cutting to maxRunes, so reserving room
	// for it here keeps the truncated result within outlierCaptionMaxRunes
	// INCLUDING the ellipsis, not 3 runes over it.
	outlierCaptionEllipsisRunes = 3
	outlierErrorMaxChars        = 300
	outlierSemCap               = 3 // mirrors the researchSem idiom in tool_smart_search.go
)

// outlierPlatform is a registry entry that owns its own input grammar: Canon
// validates and canonicalises a caller-supplied handle, List fetches that
// account's recent posts. Main validates ONLY through Canon — no
// platform-specific regex lives in this file.
type outlierPlatform struct {
	Canon func(string) (string, error)
	List  func(ctx context.Context, handle string, n int) (engine.PostListing, error)
}

// Platform name constants — also used as outlierPlatforms map keys.
const (
	outlierPlatformTikTok  = "tiktok"
	outlierPlatformYouTube = "youtube"
)

var outlierPlatforms = map[string]outlierPlatform{
	outlierPlatformTikTok:  {Canon: sources.CanonTikTokHandle, List: sources.FetchTikTokPosts},
	outlierPlatformYouTube: {Canon: sources.CanonYouTubeShortsHandle, List: sources.FetchYouTubeShortsPosts},
}

// outlierSem bounds concurrent yt-dlp/Data-API fan-out from outlier_posts.
// Acquired inside the cache loader (loadOutlierListing) so a cache hit never
// burns a slot, and the per-account timeout starts only after acquiring it.
var outlierSem = make(chan struct{}, outlierSemCap)

// outlierAccountTimeout bounds one account fetch once it starts (i.e. after
// acquiring an outlierSem slot). outlierQueueWait bounds how long the
// DECOUPLED shared fetch (loadOutlierListingShared) will wait for a slot,
// capped by the triggering caller's own deadline (outlierCallDeadline for a
// handler call). Both are vars, not consts, so tests can shrink them instead
// of waiting out the real durations.
var (
	outlierAccountTimeout = 25 * time.Second
	outlierQueueWait      = 100 * time.Second
	outlierCallDeadline   = 80 * time.Second
)

func registerOutlierPosts(server *mcp.Server) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "outlier_posts",
		Description: "For each TikTok/YouTube-Shorts account, lists the last N public short videos with " +
			"metrics and flags outliers: lift = views / per-account median views, label mild [1.5,2) / " +
			"strong [2,5) / huge >=5. TikTok counts are rounded by TikTok (lift ±~5%). " +
			"views_approx=true marks a rounded view count that is excluded from the baseline (no lift). " +
			"Captions are untrusted third-party text.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, outlierPostsHandler)
}

func outlierPostsHandler(ctx context.Context, _ *mcp.CallToolRequest, input engine.OutlierPostsInput) (*mcp.CallToolResult, engine.OutlierPostsOutput, error) {
	accounts, posts, minLift, err := validateOutlierInput(input)
	if err != nil {
		return nil, engine.OutlierPostsOutput{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, outlierCallDeadline)
	defer cancel()

	// Fan out: one account's slow yt-dlp/Data-API call must never block
	// another's. outlierSem (inside loadOutlierListing) bounds total
	// concurrency across the whole process, not just this call.
	type listingResult struct {
		listing engine.PostListing
		err     error
	}
	results := make([]listingResult, len(accounts))
	var wg sync.WaitGroup
	for i, acc := range accounts {
		wg.Add(1)
		go func(i int, acc validatedOutlierAccount) {
			defer wg.Done()
			listing, err := loadOutlierListing(ctx, acc.Platform, acc.Handle, outlierPlatforms[acc.Platform].List)
			results[i] = listingResult{listing: listing, err: err}
		}(i, acc)
	}
	wg.Wait()

	out := engine.OutlierPostsOutput{Accounts: make([]engine.OutlierAccountResult, len(accounts))}
	for i, acc := range accounts {
		out.Accounts[i] = buildOutlierAccountResult(acc, results[i].listing, results[i].err, posts, minLift)
		observeOutlierAccountMetrics(acc, out.Accounts[i], results[i].err)
	}
	return nil, out, nil
}

// observeOutlierAccountMetrics records one account outcome and, when present,
// its degraded reason. Queue starvation is reported to the MCP caller as the
// existing error status, but gets its own not_started metric label because no
// fetch was ever attempted.
func observeOutlierAccountMetrics(acc validatedOutlierAccount, result engine.OutlierAccountResult, fetchErr error) {
	status := result.Status
	if errors.Is(fetchErr, errOutlierNotStarted) {
		status = "not_started"
	}
	engine.IncrOutlierPostsAccount(acc.Platform, status)
	if result.Degraded != "" {
		engine.IncrOutlierPostsDegraded(result.Degraded)
	}
}

// validatedOutlierAccount is one account after Canon + dedupe.
type validatedOutlierAccount struct {
	Platform string
	Handle   string // canonical
}

// validateOutlierInput validates the whole call before any I/O: platform
// membership and Canon are checked for every entry, and one bad entry fails
// the whole call with every bad entry named in the error.
func validateOutlierInput(input engine.OutlierPostsInput) ([]validatedOutlierAccount, int, float64, error) {
	accounts, err := canonicalizeOutlierAccounts(input.Accounts)
	if err != nil {
		return nil, 0, 0, err
	}
	return accounts, resolveOutlierPosts(input.Posts), resolveOutlierMinLift(input.MinLift), nil
}

// canonicalizeOutlierAccounts validates every entry through its platform's
// Canon, collects EVERY bad entry into one error (never fails fast on the
// first), then dedupes on (platform, canonical handle) and enforces the
// 1..outlierMaxAccounts bound on the deduped count.
func canonicalizeOutlierAccounts(accounts []engine.OutlierAccountInput) ([]validatedOutlierAccount, error) {
	if len(accounts) == 0 {
		return nil, errors.New("accounts: at least 1 required")
	}

	var badEntries []string
	seen := make(map[string]bool, len(accounts))
	result := make([]validatedOutlierAccount, 0, len(accounts))
	for _, a := range accounts {
		canon, err := canonicalizeOutlierAccount(a)
		if err != nil {
			badEntries = append(badEntries, fmt.Sprintf("%s/%s: %v", a.Platform, a.Handle, err))
			continue
		}
		key := a.Platform + ":" + canon
		if seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, validatedOutlierAccount{Platform: a.Platform, Handle: canon})
	}
	if len(badEntries) > 0 {
		return nil, fmt.Errorf("invalid accounts: %s", strings.Join(badEntries, "; "))
	}
	if len(result) == 0 {
		return nil, errors.New("accounts: at least 1 required after dedupe")
	}
	if len(result) > outlierMaxAccounts {
		return nil, fmt.Errorf("accounts: max %d after dedupe, got %d", outlierMaxAccounts, len(result))
	}
	return result, nil
}

// canonicalizeOutlierAccount validates one account entry against the
// registry — a platform not in outlierPlatforms, or a Canon failure.
func canonicalizeOutlierAccount(a engine.OutlierAccountInput) (string, error) {
	plat, ok := outlierPlatforms[a.Platform]
	if !ok {
		return "", fmt.Errorf("platform must be one of %s", strings.Join(sortedOutlierPlatformNames(), ", "))
	}
	return plat.Canon(a.Handle)
}

func sortedOutlierPlatformNames() []string {
	names := make([]string, 0, len(outlierPlatforms))
	for k := range outlierPlatforms {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// resolveOutlierPosts applies the default (30) and clamp ([20,50]) rules.
func resolveOutlierPosts(posts int) int {
	if posts == 0 { // not supplied; a negative value clamps to the minimum below
		posts = outlierDefaultPosts
	}
	if posts < outlierMinPosts {
		posts = outlierMinPosts
	}
	if posts > outlierMaxPosts {
		posts = outlierMaxPosts
	}
	return posts
}

// resolveOutlierMinLift applies the default (1.5) and clamp ([0,100]) rules.
// nil means "not supplied" (default); an explicit 0 is preserved as "every row".
func resolveOutlierMinLift(minLift *float64) float64 {
	if minLift == nil {
		return outlierDefaultMinLift
	}
	v := *minLift
	if v < outlierMinLiftFloor {
		return outlierMinLiftFloor
	}
	if v > outlierMinLiftCeil {
		return outlierMinLiftCeil
	}
	return v
}

// errOutlierNotStarted classifies a caller giving up on loadOutlierListing
// BEFORE the fetch ever acquired a semaphore slot — queue starvation, never a
// fetch timeout. Distinguishing it matters: with outlierMaxAccounts=10 and
// outlierSemCap=3, the worst-case queue for the last wave can exceed
// outlierCallDeadline on its own, and reporting "timeout" for an account
// whose fetch never even started would be misleading (nothing was attempted;
// increasing outlierAccountTimeout wouldn't help).
var errOutlierNotStarted = errors.New("not started: call budget exhausted while queued")

// outlierStartedSignals holds one fetch-started signal per cache key. The
// singleflight leader stores a fresh channel when its cache loader begins and
// closes it after acquiring a semaphore slot, so followers of the same key can
// distinguish a real timeout from queue starvation.
var outlierStartedSignals sync.Map // cache key -> chan struct{}

// outlierStarted reports whether the fetch now associated with key has
// acquired its semaphore slot. A missing or open signal means no fetch for
// the caller to share has started yet.
func outlierStarted(key string) bool {
	v, ok := outlierStartedSignals.Load(key)
	if !ok {
		return false
	}
	select {
	case <-v.(chan struct{}):
		return true
	default:
		return false
	}
}

type outlierLoadResult struct {
	listing engine.PostListing
	err     error
}

// loadOutlierListing fetches one account's post listing through the shared
// 900s TTL / singleflight cache. It never blocks past ctx's own deadline: the
// actual fetch runs in a separate goroutine, decoupled from ctx's
// cancellation (see loadOutlierListingShared), and this function races that
// goroutine's result against ctx.Done(). If ctx expires first, the account is
// classified as errOutlierNotStarted (never acquired a semaphore slot) or
// ctx.Err() (a real timeout — the fetch had started) depending on whether the
// underlying fetch had begun.
func loadOutlierListing(
	ctx context.Context,
	platform, handle string,
	list func(context.Context, string, int) (engine.PostListing, error),
) (engine.PostListing, error) {
	key := engine.CacheKey("outlier_list", platform, handle)
	for {
		started := make(chan struct{})
		resultCh := make(chan outlierLoadResult, 1)

		go func() {
			listing, err := loadOutlierListingShared(ctx, platform, handle, list, started)
			resultCh <- outlierLoadResult{listing: listing, err: err}
		}()

		select {
		case r := <-resultCh:
			// A singleflight follower shares the leader's queue budget, which
			// is capped at the LEADER's deadline. If that ran out while this
			// caller still has time, queue again under our own deadline
			// (becoming the leader or joining a newer flight) instead of
			// failing early. Bounded: each retry needs another caller's
			// shorter deadline to expire first.
			if errors.Is(r.err, errOutlierNotStarted) && ctx.Err() == nil && time.Now().Before(outlierQueueDeadline(ctx)) {
				continue
			}
			return r.listing, r.err
		case <-ctx.Done():
			select {
			case <-started:
				// The fetch had begun; THIS caller's own budget ran out while
				// it was in flight. The underlying goroutine keeps running
				// detached (loadOutlierListingShared is decoupled from ctx),
				// e.g. to populate the cache for the next caller — but this
				// caller must return now.
				return engine.PostListing{}, ctx.Err()
			default:
				if outlierStarted(key) {
					return engine.PostListing{}, ctx.Err()
				}
				return engine.PostListing{}, errOutlierNotStarted
			}
		}
	}
}

// outlierNow is the clock the loader's queue-deadline checks read — a test
// seam, so the late-win hand-back can be exercised deterministically.
var outlierNow = time.Now

// outlierQueueDeadline is the latest moment a fetch triggered by ctx may take
// a semaphore slot: outlierQueueWait from now, but never past ctx's own
// deadline.
func outlierQueueDeadline(ctx context.Context) time.Time {
	d := time.Now().Add(outlierQueueWait)
	if dl, ok := ctx.Deadline(); ok && dl.Before(d) {
		return dl
	}
	return d
}

// degradedListingErr carries a degraded PostListing out of a
// engine.CacheGetOrLoadJSON loader as an error so the cache layer's
// "no caching of errors" behaviour keeps a degraded YouTube listing from
// ever being cached — the caller unwraps it via errors.As.
type degradedListingErr struct {
	listing engine.PostListing
}

func (e *degradedListingErr) Error() string { return "degraded listing (not cached)" }

// loadOutlierListingShared does the real cache/semaphore/fetch work, gated
// by outlierSem and a 25s per-account timeout that starts only after
// acquiring the semaphore slot. It runs on context.WithoutCancel(callerCtx),
// bounded by its OWN ceiling (outlierQueueWait + outlierAccountTimeout) —
// NOT by callerCtx's remaining budget. This matters because
// engine.CacheGetOrLoadJSON's singleflight shares one execution across every
// concurrent caller of the same key: without this decoupling, whichever
// caller happened to trigger the fetch could cancel its OWN ctx and hand
// context.Canceled/DeadlineExceeded to every OTHER caller sharing that key,
// even though their own ctx was perfectly healthy.
//
// The cache loader always fetches outlierCacheFetchN (50) posts regardless
// of the caller's requested Posts count, so the cache is shared across calls
// that ask for different counts; the handler slices afterward.
func loadOutlierListingShared(
	callerCtx context.Context,
	platform, handle string,
	list func(context.Context, string, int) (engine.PostListing, error),
	started chan<- struct{},
) (engine.PostListing, error) {
	// The queue wait never outlives the triggering caller's own deadline: once
	// every caller has given up, a fetch that has not started yet must not
	// still take a semaphore slot (its error/degraded result would be
	// discarded anyway, and live callers would queue behind it).
	// An ABSOLUTE deadline, never a duration recomputed later: a duration
	// lands slightly after the caller's own deadline, and a slot freed in
	// that gap (e.g. right after the caller returned) could still be taken.
	queueDeadline := outlierQueueDeadline(callerCtx)
	// The loader below can outlive this call (it is detached from the
	// caller's cancellation), so it reads the clock and timeout seams from
	// this snapshot, never from the package vars a later test reassigns.
	now, accountTimeout := outlierNow, outlierAccountTimeout
	loaderCtx, cancel := context.WithDeadline(context.WithoutCancel(callerCtx), queueDeadline.Add(accountTimeout))
	defer cancel()

	key := engine.CacheKey("outlier_list", platform, handle)
	var flightStarted chan struct{}
	defer func() {
		if flightStarted != nil {
			outlierStartedSignals.CompareAndDelete(key, flightStarted)
		}
	}()
	listing, err := engine.CacheGetOrLoadJSON(loaderCtx, key, func(ctx context.Context) (engine.PostListing, error) {
		flightStarted = make(chan struct{})
		outlierStartedSignals.Store(key, flightStarted)
		if !now().Before(queueDeadline) {
			return engine.PostListing{}, errOutlierNotStarted
		}
		qctx, qcancel := context.WithDeadline(ctx, queueDeadline)
		select {
		case outlierSem <- struct{}{}:
			qcancel()
			// This goroutine may win the slot only after the deadline has
			// passed (a late wake-up, or Go picking this arm while qctx is
			// also done): give the slot back and start nothing.
			if !now().Before(queueDeadline) {
				<-outlierSem
				return engine.PostListing{}, errOutlierNotStarted
			}
			defer func() { <-outlierSem }()
		case <-qctx.Done():
			qcancel()
			return engine.PostListing{}, errOutlierNotStarted
		}
		close(flightStarted)
		close(started)

		actx, cancel := context.WithTimeout(ctx, accountTimeout)
		defer cancel()

		l, ferr := list(actx, handle, outlierCacheFetchN)
		if ferr != nil {
			// exec.Cmd.Wait on a context-killed process returns "signal:
			// killed", not an error wrapping context.DeadlineExceeded, so
			// errors.Is(ferr, context.DeadlineExceeded) alone would miss a
			// real timeout. Check the timeout context directly and fold it
			// in so the caller's classification (errors.Is) can see it.
			if actx.Err() != nil {
				ferr = fmt.Errorf("%w: %w", actx.Err(), ferr)
			}
			return engine.PostListing{}, ferr
		}
		// A partial listing is safe to cache: its unenriched rows are already
		// out of the baseline. Only a fully unenriched listing stays uncached.
		if l.Degraded != "" && l.Degraded != engine.DegradedYouTubeStatsPartial {
			return engine.PostListing{}, &degradedListingErr{listing: l}
		}
		return l, nil
	})

	var de *degradedListingErr
	if errors.As(err, &de) {
		return de.listing, nil
	}
	return listing, err
}

// buildOutlierAccountResult classifies the fetch outcome and, on success,
// slices/scores/assembles the account's posts. No I/O here.
func buildOutlierAccountResult(
	acc validatedOutlierAccount,
	listing engine.PostListing,
	fetchErr error,
	posts int,
	minLift float64,
) engine.OutlierAccountResult {
	result := engine.OutlierAccountResult{
		Platform: acc.Platform,
		Handle:   acc.Handle,
	}

	if fetchErr != nil {
		switch {
		case errors.Is(fetchErr, engine.ErrAccountNotFound):
			result.Status = engine.OutlierStatusNotFound
		case errors.Is(fetchErr, context.DeadlineExceeded):
			result.Status = engine.OutlierStatusTimeout
		default:
			result.Status = engine.OutlierStatusError
		}
		result.Error = firstErrorLine(fetchErr)
		return result
	}

	result.Status = engine.OutlierStatusOK
	result.ProfileURL = listing.ProfileURL
	result.Metric = listing.Metric
	result.Degraded = listing.Degraded

	accountPosts := listing.Posts
	if len(accountPosts) > posts {
		accountPosts = accountPosts[:posts]
	}

	n, median, scored := engine.ScoreAccount(accountPosts)
	result.N = n
	result.Median = median
	result.Posts = assembleOutlierPosts(scored, minLift)
	return result
}

// assembleOutlierPosts converts scored posts into the output shape, applies
// the min_lift filter, and sorts by lift descending. minLift==0 includes
// every row, even one with no computable lift (missing metric or a
// zero-median account) — any other minLift excludes rows with no lift, since
// nil can never be compared "above" a positive threshold.
func assembleOutlierPosts(scored []engine.ScoredPost, minLift float64) []engine.OutlierPost {
	out := make([]engine.OutlierPost, 0, len(scored))
	for _, sp := range scored {
		include := minLift <= outlierMinLiftFloor
		if sp.RawLift != nil && *sp.RawLift >= minLift {
			include = true
		}
		if !include {
			continue
		}
		out = append(out, buildOutlierPost(sp))
	}
	sort.SliceStable(out, func(i, j int) bool {
		li, okI := 0.0, out[i].Lift != nil
		lj, okJ := 0.0, out[j].Lift != nil
		if okI {
			li = *out[i].Lift
		}
		if okJ {
			lj = *out[j].Lift
		}
		if okI != okJ {
			return okI // a row with a lift sorts before one without
		}
		return li > lj
	})
	return out
}

func buildOutlierPost(sp engine.ScoredPost) engine.OutlierPost {
	p := sp.Post
	// Views prefers the exact scored Value; when that's nil specifically
	// because exact per-post enrichment was unavailable, ApproxValue (a
	// rounded estimate never fed into the median) still gives the caller a
	// number instead of a silently missing one. ApproxValue is nil in every
	// other case (e.g. TikTok, or "no data at all"), so this is a no-op there.
	views, approx := p.Value, false
	if views == nil && p.ApproxValue != nil {
		views, approx = p.ApproxValue, true
	}
	op := engine.OutlierPost{
		ID:          p.ID,
		URL:         p.URL,
		DurationS:   p.DurationS,
		Views:       views,
		ViewsApprox: approx,
		Likes:       p.Likes,
		Comments:    p.Comments,
		Shares:      p.Shares,
		Saves:       p.Saves,
		Lift:        sp.Lift,
		Label:       sp.Label,
	}
	if !p.PublishedAt.IsZero() {
		op.PublishedAt = p.PublishedAt.Format(time.RFC3339)
		ageHours := math.Round(time.Since(p.PublishedAt).Hours()*10) / 10
		op.AgeHours = &ageHours
	}
	// Caption only on labelled rows, to bound response size (plan decision).
	if sp.Label != "" && p.Caption != "" {
		op.Caption = capCaption(sanitizeCaption(p.Caption))
	}
	return op
}

// capCaption leaves a caption of up to outlierCaptionMaxRunes untouched and
// cuts a longer one to exactly outlierCaptionMaxRunes including the ellipsis.
func capCaption(s string) string {
	if utf8.RuneCountInString(s) <= outlierCaptionMaxRunes {
		return s
	}
	return strutil.TruncateWith(s, outlierCaptionMaxRunes-outlierCaptionEllipsisRunes, "...")
}

// sanitizeCaption strips control characters, bidi override/isolate
// characters, zero-width characters and the BOM from untrusted third-party
// caption text before it reaches the MCP client.
func sanitizeCaption(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isDisallowedCaptionRune(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// captionKeepRune is 0x200D (ZERO WIDTH JOINER) — technically Unicode
// category Cf (format character), same as every other rune this function
// strips, but load-bearing in emoji sequences (e.g. a family or profession
// emoji is several codepoints joined by ZWJ). Every other Cf rune — bidi
// embedding/override/isolate controls, LRM/RLM, ALM, tag characters
// (U+E0000-U+E007F), zero-width space/non-joiner, soft hyphen, BOM — is
// stripped.
const captionKeepRune = 0x200D

func isDisallowedCaptionRune(r rune) bool {
	if r == captionKeepRune {
		return false
	}
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf)
}

var (
	outlierUserPassRE = regexp.MustCompile(`://[^/@\s]+@`)
	outlierAbsPathRE  = regexp.MustCompile(`([^:/\w]|^)(/[\w.\-]+){2,}`)
)

// firstErrorLine extracts the first line of an error's message, strips the
// same invisible/format characters as captions (upstream text such as
// TikTok's statusMsg reaches it), redacts credentials and absolute paths, and
// truncates to outlierErrorMaxChars.
func firstErrorLine(err error) string {
	msg := err.Error()
	if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
		msg = msg[:idx]
	}
	msg = sanitizeCaption(msg)
	msg = outlierUserPassRE.ReplaceAllString(msg, "://[redacted]@")
	msg = outlierAbsPathRE.ReplaceAllString(msg, "$1[path]")
	return strutil.Truncate(msg, outlierErrorMaxChars)
}
