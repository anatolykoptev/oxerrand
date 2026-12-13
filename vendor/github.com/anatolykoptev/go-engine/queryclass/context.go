package queryclass

import "context"

type ctxKey struct{}

// WithResult stores r in ctx so every layer (the search handler, go-engine's
// direct fan-out) sees the same decision.
func WithResult(ctx context.Context, r Result) context.Context {
	return context.WithValue(ctx, ctxKey{}, r)
}

// FromContext returns the Result stored by WithResult. When absent (a
// standalone go-engine consumer) the caller runs Classify itself.
func FromContext(ctx context.Context) (Result, bool) {
	r, ok := ctx.Value(ctxKey{}).(Result)
	return r, ok
}
