package queryclass

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
)

// Embedder turns texts into vectors. The consuming service injects its own
// (go-search wraps its e5 embedder); go-engine carries no embedding client.
// Implementations should honour ctx, but the package does not rely on it: a
// call that outlives its deadline is abandoned.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

// EmbedMode selects what the embedding layer may do.
type EmbedMode int

// Embed modes. The zero value is Off so a forgotten flag cannot reroute traffic.
const (
	// EmbedOff never calls the embedder.
	EmbedOff EmbedMode = iota
	// EmbedShadow scores unasserted queries OFF the request path (bounded,
	// dropped when busy) and records agreement with the rules; the result is
	// never changed and the caller pays nothing.
	EmbedShadow
	// EmbedOn fills in a domain tag when the rules abstained. This is the one
	// mode that waits on the embedder inside a request, bounded by the
	// per-query timeout.
	EmbedOn
)

// Provisional embedding thresholds. Nothing is fitted yet: PR 2 measures them
// on the golden set in shadow before EmbedOn is allowed anywhere.
const (
	defaultEmbedTimeout = 150 * time.Millisecond
	defaultWarmTimeout  = 30 * time.Second
	defaultWarmRetry    = 30 * time.Second
	embedCooldown       = 30 * time.Second
	embedMinCosine      = 0.80
	embedMinMargin      = 0.03
	// shadowMaxInflight bounds concurrent shadow scorings; more are dropped.
	shadowMaxInflight = 4
)

const (
	metricShadowDropped = "queryclass_shadow_dropped_total"
	reasonTimeout       = "timeout"
	reasonError         = "error"
	reasonCooldown      = "cooldown"
	reasonNotReady      = "not_ready"
)

var (
	errEmbedTimeout  = errors.New("queryclass: embedder timed out")
	errEmbedCooldown = errors.New("queryclass: embedder cooling down after a failure")
	errEmbedNotReady = errors.New("queryclass: centroids not built yet")
	errEmbedShape    = errors.New("queryclass: embedder returned an unusable vector")
	// errCallerGone means the caller's own context ended: not an embedder
	// failure, so it neither starts the cooldown nor is counted.
	errCallerGone = errors.New("queryclass: caller context ended")
)

// EmbedLayer owns the embedder-facing state: the per-tag centroids (built once,
// in the background, with their own long timeout, never on a request), the
// failure cooldown and the shadow worker slots. Build one per process with
// NewEmbedLayer and hand it to WithEmbedder; share it across all calls.
type EmbedLayer struct {
	e         Embedder
	now       func() time.Time
	warmTO    time.Duration
	warmRetry time.Duration

	ready    atomic.Bool
	failedAt atomic.Int64 // unix nanos of the last failure, 0 = none
	shadow   chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	stopOnce sync.Once

	mu        sync.Mutex
	centroids []centroid
}

// LayerOption tunes NewEmbedLayer.
type LayerOption func(*EmbedLayer)

// WithWarmTimeout sets the deadline of one centroid build (default 30 s).
func WithWarmTimeout(d time.Duration) LayerOption {
	return func(l *EmbedLayer) {
		if d > 0 {
			l.warmTO = d
		}
	}
}

// WithWarmRetry sets the wait between failed centroid builds (default 30 s).
func WithWarmRetry(d time.Duration) LayerOption {
	return func(l *EmbedLayer) {
		if d > 0 {
			l.warmRetry = d
		}
	}
}

// NewEmbedLayer starts building the tag centroids in the background and
// returns at once. Until Ready reports true every scoring attempt is skipped
// (counted as not_ready), so a slow embedder never delays a search. Call Close
// to stop the warm-up retries.
func NewEmbedLayer(e Embedder, opts ...LayerOption) *EmbedLayer {
	ctx, cancel := context.WithCancel(context.Background()) //nolint:gosec // G118: cancel is stored on the layer and run by Close, not deferred
	l := &EmbedLayer{
		e: e, now: time.Now, warmTO: defaultWarmTimeout, warmRetry: defaultWarmRetry,
		shadow: make(chan struct{}, shadowMaxInflight), ctx: ctx, cancel: cancel,
	}
	for _, o := range opts {
		o(l)
	}
	if e != nil {
		go l.warm()
	}
	return l
}

// Ready reports whether the centroids are built.
func (l *EmbedLayer) Ready() bool { return l != nil && l.ready.Load() }

// Close cancels an in-flight centroid build and stops the warm-up retries.
// It also cancels in-flight shadow scores: their context derives from the
// layer's. Scoring that already has centroids keeps working.
func (l *EmbedLayer) Close() {
	if l != nil {
		l.stopOnce.Do(l.cancel)
	}
}

func (l *EmbedLayer) warm() {
	for {
		if l.ctx.Err() != nil {
			return // Close won the race with the retry timer: no more builds
		}
		ctx, cancel := context.WithTimeout(l.ctx, l.warmTO)
		err := l.buildCentroids(ctx)
		cancel()
		if err == nil {
			return
		}
		timer := time.NewTimer(l.warmRetry)
		select {
		case <-timer.C:
		case <-l.ctx.Done():
			timer.Stop() // Close leaves no timer pending for up to warmRetry
			return
		}
	}
}

// WithEmbedder enables the embedding layer. A nil layer or EmbedOff is inert.
func WithEmbedder(layer *EmbedLayer, mode EmbedMode) Option {
	return func(c *config) {
		if layer == nil || layer.e == nil || mode == EmbedOff {
			return
		}
		c.embed, c.mode = layer, mode
	}
}

// WithEmbedTimeout overrides the per-query embedder deadline.
func WithEmbedTimeout(d time.Duration) Option {
	return func(c *config) {
		if d > 0 {
			c.timeout = d
		}
	}
}

type centroid struct {
	tag Tag
	vec []float32
}

// applyEmbed runs layer 2 and returns the tags to use.
func applyEmbed(ctx context.Context, cfg *config, lower string, tags []TagScore) []TagScore {
	if cfg.embed == nil {
		return tags
	}
	if cfg.mode == EmbedShadow {
		cfg.embed.scoreShadow(cfg, lower, topDomain(tags))
		return tags
	}
	if hasDomain(tags) {
		return tags // rules decided; the embedder is only for abstentions
	}
	tag, cos, err := cfg.embed.score(ctx, lower, cfg.timeout)
	if err != nil {
		countEmbedError(cfg.metrics, err)
		return tags // fail open: rules-only result
	}
	if tag == "" {
		return tags
	}
	return finalize(append(append([]TagScore(nil), tags...), TagScore{Tag: tag, Score: cos, Method: MethodEmbed}))
}

// scoreShadow scores in a goroutine of its own, off the request path. It
// derives from the layer context, so Close ends an in-flight score (the
// request may end first); that ending is the layer shutting down, handled as
// errCallerGone. It takes one of shadowMaxInflight slots without blocking and
// drops the sample when none is free.
func (l *EmbedLayer) scoreShadow(cfg *config, lower string, rulesTag Tag) {
	if !l.Ready() {
		countEmbedError(cfg.metrics, errEmbedNotReady)
		return
	}
	select {
	case l.shadow <- struct{}{}:
	default:
		if cfg.metrics != nil {
			cfg.metrics.Incr(metricShadowDropped)
		}
		return
	}
	m, timeout := cfg.metrics, cfg.timeout
	go func() {
		defer func() { <-l.shadow }()
		tag, _, err := l.score(l.ctx, lower, timeout)
		if err != nil {
			countEmbedError(m, err)
			return
		}
		recordShadow(m, rulesTag, tag)
	}()
}

func countEmbedError(m *kitmetrics.Registry, err error) {
	if m == nil || errors.Is(err, errCallerGone) {
		return
	}
	reason := reasonError
	switch {
	case errors.Is(err, errEmbedTimeout):
		reason = reasonTimeout
	case errors.Is(err, errEmbedCooldown):
		reason = reasonCooldown
	case errors.Is(err, errEmbedNotReady):
		reason = reasonNotReady
	}
	m.Incr(kitmetrics.Label(metricEmbedError, "reason", reason))
}

func recordShadow(m *kitmetrics.Registry, rulesTag, embedTag Tag) {
	if m == nil {
		return
	}
	m.Incr(metricShadowTotal)
	if rulesTag == embedTag {
		return
	}
	m.Incr(kitmetrics.Label(metricShadowDiff, "rules_tag", orNone(rulesTag), "embed_tag", orNone(embedTag)))
}

func orNone(t Tag) string {
	if t == "" {
		return labelNone
	}
	return string(t)
}

// score returns the best-matching domain tag and its cosine, or "" when the
// query clears neither embedMinCosine nor embedMinMargin. A non-nil error means
// the layer is unavailable and the caller falls back to rules. Only an embedder
// error or this call's own deadline starts the cooldown; the caller's ctx
// ending does not.
func (l *EmbedLayer) score(parent context.Context, text string, timeout time.Duration) (Tag, float64, error) {
	if parent.Err() != nil {
		return "", 0, errCallerGone
	}
	if !l.Ready() {
		return "", 0, errEmbedNotReady
	}
	if l.coolingDown() {
		return "", 0, errEmbedCooldown
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	vecs, err := callEmbed(ctx, l.e, []string{text})
	if err == nil && len(vecs) != 1 {
		err = errEmbedShape
	}
	if err != nil {
		return "", 0, l.failure(parent, err)
	}
	q, ok := normalize(vecs[0])
	if !ok {
		return "", 0, l.failure(parent, errEmbedShape)
	}
	tag, cos := bestCentroid(q, l.snapshot())
	return tag, cos, nil
}

// failure classifies err: a caller that went away is not the embedder's fault.
func (l *EmbedLayer) failure(parent context.Context, err error) error {
	if parent.Err() != nil {
		return errCallerGone
	}
	l.failedAt.Store(l.now().UnixNano())
	return err
}

func (l *EmbedLayer) coolingDown() bool {
	at := l.failedAt.Load()
	return at != 0 && l.now().Sub(time.Unix(0, at)) < embedCooldown
}

func (l *EmbedLayer) snapshot() []centroid {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.centroids
}

// bestCentroid applies the cosine and margin gates; "" = abstain.
func bestCentroid(q []float32, cents []centroid) (Tag, float64) {
	var best, second float64
	var bestTag Tag
	for _, c := range cents {
		d := dot(q, c.vec)
		switch {
		case d > best:
			second, best, bestTag = best, d, c.tag
		case d > second:
			second = d
		}
	}
	if best < embedMinCosine || best-second < embedMinMargin {
		return "", best
	}
	return bestTag, best
}

// buildCentroids embeds every utterance in one batch and caches the per-tag
// means. It runs only from warm().
func (l *EmbedLayer) buildCentroids(ctx context.Context) error {
	var texts []string
	var owner []Tag
	for _, u := range utterances {
		for _, t := range u.texts {
			texts = append(texts, t)
			owner = append(owner, u.tag)
		}
	}
	vecs, err := callEmbed(ctx, l.e, texts)
	if err != nil {
		return err
	}
	if len(vecs) != len(texts) {
		return errEmbedShape
	}
	cents, err := centroidsOf(owner, vecs)
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.centroids = cents
	l.mu.Unlock()
	l.ready.Store(true)
	return nil
}

func centroidsOf(owner []Tag, vecs [][]float32) ([]centroid, error) {
	sums := map[Tag][]float32{}
	var order []Tag
	for i, v := range vecs {
		n, ok := normalize(v)
		if !ok {
			return nil, errEmbedShape
		}
		t := owner[i]
		sum, seen := sums[t]
		if !seen {
			order = append(order, t)
			sum = make([]float32, len(n))
		}
		if len(sum) != len(n) {
			return nil, errEmbedShape
		}
		for j := range n {
			sum[j] += n[j]
		}
		sums[t] = sum
	}
	out := make([]centroid, 0, len(order))
	for _, t := range order {
		c, ok := normalize(sums[t])
		if !ok {
			return nil, errEmbedShape
		}
		out = append(out, centroid{tag: t, vec: c})
	}
	return out, nil
}

// callEmbed runs e.Embed in its own goroutine and abandons it when ctx ends,
// so an embedder that ignores its context cannot hold a caller. Any outcome
// that arrives after ctx ended is reported as errEmbedTimeout, whichever of the
// result and the deadline select happens to pick: a cooperative embedder that
// returns ctx.Err() at the deadline must not flip the metric reason between
// timeout and error from run to run.
func callEmbed(ctx context.Context, e Embedder, texts []string) ([][]float32, error) {
	type out struct {
		v   [][]float32
		err error
	}
	ch := make(chan out, 1)
	go func() {
		v, err := e.Embed(ctx, texts)
		ch <- out{v, err}
	}()
	select {
	case o := <-ch:
		if o.err != nil && ctx.Err() != nil {
			return nil, errEmbedTimeout
		}
		return o.v, o.err
	case <-ctx.Done():
		return nil, errEmbedTimeout
	}
}

func normalize(v []float32) ([]float32, bool) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return nil, false
	}
	n := float32(math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x / n
	}
	return out, true
}

func dot(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}
