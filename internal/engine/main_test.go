package engine

// TestMain seeds legacy cosine-gate defaults for the test suite. Existing
// tests were written against the old hardcoded constants (0.85 skip, 0.80
// tier-confident, 0.65 tier-standard, 0.60 deep-fetch). Production defaults
// have since been recalibrated lower for the e5-large distribution, but we
// keep legacy values in tests so existing assertions stay meaningful.

import (
	"context"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	cfg.CosineSkipThreshold = 0.85
	cfg.CosineTierConfidentMin = 0.80
	cfg.CosineTierStandardMin = 0.65
	cfg.CosineDeepFetchMin = 0.60
	// Relevance floor stays disabled in tests so they don't short-circuit
	// on synthetic low-score fixtures.
	cfg.MinTopScore = 0
	cfg.RequirePositiveCE = false
	// Fixtures fetch from loopback httptest servers; the production fetch-entry
	// guard (checkFetchURL) refuses those. Tests of the guard itself restore it.
	fetchURLGuard = func(context.Context, string) error { return nil }
	os.Exit(m.Run())
}
