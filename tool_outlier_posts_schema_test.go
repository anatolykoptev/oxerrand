package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// TestOutlierPostsOutput_NullableFieldsValidateAgainstInferredSchema is the
// real oracle for the "missing is null, never 0" contract: go-sdk's AddTool
// infers OutlierPostsOutput's JSON schema from its Go types and then
// server-side VALIDATES every tool response against it before it reaches the
// client (mcp.server.go toolForErr -> applySchema(outJSON, outputResolved)).
// A handler unit test that only calls json.Marshal never exercises that
// validation step — a schema mismatch would surface only as a live tool-call
// failure, not a test failure.
//
// This builds the same schema AddTool would infer for engine.OutlierPostsOutput,
// resolves it, and validates a real handler response containing every
// "missing" case the plan requires to be null: a not_found account (no
// Median/Posts) and an ok account with one post lacking every optional
// metric (Views/Likes/Comments/Shares/Saves/Lift/DurationS/AgeHours all nil).
func TestOutlierPostsOutput_NullableFieldsValidateAgainstInferredSchema(t *testing.T) {
	withOutlierPlatforms(t, map[string]outlierPlatform{
		"tiktok": {
			Canon: func(h string) (string, error) { return h, nil },
			List: func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
				return engine.PostListing{
					Posts:  []engine.ShortPost{{ID: "no-metric-post"}}, // Value/Likes/... all nil
					Metric: engine.MetricViews,
				}, nil
			},
		},
		"youtube": {
			Canon: func(h string) (string, error) { return h, nil },
			List: func(_ context.Context, _ string, _ int) (engine.PostListing, error) {
				return engine.PostListing{}, engine.ErrAccountNotFound
			},
		},
	})

	input := engine.OutlierPostsInput{
		Accounts: []engine.OutlierAccountInput{
			{Platform: "tiktok", Handle: "a"},
			{Platform: "youtube", Handle: "b"},
		},
		MinLift: floatp(0),
	}
	_, out, err := outlierPostsHandler(context.Background(), nil, input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Sanity: the response really does contain the null cases under test —
	// otherwise a passing validation below would prove nothing.
	foundNotFoundWithNilMedian, foundPostWithNilViews := false, false
	for _, a := range out.Accounts {
		if a.Status == engine.OutlierStatusNotFound && a.Median == nil {
			foundNotFoundWithNilMedian = true
		}
		if a.Status == engine.OutlierStatusOK {
			for _, p := range a.Posts {
				if p.Views == nil {
					foundPostWithNilViews = true
				}
			}
		}
	}
	if !foundNotFoundWithNilMedian {
		t.Fatal("test setup broken: expected a not_found account with nil Median")
	}
	if !foundPostWithNilViews {
		t.Fatal("test setup broken: expected an ok account with a post carrying nil Views")
	}

	schema, err := jsonschema.For[engine.OutlierPostsOutput](nil)
	if err != nil {
		t.Fatalf("infer schema: %v", err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatalf("resolve schema: %v", err)
	}

	outBytes, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}
	var instance any
	if err := json.Unmarshal(outBytes, &instance); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}

	if err := resolved.Validate(instance); err != nil {
		t.Fatalf("output failed schema validation the real MCP server would also perform — "+
			"a nullable field's schema likely doesn't allow null: %v\ninstance: %s", err, outBytes)
	}
}
