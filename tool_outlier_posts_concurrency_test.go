package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// setupRealCache initialises a real L1-only (no Redis) engine cache for a
// test that needs the actual singleflight/TTL behaviour of
// engine.CacheGetOrLoadJSON, not the "cacheInst == nil -> call the loader
// directly" bypass. engine.InitCache has no reset-to-nil, so t.Cleanup
// re-initialises a fresh, empty cache rather than trying to null it out —
// good enough to keep one test's entries from leaking into the next, as
// long as each cache-dependent test uses a handle unique to itself.
func setupRealCache(t *testing.T) {
	t.Helper()
	engine.InitCache(context.Background(), "", time.Minute, 1000, 0)
	t.Cleanup(func() {
		engine.InitCache(context.Background(), "", time.Minute, 1000, 0)
		// Isolation: no detached fetch from this test may still hold a
		// process-wide semaphore slot when the next test starts, or one
		// regression would cascade into timeouts in unrelated tests.
		for deadline := time.Now().Add(5 * time.Second); len(outlierSem) > 0; {
			if time.Now().After(deadline) {
				t.Errorf("%d outlierSem slot(s) still held 5s after the test returned", len(outlierSem))
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// TestLoadOutlierListing_FollowerOutlivesLeaderQueueBudget: a singleflight
// follower shares the leader's queue budget, which is capped at the LEADER's
// deadline. When that runs out while the follower still has time, the
// follower must queue again under its own deadline and succeed — not fail
// early with errOutlierNotStarted.
//
// RED mutation: in loadOutlierListing (tool_outlier_posts.go), remove the
// `errors.Is(r.err, errOutlierNotStarted) && ctx.Err() == nil` re-issue.
func TestLoadOutlierListing_FollowerOutlivesLeaderQueueBudget(t *testing.T) {
	setupRealCache(t)

	release := make(chan struct{})
	acquired := make(chan struct{}, outlierSemCap)
	blocker := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		acquired <- struct{}{}
		<-release
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < outlierSemCap; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = loadOutlierListing(context.Background(), "tiktok", fmt.Sprintf("follow-blocker-%d", i), blocker)
		}(i)
	}
	defer wg.Wait()
	for i := 0; i < outlierSemCap; i++ {
		select {
		case <-acquired:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the semaphore to saturate")
		}
	}
	time.AfterFunc(400*time.Millisecond, func() { close(release) }) // slots free long after the leader's deadline

	list := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		return engine.PostListing{Posts: []engine.ShortPost{{ID: "p1", Value: i64p(7)}}, Metric: engine.MetricViews}, nil
	}
	leaderCtx, cancelLeader := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelLeader()
	leaderDone := make(chan struct{})
	go func() {
		_, _ = loadOutlierListing(leaderCtx, "tiktok", "follow-shared-account", list)
		close(leaderDone)
	}()
	time.Sleep(30 * time.Millisecond) // let the leader's flight start queueing

	followerCtx, cancelFollower := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFollower()
	listing, err := loadOutlierListing(followerCtx, "tiktok", "follow-shared-account", list)
	<-leaderDone
	if err != nil {
		t.Fatalf("follower failed with %v although its own ctx (err=%v) still had budget", err, followerCtx.Err())
	}
	if len(listing.Posts) != 1 || listing.Posts[0].ID != "p1" {
		t.Fatalf("follower got the wrong listing: %+v", listing)
	}
}

// --- Item 4: singleflight must not let one caller's cancellation poison
// the result for another caller sharing the same account/cache key ---
//
// go-kit's cache.GetOrLoad runs the loader closure captured by whichever
// caller's call to engine.CacheGetOrLoadJSON happens to trigger the
// singleflight execution, and every concurrent caller of the same key just
// waits on that one shared result. Before loadOutlierListingShared derived
// its own ctx via context.WithoutCancel, a leader whose OWN ctx was
// cancelled mid-fetch would abort the shared fetch (because the loader
// closure checked that ctx's Done()), handing context.Canceled to every
// other caller of the same key — even ones with a perfectly healthy ctx.
func TestLoadOutlierListing_LeaderCancellationDoesNotPoisonFollower(t *testing.T) {
	setupRealCache(t)

	fetchStarted := make(chan struct{})
	release := make(chan struct{})
	wantListing := engine.PostListing{
		Posts:  []engine.ShortPost{{ID: "p1", Value: i64p(42)}},
		Metric: engine.MetricViews,
	}
	// Mirrors real production adapters (e.g. exec.CommandContext-based
	// FetchTikTokPosts): the underlying fetch RESPECTS its own ctx
	// parameter. If loadOutlierListingShared did not decouple this ctx from
	// the leader's own cancellable ctx, cancelling the leader would abort
	// this call via its own <-ctx.Done() branch — and since it's the
	// singleflight-shared execution, every OTHER caller of the same key
	// would receive that same context.Canceled result.
	list := func(ctx context.Context, _ string, _ int) (engine.PostListing, error) {
		close(fetchStarted)
		select {
		case <-release:
			return wantListing, nil
		case <-ctx.Done():
			return engine.PostListing{}, ctx.Err()
		}
	}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan struct{})
	var leaderErr error
	go func() {
		_, leaderErr = loadOutlierListing(leaderCtx, "tiktok", "poison-test-account", list)
		close(leaderDone)
	}()

	<-fetchStarted // the leader has acquired the semaphore; its fn is now in flight

	// A follower for the SAME key, with its OWN healthy ctx, joins WHILE the
	// leader's fetch is still in flight — this is the actual singleflight
	// sharing scenario: go-kit's cache.GetOrLoad only invokes ONE closure
	// per in-flight key; every other concurrent caller just waits on that
	// shared result. Calling the follower only AFTER the leader's own call
	// has already returned would NOT reproduce the bug: engine.CacheGetOrLoadJSON
	// never caches errors, so a follower arriving after the leader already
	// finished always gets a fresh, independent execution regardless of
	// this fix.
	followerDone := make(chan struct{})
	var followerListing engine.PostListing
	var followerErr error
	go func() {
		followerListing, followerErr = loadOutlierListing(context.Background(), "tiktok", "poison-test-account", list)
		close(followerDone)
	}()
	time.Sleep(50 * time.Millisecond) // let the follower join the in-flight singleflight group

	cancelLeader()
	<-leaderDone
	if leaderErr == nil {
		t.Fatal("expected the leader's own call to return an error after its ctx was cancelled")
	}

	close(release)
	<-followerDone

	if followerErr != nil {
		t.Fatalf("follower must not inherit the leader's cancellation: %v", followerErr)
	}
	if len(followerListing.Posts) != 1 || followerListing.Posts[0].ID != "p1" {
		t.Fatalf("follower got the wrong listing: %+v", followerListing)
	}
}

// --- Item 5: queue starvation vs. a real timeout must be classified
// differently, and the caller must never block past its own deadline ---

// TestLoadOutlierListing_NotStartedWhenQueueStarved: an account whose fetch
// never acquired a semaphore slot before the caller's own ctx expired must
// report errOutlierNotStarted, not a generic timeout — nothing was actually
// attempted, so "the fetch timed out" would be misleading.
func TestLoadOutlierListing_NotStartedWhenQueueStarved(t *testing.T) {
	setupRealCache(t)

	release := make(chan struct{})
	acquired := make(chan struct{}, outlierSemCap)
	blocker := func(ctx context.Context, _ string, _ int) (engine.PostListing, error) {
		acquired <- struct{}{} // signals this call actually reached list(), i.e. holds a semaphore slot
		<-release
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}

	// Fill all outlierSemCap slots with long-blocking fetches. release must
	// close BEFORE wg.Wait() — deferring both in this order would deadlock
	// (defers run LIFO, so a naive "defer close" then "defer wg.Wait()"
	// would wait on the blockers before ever releasing them).
	var wg sync.WaitGroup
	for i := 0; i < outlierSemCap; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = loadOutlierListing(context.Background(), "tiktok", fmt.Sprintf("starve-blocker-%d", i), blocker)
		}(i)
	}
	defer func() {
		close(release)
		wg.Wait()
	}()
	// Deterministically wait for all outlierSemCap slots to be held, rather
	// than guessing a sleep duration.
	for i := 0; i < outlierSemCap; i++ {
		select {
		case <-acquired:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for all blockers to acquire their semaphore slots")
		}
	}

	// The decoupled fetch stops queueing at this caller's deadline, so this
	// closure never runs (TestLoadOutlierListing_StarvedFetchNeverRunsAfterCallerDeadline
	// pins that); only the synchronous return value is asserted here.
	neverCalledYet := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := loadOutlierListing(shortCtx, "tiktok", "starved-account", neverCalledYet)
	elapsed := time.Since(start)

	if !errors.Is(err, errOutlierNotStarted) {
		t.Errorf("expected errOutlierNotStarted, got: %v", err)
	}
	// Must return promptly at the caller's OWN deadline (~100ms), never
	// blocking for anywhere near outlierQueueWait/outlierAccountTimeout.
	if elapsed > 500*time.Millisecond {
		t.Errorf("loadOutlierListing took %v to return, want close to the 100ms caller deadline", elapsed)
	}
}

// TestLoadOutlierListing_StarvedFetchNeverRunsAfterCallerDeadline: once every
// caller has given up, a fetch that never got a slot must not take one later
// — its result would be discarded and live callers would queue behind it.
//
// RED mutation: in loadOutlierListingShared (tool_outlier_posts.go), drop the
// callerCtx.Deadline() cap so queueWait is always outlierQueueWait.
func TestLoadOutlierListing_StarvedFetchNeverRunsAfterCallerDeadline(t *testing.T) {
	setupRealCache(t)

	release := make(chan struct{})
	acquired := make(chan struct{}, outlierSemCap)
	blocker := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		acquired <- struct{}{}
		<-release
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < outlierSemCap; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = loadOutlierListing(context.Background(), "tiktok", fmt.Sprintf("late-blocker-%d", i), blocker)
		}(i)
	}
	for i := 0; i < outlierSemCap; i++ {
		select {
		case <-acquired:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the semaphore to saturate")
		}
	}

	ran := make(chan struct{}, 1)
	late := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		ran <- struct{}{}
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := loadOutlierListing(shortCtx, "tiktok", "late-starved-account", late); !errors.Is(err, errOutlierNotStarted) {
		t.Fatalf("expected errOutlierNotStarted, got: %v", err)
	}

	close(release) // free every slot; a still-queued detached fetch would grab one now
	wg.Wait()
	select {
	case <-ran:
		t.Fatal("the starved fetch took a slot after its only caller had given up")
	case <-time.After(300 * time.Millisecond):
	}
}

// TestLoadOutlierListingShared_SlotWonAfterDeadlineIsHandedBack: a loader
// that wins a free semaphore slot only after its queue deadline has passed
// (a late wake-up, or Go's random pick between two ready select arms) must
// hand the slot back and start nothing. The clock seam makes the late win
// deterministic: the pre-select check sees "in time", the post-win check
// sees "late".
//
// RED mutation: disable the post-win check in loadOutlierListingShared
// (`if false && !now().Before(queueDeadline) {`).
func TestLoadOutlierListingShared_SlotWonAfterDeadlineIsHandedBack(t *testing.T) {
	setupRealCache(t)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dl, _ := ctx.Deadline()

	var clockCalls atomic.Int32
	origNow := outlierNow
	outlierNow = func() time.Time {
		if clockCalls.Add(1) == 1 {
			return time.Now() // pre-select check: still in time
		}
		return dl.Add(time.Millisecond) // post-win check: already late
	}
	defer func() { outlierNow = origNow }()

	var ran atomic.Bool
	list := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		ran.Store(true)
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}
	_, err := loadOutlierListingShared(ctx, "tiktok", "late-win-account", list, make(chan struct{}))
	if !errors.Is(err, errOutlierNotStarted) {
		t.Errorf("expected errOutlierNotStarted, got: %v", err)
	}
	if ran.Load() {
		t.Error("List ran although the slot was won after the queue deadline")
	}
	if n := len(outlierSem); n != 0 {
		t.Errorf("%d semaphore slot(s) still held after the hand-back", n)
	}
}

// TestLoadOutlierListingShared_PartialListingIsCached: a youtube_stats_partial
// listing keeps its unenriched rows out of the baseline, so it is safe to
// cache; only youtube_stats_unavailable must bypass the cache.
//
// RED mutation: in loadOutlierListingShared, drop the
// `&& l.Degraded != engine.DegradedYouTubeStatsPartial` exemption.
func TestLoadOutlierListingShared_PartialListingIsCached(t *testing.T) {
	setupRealCache(t)

	calls := 0
	list := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		calls++
		return engine.PostListing{Degraded: engine.DegradedYouTubeStatsPartial, Metric: engine.MetricViews}, nil
	}
	for i := 0; i < 2; i++ {
		listing, err := loadOutlierListingShared(context.Background(), "youtube", "partial-cache-test", list, make(chan struct{}))
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		if listing.Degraded != engine.DegradedYouTubeStatsPartial {
			t.Fatalf("call %d: degraded = %q, want %q", i, listing.Degraded, engine.DegradedYouTubeStatsPartial)
		}
	}
	if calls != 1 {
		t.Errorf("List called %d times, want 1 — a partial listing should be served from the cache", calls)
	}
}

// TestLoadOutlierListing_TimeoutWhenStartedThenCallerGivesUp: once the fetch
// has started (acquired its semaphore slot), a caller giving up must report
// its own ctx error (a real timeout), not errOutlierNotStarted.
func TestLoadOutlierListing_TimeoutWhenStartedThenCallerGivesUp(t *testing.T) {
	setupRealCache(t)

	started := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	// The detached fetch outlives this caller: release it and wait for it,
	// so no loader from this test is still running when the next one starts.
	defer func() {
		close(release)
		<-finished
	}()
	slow := func(ctx context.Context, _ string, _ int) (engine.PostListing, error) {
		defer close(finished)
		close(started)
		select {
		case <-release:
			return engine.PostListing{Metric: engine.MetricViews}, nil
		case <-ctx.Done():
			return engine.PostListing{}, ctx.Err()
		}
	}

	shortCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := loadOutlierListing(shortCtx, "tiktok", "started-then-timeout-account", slow)
	if errors.Is(err, errOutlierNotStarted) {
		t.Fatalf("must not report errOutlierNotStarted once the fetch had started: %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expected errors.Is(err, context.DeadlineExceeded), got: %v", err)
	}
	select {
	case <-started:
	default:
		t.Fatal("test setup broken: the fetch never started")
	}
}

// TestLoadOutlierListing_FollowerTimeoutAfterLeaderStarted: the started
// signal belongs to the account's cache key, not to whichever caller became
// the singleflight leader. A follower that joins an in-flight fetch and then
// exhausts its own budget must report its own timeout, not errOutlierNotStarted.
//
// RED mutation: in loadOutlierListing (tool_outlier_posts.go), remove the
// per-key `outlierStarted(key)` check.
func TestLoadOutlierListing_FollowerTimeoutAfterLeaderStarted(t *testing.T) {
	setupRealCache(t)

	fetchStarted := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFetch := func() { releaseOnce.Do(func() { close(release) }) }
	leaderDone := make(chan struct{})
	defer func() {
		releaseFetch()
		select {
		case <-leaderDone:
		case <-time.After(5 * time.Second):
			t.Error("leader did not finish after the fetch was released")
		}
	}()

	list := func(ctx context.Context, _ string, _ int) (engine.PostListing, error) {
		close(fetchStarted)
		select {
		case <-release:
			return engine.PostListing{Metric: engine.MetricViews}, nil
		case <-ctx.Done():
			return engine.PostListing{}, ctx.Err()
		}
	}

	go func() {
		_, _ = loadOutlierListing(context.Background(), "tiktok", "follower-timeout-account", list)
		close(leaderDone)
	}()
	select {
	case <-fetchStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the leader's fetch to start")
	}

	followerCtx, cancelFollower := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelFollower()
	followerDone := make(chan error, 1)
	go func() {
		_, err := loadOutlierListing(followerCtx, "tiktok", "follower-timeout-account", list)
		followerDone <- err
	}()
	time.Sleep(30 * time.Millisecond) // let the follower join the leader's in-flight singleflight group

	select {
	case err := <-followerDone:
		if errors.Is(err, errOutlierNotStarted) {
			t.Fatalf("follower reported not started although the shared fetch had started: %v", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected errors.Is(err, context.DeadlineExceeded), got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("follower did not return at its own deadline")
	}
	releaseFetch()
}

// TestOutlierPostsHandler_NeverBlocksPastItsOwnDeadline: the handler must
// return once its own outer ctx expires, even if some accounts are still
// queued behind a full semaphore — partial results, not an indefinite hang.
func TestOutlierPostsHandler_NeverBlocksPastItsOwnDeadline(t *testing.T) {
	setupRealCache(t)

	// Saturate the REAL, process-wide outlierSem externally (via direct
	// loadOutlierListing calls, not through the handler under test) so the
	// handler's single account is deterministically the one left queued —
	// fanning all accounts out through the handler itself would race for
	// the 3 slots with no guarantee which one loses.
	release := make(chan struct{})
	acquired := make(chan struct{}, outlierSemCap)
	extBlocker := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		acquired <- struct{}{}
		<-release
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < outlierSemCap; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _ = loadOutlierListing(context.Background(), "tiktok", fmt.Sprintf("hdl-blocker-%d", i), extBlocker)
		}(i)
	}
	defer func() {
		close(release)
		wg.Wait()
	}()
	for i := 0; i < outlierSemCap; i++ {
		select {
		case <-acquired:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the semaphore to saturate")
		}
	}

	starvedList := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}
	withOutlierPlatforms(t, map[string]outlierPlatform{"starve": fakePlatform(starvedList)})

	origDeadline := outlierCallDeadline
	outlierCallDeadline = 150 * time.Millisecond
	defer func() { outlierCallDeadline = origDeadline }()

	input := engine.OutlierPostsInput{
		Accounts: []engine.OutlierAccountInput{{Platform: "starve", Handle: "starved"}},
		MinLift:  floatp(0),
	}

	done := make(chan struct{})
	var out engine.OutlierPostsOutput
	start := time.Now()
	go func() {
		_, out, _ = outlierPostsHandler(context.Background(), nil, input)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler blocked well past its own call deadline")
	}
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Errorf("handler took %v to return, want close to the 150ms call deadline", elapsed)
	}

	if len(out.Accounts) != 1 {
		t.Fatalf("want 1 account, got %d", len(out.Accounts))
	}
	a := out.Accounts[0]
	if a.Status != engine.OutlierStatusError {
		t.Errorf("starved account status: got %q, want %q", a.Status, engine.OutlierStatusError)
	}
	if !strings.Contains(a.Error, "not started") {
		t.Errorf("starved account error: got %q, want it to mention 'not started'", a.Error)
	}
}

// --- M4: the per-account timeout must start counting AFTER acquiring the
// semaphore slot, never at call time ---
//
// RED mutation: move `actx, cancel := context.WithTimeout(ctx, accountTimeout)`
// to BEFORE the semaphore select in loadOutlierListingShared.
func TestLoadOutlierListingShared_AccountTimeoutStartsAfterAcquire(t *testing.T) {
	setupRealCache(t)

	origTimeout := outlierAccountTimeout
	outlierAccountTimeout = 200 * time.Millisecond
	defer func() { outlierAccountTimeout = origTimeout }()

	release := make(chan struct{})
	acquired := make(chan struct{}, outlierSemCap)
	blocker := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		acquired <- struct{}{}
		<-release
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < outlierSemCap; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := make(chan struct{})
			_, _ = loadOutlierListingShared(context.Background(), "tiktok", fmt.Sprintf("m4-blocker-%d", i), blocker, s)
		}(i)
	}
	defer wg.Wait() // release is closed by the queueDelay AfterFunc below, not here
	for i := 0; i < outlierSemCap; i++ {
		select {
		case <-acquired:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the semaphore to saturate")
		}
	}

	// Queue this probe behind the 3 full slots for LONGER than
	// outlierAccountTimeout (200ms) before freeing a slot — if the timeout
	// started at call time (not at acquire time), the probe's ctx would
	// already be expired (or nearly so) the moment it finally starts.
	queueDelay := 400 * time.Millisecond
	time.AfterFunc(queueDelay, func() { close(release) })

	var gotRemaining time.Duration
	probe := func(ctx context.Context, _ string, _ int) (engine.PostListing, error) {
		if dl, ok := ctx.Deadline(); ok {
			gotRemaining = time.Until(dl)
		}
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}
	probeStarted := make(chan struct{})
	if _, err := loadOutlierListingShared(context.Background(), "tiktok", "m4-probe", probe, probeStarted); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if gotRemaining < outlierAccountTimeout/2 {
		t.Errorf("remaining budget when the fetch started: got %v, want close to %v — "+
			"the per-account timeout must start AFTER acquiring the semaphore, not at call time",
			gotRemaining, outlierAccountTimeout)
	}
}

// --- M5: a degraded listing, and an error, must never be cached ---

// RED mutation: `return l, nil` instead of `return nil, &degradedListingErr{l}`
// in loadOutlierListingShared's loader closure.
func TestLoadOutlierListingShared_DegradedListingNotCached(t *testing.T) {
	setupRealCache(t)

	calls := 0
	list := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		calls++
		return engine.PostListing{Degraded: engine.DegradedYouTubeStatsUnavailable, Metric: engine.MetricViews}, nil
	}

	for i := 0; i < 2; i++ {
		started := make(chan struct{})
		listing, err := loadOutlierListingShared(context.Background(), "youtube", "degraded-cache-test", list, started)
		if err != nil {
			t.Fatalf("call %d: unexpected error: %v", i, err)
		}
		if listing.Degraded == "" {
			t.Fatalf("call %d: expected a degraded listing", i)
		}
	}
	if calls != 2 {
		t.Errorf("List called %d times, want 2 — a degraded listing must never be cached", calls)
	}
}

// TestLoadOutlierListingShared_ErrorsNotCached is the general case: the
// cache layer (go-kit's cache.GetOrLoad) must never cache a loader error,
// degraded or not — verified independently of the degradedListingErr path.
func TestLoadOutlierListingShared_ErrorsNotCached(t *testing.T) {
	setupRealCache(t)

	calls := 0
	list := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		calls++
		return engine.PostListing{}, errors.New("transient failure")
	}

	for i := 0; i < 2; i++ {
		started := make(chan struct{})
		if _, err := loadOutlierListingShared(context.Background(), "youtube", "error-cache-test", list, started); err == nil {
			t.Fatalf("call %d: expected an error", i)
		}
	}
	if calls != 2 {
		t.Errorf("List called %d times, want 2 — an error must never be cached", calls)
	}
}

// --- M6: the semaphore must actually bound concurrency to outlierSemCap ---
//
// RED mutation: delete the semaphore acquire (`case outlierSem <- struct{}{}:
// ...`) in loadOutlierListingShared, calling list() unconditionally.
func TestLoadOutlierListingShared_SemaphoreBoundsConcurrency(t *testing.T) {
	setupRealCache(t)

	release := make(chan struct{})
	acquired := make(chan struct{}, outlierSemCap)
	blocker := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		acquired <- struct{}{}
		<-release
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}
	var wg sync.WaitGroup
	for i := 0; i < outlierSemCap; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := make(chan struct{})
			_, _ = loadOutlierListingShared(context.Background(), "tiktok", fmt.Sprintf("m6-blocker-%d", i), blocker, s)
		}(i)
	}
	for i := 0; i < outlierSemCap; i++ {
		select {
		case <-acquired:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the semaphore to saturate")
		}
	}

	fourthStarted := make(chan struct{})
	fourth := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		close(fourthStarted)
		return engine.PostListing{Metric: engine.MetricViews}, nil
	}
	fourthDone := make(chan struct{})
	go func() {
		s := make(chan struct{})
		_, _ = loadOutlierListingShared(context.Background(), "tiktok", "m6-fourth", fourth, s)
		close(fourthDone)
	}()

	select {
	case <-fourthStarted:
		t.Fatal("the 4th account's List started while all outlierSemCap slots were held — " +
			"the semaphore did not bound concurrency")
	case <-time.After(300 * time.Millisecond):
		// expected: still queued behind the 3 full slots
	}

	close(release)
	<-fourthDone
	wg.Wait()
}
