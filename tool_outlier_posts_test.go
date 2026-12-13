package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

func i64p(n int64) *int64 { return &n }

// withOutlierPlatforms swaps outlierPlatforms for the duration of a test and
// restores the original map afterward.
func withOutlierPlatforms(t *testing.T, platforms map[string]outlierPlatform) {
	t.Helper()
	orig := outlierPlatforms
	outlierPlatforms = platforms
	t.Cleanup(func() { outlierPlatforms = orig })
}

// fakePlatform builds a minimal outlierPlatform whose Canon accepts anything
// and whose List is supplied by the caller.
func fakePlatform(list func(ctx context.Context, handle string, n int) (engine.PostListing, error)) outlierPlatform {
	return outlierPlatform{
		Canon: func(h string) (string, error) { return strings.ToLower(h), nil },
		List:  list,
	}
}

// --- T4 (handler level): two accounts in one call must never share a baseline ---
//
// This exercises the real fan-out path in outlierPostsHandler: a mutant that
// accumulates posts across the per-account loop before scoring would make
// both accounts report the SAME (contaminated) median.
func TestOutlierPostsHandler_PerAccountBaselinesNeverMix(t *testing.T) {
	bigList := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		return engine.PostListing{
			Posts: []engine.ShortPost{
				{ID: "a1", Value: i64p(900_000)},
				{ID: "a2", Value: i64p(1_000_000)},
				{ID: "a3", Value: i64p(1_100_000)},
			},
			Metric: "views",
		}, nil
	}
	smallList := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		return engine.PostListing{
			Posts: []engine.ShortPost{
				{ID: "b1", Value: i64p(900)},
				{ID: "b2", Value: i64p(1_000)},
				{ID: "b3", Value: i64p(1_100)},
			},
			Metric: "views",
		}, nil
	}
	withOutlierPlatforms(t, map[string]outlierPlatform{
		"big":   fakePlatform(bigList),
		"small": fakePlatform(smallList),
	})

	input := engine.OutlierPostsInput{
		Accounts: []engine.OutlierAccountInput{
			{Platform: "big", Handle: "acct1"},
			{Platform: "small", Handle: "acct2"},
		},
		Posts:   20,
		MinLift: floatp(0),
	}
	_, out, err := outlierPostsHandler(context.Background(), nil, input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out.Accounts) != 2 {
		t.Fatalf("want 2 accounts, got %d", len(out.Accounts))
	}
	byPlatform := map[string]engine.OutlierAccountResult{}
	for _, a := range out.Accounts {
		byPlatform[a.Platform] = a
	}
	big := byPlatform["big"]
	small := byPlatform["small"]
	if big.Median == nil || *big.Median != 1_000_000 {
		t.Errorf("big account median: got %v, want 1000000 (contaminated by small account?)", derefFloat64(big.Median))
	}
	if small.Median == nil || *small.Median != 1_000 {
		t.Errorf("small account median: got %v, want 1000 (contaminated by big account?)", derefFloat64(small.Median))
	}
}

// --- T11: status by sentinel, never by error text ---
func TestBuildOutlierAccountResult_StatusBySentinelNotText(t *testing.T) {
	acc := validatedOutlierAccount{Platform: "tiktok", Handle: "x"}

	t.Run("sentinel_wrapped_neutral_text_is_not_found", func(t *testing.T) {
		err := fmt.Errorf("lookup failed: %w", engine.ErrAccountNotFound)
		result := buildOutlierAccountResult(acc, engine.PostListing{}, err, 30, 1.5)
		if result.Status != engine.OutlierStatusNotFound {
			t.Errorf("Status: got %q, want %q", result.Status, engine.OutlierStatusNotFound)
		}
	})

	t.Run("matching_text_without_sentinel_is_error_not_not_found", func(t *testing.T) {
		// Same surface text as the sentinel's Error() but NOT wrapping it —
		// a text-matching mutant ("map by error text instead of errors.Is")
		// would misclassify this as not_found; errors.Is correctly does not.
		err := errors.New("account not found")
		result := buildOutlierAccountResult(acc, engine.PostListing{}, err, 30, 1.5)
		if result.Status != engine.OutlierStatusError {
			t.Errorf("Status: got %q, want %q (must not match by text)", result.Status, engine.OutlierStatusError)
		}
	})
}

// --- T13: caption sanitiser must strip bidi/zero-width/control characters ---
//
// RED mutation: remove the sanitizeCaption call in buildOutlierPost.
func TestBuildOutlierPost_SanitizesCaption(t *testing.T) {
	dirty := "hello\u202eworld\u200b\u0007done" // Go escapes: real control/bidi/zero-width runes
	sp := engine.ScoredPost{
		Post:  engine.ShortPost{ID: "x", Caption: dirty},
		Lift:  floatp(3.0),
		Label: engine.LabelStrong,
	}
	op := buildOutlierPost(sp)
	for _, bad := range []string{"\u202e", "\u200b", "\u0007"} {
		if strings.Contains(op.Caption, bad) {
			t.Errorf("Caption %q still contains disallowed rune %U", op.Caption, []rune(bad)[0])
		}
	}
	if !strings.Contains(op.Caption, "hello") || !strings.Contains(op.Caption, "world") {
		t.Errorf("Caption lost legitimate text: %q", op.Caption)
	}
}

// TestSanitizeCaption_StripsFormatCharsKeepsZWJ guards the broader Unicode
// format-character (Cf) category, not just the hand-picked bidi/zero-width
// ranges: RLM (U+200F), a deprecated-flag TAG character (U+E0041), ALM
// (U+061C) and soft hyphen (U+00AD) are all Cf and must be stripped. ZWJ
// (U+200D) is ALSO Cf but must be KEPT — it's load-bearing in emoji
// sequences (e.g. family/profession emoji).
//
// RED mutation: drop the unicode.In(r, unicode.Cf) clause in
// isDisallowedCaptionRune.
func TestSanitizeCaption_StripsFormatCharsKeepsZWJ(t *testing.T) {
	dirty := "a\u200fb\U000e0041c\u061cd\u00ade"
	got := sanitizeCaption(dirty)
	for _, bad := range []rune{0x200f, 0xe0041, 0x061c, 0x00ad} {
		if strings.ContainsRune(got, bad) {
			t.Errorf("sanitizeCaption(%q) = %q still contains disallowed Cf rune %U", dirty, got, bad)
		}
	}
	if !strings.Contains(got, "abcde") {
		t.Errorf("sanitizeCaption lost legitimate text: got %q, want the letters a-e to survive", got)
	}

	withZWJ := "family\u200demoji"
	gotZWJ := sanitizeCaption(withZWJ)
	if !strings.ContainsRune(gotZWJ, 0x200d) {
		t.Errorf("sanitizeCaption(%q) = %q must keep ZWJ (U+200D) — it's load-bearing in emoji sequences", withZWJ, gotZWJ)
	}
}

// TestBuildOutlierPost_CaptionCapIncludesEllipsis guards the ≤200-rune cap:
// strutil.Truncate appends "..." AFTER cutting to maxRunes, so a naive
// strutil.Truncate(s, 200) call can produce a 203-rune result once
// truncated. The cap must include the ellipsis.
//
// RED mutation: pass outlierCaptionMaxRunes unmodified to strutil.Truncate
// instead of reserving room for the ellipsis.
func TestBuildOutlierPost_CaptionCapIncludesEllipsis(t *testing.T) {
	long := strings.Repeat("a", 500)
	sp := engine.ScoredPost{
		Post:  engine.ShortPost{ID: "x", Caption: long},
		Lift:  floatp(3.0),
		Label: engine.LabelStrong,
	}
	op := buildOutlierPost(sp)
	if got := len([]rune(op.Caption)); got > outlierCaptionMaxRunes {
		t.Errorf("Caption length: got %d runes, want <= %d (including the ellipsis)", got, outlierCaptionMaxRunes)
	}
	if !strings.HasSuffix(op.Caption, "...") {
		t.Errorf("Caption should end with an ellipsis when truncated, got %q", op.Caption)
	}
}

// TestBuildOutlierPost_CaptionAtCapPassesUnchanged: a caption of exactly
// outlierCaptionMaxRunes fits and must not lose its tail to an ellipsis;
// one rune more is cut to exactly the cap.
//
// RED mutation: drop the RuneCountInString guard in capCaption
// (tool_outlier_posts.go), truncating unconditionally.
func TestBuildOutlierPost_CaptionAtCapPassesUnchanged(t *testing.T) {
	build := func(caption string) string {
		return buildOutlierPost(engine.ScoredPost{
			Post:  engine.ShortPost{ID: "x", Caption: caption},
			Lift:  floatp(3.0),
			Label: engine.LabelStrong,
		}).Caption
	}
	exact := strings.Repeat("я", outlierCaptionMaxRunes)
	if got := build(exact); got != exact {
		t.Errorf("a %d-rune caption must pass unchanged, got %d runes ending %q",
			outlierCaptionMaxRunes, utf8.RuneCountInString(got), string([]rune(got)[len([]rune(got))-3:]))
	}
	over := build(exact + "я")
	if n := utf8.RuneCountInString(over); n != outlierCaptionMaxRunes || !strings.HasSuffix(over, "...") {
		t.Errorf("a %d-rune caption must become exactly %d runes ending in an ellipsis, got %d runes",
			outlierCaptionMaxRunes+1, outlierCaptionMaxRunes, n)
	}
}

// TestBuildOutlierPost_ViewsApproxFlag: a row whose views come from the
// rounded ApproxValue is flagged, an exact row is not.
//
// RED mutation: never set ViewsApprox in buildOutlierPost.
func TestBuildOutlierPost_ViewsApproxFlag(t *testing.T) {
	approx := buildOutlierPost(engine.ScoredPost{Post: engine.ShortPost{ID: "a", ApproxValue: i64p(14000000)}})
	if approx.Views == nil || *approx.Views != 14000000 || !approx.ViewsApprox {
		t.Errorf("approx row: views=%v views_approx=%v, want 14000000 and true", approx.Views, approx.ViewsApprox)
	}
	exact := buildOutlierPost(engine.ScoredPost{Post: engine.ShortPost{ID: "e", Value: i64p(14948072)}})
	if exact.ViewsApprox {
		t.Error("exact row must not be flagged views_approx")
	}
}

// TestFirstErrorLine_StripsFormatChars: upstream text (e.g. TikTok's
// statusMsg) reaches the error field, so it gets the caption sanitiser.
//
// RED mutation: remove the sanitizeCaption call in firstErrorLine.
func TestFirstErrorLine_StripsFormatChars(t *testing.T) {
	got := firstErrorLine(errors.New("tiktok user @x: user\u202e banned\U000e0041\u200f"))
	for _, bad := range []rune{0x202e, 0xe0041, 0x200f} {
		if strings.ContainsRune(got, bad) {
			t.Errorf("firstErrorLine kept disallowed rune %U: %q", bad, got)
		}
	}
	if !strings.Contains(got, "banned") {
		t.Errorf("firstErrorLine lost legitimate text: %q", got)
	}
}

func TestBuildOutlierPost_NoCaptionOnUnlabelledRow(t *testing.T) {
	sp := engine.ScoredPost{
		Post: engine.ShortPost{ID: "x", Caption: "should not appear"},
		// Label == "" (below mild)
	}
	op := buildOutlierPost(sp)
	if op.Caption != "" {
		t.Errorf("Caption: got %q, want empty on an unlabelled row", op.Caption)
	}
}

// --- T5 (handler level): a zero-median account must not kill json.Marshal for the whole call ---
func TestOutlierPostsHandler_ZeroMedianAccountDoesNotBreakMarshal(t *testing.T) {
	zeroList := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		return engine.PostListing{
			Posts: []engine.ShortPost{
				{ID: "z1", Value: i64p(0)},
				{ID: "z2", Value: i64p(0)},
			},
			Metric: "views",
		}, nil
	}
	withOutlierPlatforms(t, map[string]outlierPlatform{"zero": fakePlatform(zeroList)})

	input := engine.OutlierPostsInput{
		Accounts: []engine.OutlierAccountInput{{Platform: "zero", Handle: "acct"}},
		MinLift:  floatp(0),
	}
	_, out, err := outlierPostsHandler(context.Background(), nil, input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("json.Marshal(out) failed: %v", err)
	}
	if !strings.Contains(string(data), `"median":0`) {
		t.Errorf("expected median:0 in output, got: %s", data)
	}
}

// TestOutlierPostsHandler_OkAccountEmitsEmptyPostsArrayNotOmitted: when
// min_lift filters every row, an "ok" account must still marshal
// "posts":[], not omit the key — a caller needs to tell "fetched fine, zero
// rows passed the filter" apart from "this account was never fetched".
func TestOutlierPostsHandler_OkAccountEmitsEmptyPostsArrayNotOmitted(t *testing.T) {
	list := func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
		return engine.PostListing{
			Posts:  []engine.ShortPost{{ID: "p1", Value: i64p(100)}},
			Metric: "views",
		}, nil
	}
	withOutlierPlatforms(t, map[string]outlierPlatform{"onlyone": fakePlatform(list)})

	// min_lift high enough that the single post (lift 1.0, n=1) never passes.
	input := engine.OutlierPostsInput{
		Accounts: []engine.OutlierAccountInput{{Platform: "onlyone", Handle: "acct"}},
		MinLift:  floatp(99),
	}
	_, out, err := outlierPostsHandler(context.Background(), nil, input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out.Accounts) != 1 || out.Accounts[0].Status != engine.OutlierStatusOK {
		t.Fatalf("expected 1 ok account, got: %+v", out.Accounts)
	}
	if out.Accounts[0].Posts == nil {
		t.Fatal("Posts is nil, want a non-nil empty slice on an ok account")
	}
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("json.Marshal(out) failed: %v", err)
	}
	if !strings.Contains(string(data), `"posts":[]`) {
		t.Errorf(`expected "posts":[] in output, got: %s`, data)
	}
}

// TestOutlierPostsHandler_EmitsAccountAndDegradedMetrics pins the per-account
// observability contract: every classified account outcome increments
// outlier_posts_account_total exactly once, and a degraded listing increments
// outlier_posts_degraded_total by reason. The platform names are unique to
// this test so the assertions are exact even though the registry is process-wide.
//
// RED mutation: remove the observeOutlierAccountMetrics call in
// outlierPostsHandler.
func TestOutlierPostsHandler_EmitsAccountAndDegradedMetrics(t *testing.T) {
	initTestEngine(t)

	okListing := func(degraded string) func(context.Context, string, int) (engine.PostListing, error) {
		return func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
			return engine.PostListing{
				Posts:    []engine.ShortPost{{ID: "p1", Value: i64p(100)}},
				Metric:   engine.MetricViews,
				Degraded: degraded,
			}, nil
		}
	}
	withOutlierPlatforms(t, map[string]outlierPlatform{
		"metricspartial":     fakePlatform(okListing(engine.DegradedYouTubeStatsPartial)),
		"metricsunavailable": fakePlatform(okListing(engine.DegradedYouTubeStatsUnavailable)),
		"metricsmissing": fakePlatform(func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
			return engine.PostListing{}, fmt.Errorf("lookup: %w", engine.ErrAccountNotFound)
		}),
		"metricstimeout": fakePlatform(func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
			return engine.PostListing{}, context.DeadlineExceeded
		}),
		"metricserror": fakePlatform(func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
			return engine.PostListing{}, errors.New("upstream failed")
		}),
	})

	input := engine.OutlierPostsInput{Accounts: []engine.OutlierAccountInput{
		{Platform: "metricspartial", Handle: "acct"},
		{Platform: "metricsunavailable", Handle: "acct"},
		{Platform: "metricsmissing", Handle: "acct"},
		{Platform: "metricstimeout", Handle: "acct"},
		{Platform: "metricserror", Handle: "acct"},
	}}
	_, out, err := outlierPostsHandler(context.Background(), nil, input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(out.Accounts) != 5 {
		t.Fatalf("want 5 accounts, got %d", len(out.Accounts))
	}

	snap := engine.Reg().Snapshot()
	want := map[string]int64{
		"outlier_posts_account_total{platform=metricspartial,status=ok}":        1,
		"outlier_posts_account_total{platform=metricsunavailable,status=ok}":    1,
		"outlier_posts_account_total{platform=metricsmissing,status=not_found}": 1,
		"outlier_posts_account_total{platform=metricstimeout,status=timeout}":   1,
		"outlier_posts_account_total{platform=metricserror,status=error}":       1,
		"outlier_posts_degraded_total{reason=youtube_stats_partial}":            1,
		"outlier_posts_degraded_total{reason=youtube_stats_unavailable}":        1,
	}
	for key, wantValue := range want {
		if got := snap[key]; got != wantValue {
			t.Errorf("%s = %d, want %d", key, got, wantValue)
		}
	}

	formatted := engine.FormatMetrics()
	for key := range want {
		if !strings.Contains(formatted, key+" 1") {
			t.Errorf("FormatMetrics missing %q\n--- output ---\n%s", key, formatted)
		}
	}
}

// TestObserveOutlierAccountMetrics_NotStartedLabel: queue starvation is still
// status=error in the MCP-visible result, but the metric must use the more
// precise not_started label — no fetch was attempted.
//
// RED mutation: drop the errors.Is(fetchErr, errOutlierNotStarted) branch in
// observeOutlierAccountMetrics.
func TestObserveOutlierAccountMetrics_NotStartedLabel(t *testing.T) {
	initTestEngine(t)

	acc := validatedOutlierAccount{Platform: "metricsnotstarted", Handle: "acct"}
	result := buildOutlierAccountResult(acc, engine.PostListing{}, errOutlierNotStarted, 30, 1.5)
	if result.Status != engine.OutlierStatusError {
		t.Fatalf("test premise broken: MCP status = %q, want error", result.Status)
	}
	observeOutlierAccountMetrics(acc, result, errOutlierNotStarted)

	snap := engine.Reg().Snapshot()
	if got := snap["outlier_posts_account_total{platform=metricsnotstarted,status=not_started}"]; got != 1 {
		t.Errorf("not_started metric = %d, want 1", got)
	}
	if got := snap["outlier_posts_account_total{platform=metricsnotstarted,status=error}"]; got != 0 {
		t.Errorf("error metric = %d, want 0 for a queue-starved account", got)
	}
}

// --- validateOutlierInput ---

func TestValidateOutlierInput_DedupesAndClamps(t *testing.T) {
	input := engine.OutlierPostsInput{
		Accounts: []engine.OutlierAccountInput{
			{Platform: "tiktok", Handle: "@ZachKing"},
			{Platform: "tiktok", Handle: "zachking"}, // dup after canon
		},
		Posts: 999, // clamp to 50
	}
	accounts, posts, minLift, err := validateOutlierInput(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(accounts) != 1 {
		t.Fatalf("want 1 account after dedupe, got %d", len(accounts))
	}
	if posts != outlierMaxPosts {
		t.Errorf("posts: got %d, want %d (clamped)", posts, outlierMaxPosts)
	}
	if minLift != outlierDefaultMinLift {
		t.Errorf("minLift: got %v, want default %v", minLift, outlierDefaultMinLift)
	}
}

func TestValidateOutlierInput_BadPlatformNamesEveryBadEntry(t *testing.T) {
	input := engine.OutlierPostsInput{
		Accounts: []engine.OutlierAccountInput{
			{Platform: "instagram", Handle: "a"},
			{Platform: "tiktok", Handle: "--evil"},
		},
	}
	_, _, _, err := validateOutlierInput(input)
	if err == nil {
		t.Fatal("expected an error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "instagram/a") || !strings.Contains(msg, "tiktok/--evil") {
		t.Errorf("error must name every bad entry, got: %v", err)
	}
}

func TestValidateOutlierInput_MinLiftZeroIsExplicit(t *testing.T) {
	input := engine.OutlierPostsInput{
		Accounts: []engine.OutlierAccountInput{{Platform: "tiktok", Handle: "zachking"}},
		MinLift:  floatp(0),
	}
	_, _, minLift, err := validateOutlierInput(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if minLift != 0 {
		t.Errorf("minLift: got %v, want 0 (explicit)", minLift)
	}
}

// --- timeout classification: exec.Cmd.Wait on a killed process returns
// "signal: killed", which does NOT wrap context.DeadlineExceeded. Without
// the actx.Err() fold in loadOutlierListingShared, a real per-account
// timeout (once the fetch has started) would misclassify as status="error"
// instead of "timeout" — exec.Cmd.Wait on a context-killed process returns
// "signal: killed", which does not itself wrap context.DeadlineExceeded.
//
// Tests loadOutlierListingShared directly (not the outer loadOutlierListing)
// with a shrunk outlierAccountTimeout, restored via defer, so the test
// resolves in milliseconds and — critically — does not leave a goroutine
// running in the background holding a real outlierSem slot for the default
// 25s+100s ceiling (which would happen if a short-lived CALLER ctx were used
// with the outer wrapper instead: the underlying shared fetch is decoupled
// from caller cancellation by design, so it keeps running regardless).
//
// RED mutation: delete the `if actx.Err() != nil { ferr = fmt.Errorf(...) }`
// fold in loadOutlierListingShared.
func TestLoadOutlierListingShared_TimeoutFoldsIntoClassifiableError(t *testing.T) {
	origTimeout := outlierAccountTimeout
	outlierAccountTimeout = 30 * time.Millisecond
	defer func() { outlierAccountTimeout = origTimeout }()

	list := func(actx context.Context, _ string, _ int) (engine.PostListing, error) {
		<-actx.Done() // simulate exec.CommandContext blocking until the context kills it
		return engine.PostListing{}, errors.New("signal: killed")
	}

	started := make(chan struct{})
	_, err := loadOutlierListingShared(context.Background(), "tiktok", "acct-timeout-fold-test", list, started)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected errors.Is(err, context.DeadlineExceeded), got: %v", err)
	}
}

func floatp(f float64) *float64 { return &f }

// derefFloat64 is a test-only helper for readable failure messages (%v on a
// non-nil *float64 prints the pointer address, not the value).
func derefFloat64(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// TestAssembleOutlierPosts_FiltersOnRawLift: a raw lift of 1.495 displays as
// 1.50 but is below the default min_lift and must be filtered out; a lower
// custom threshold keeps it.
//
// RED mutation: filter on sp.Lift (rounded) instead of sp.RawLift in
// assembleOutlierPosts (tool_outlier_posts.go).
func TestAssembleOutlierPosts_FiltersOnRawLift(t *testing.T) {
	_, _, scored := engine.ScoreAccount([]engine.ShortPost{
		{ID: "b1", Value: i64p(200)}, {ID: "b2", Value: i64p(200)}, {ID: "b3", Value: i64p(200)},
		{ID: "edge", Value: i64p(299)}, // median 200 → raw lift 1.495, displayed 1.50
	})
	has := func(posts []engine.OutlierPost) bool {
		for _, p := range posts {
			if p.ID == "edge" {
				return true
			}
		}
		return false
	}
	if has(assembleOutlierPosts(scored, outlierDefaultMinLift)) {
		t.Error("a raw lift of 1.495 passed the 1.5 filter because it rounds to 1.50")
	}
	if !has(assembleOutlierPosts(scored, 1.49)) {
		t.Error("a raw lift of 1.495 must pass a 1.49 filter")
	}
}

// RED mutation: `if posts <= 0` back in resolveOutlierPosts.
func TestResolveOutlierPosts_NegativeClampsToMinimum(t *testing.T) {
	if got := resolveOutlierPosts(-5); got != outlierMinPosts {
		t.Errorf("posts=-5: got %d, want the minimum %d", got, outlierMinPosts)
	}
	if got := resolveOutlierPosts(0); got != outlierDefaultPosts {
		t.Errorf("posts=0 (not supplied): got %d, want the default %d", got, outlierDefaultPosts)
	}
}
