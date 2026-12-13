package main

import (
	"context"
	"strings"
	"testing"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// TestYoutubeHandler_UnknownAction_Errors covers the consolidated "youtube"
// tool's dispatch default case: an action outside the 4 known values must
// return a clear error (not panic), naming the offending action and the
// valid set.
func TestYoutubeHandler_UnknownAction_Errors(t *testing.T) {
	_, _, err := youtubeHandler(context.Background(), nil, engine.YouTubeInput{Action: "bogus"})
	if err == nil {
		t.Fatal("expected error for unknown action, got nil")
	}
	if !strings.Contains(err.Error(), "bogus") {
		t.Errorf("error %q should name the offending action %q", err.Error(), "bogus")
	}
	for _, want := range []string{"search", "transcript", "metadata", "harvest"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention valid action %q", err.Error(), want)
		}
	}
}

// TestYoutubeHandler_SearchNilField_Errors: action="search" with no Search
// payload must fail clearly, naming the missing field.
func TestYoutubeHandler_SearchNilField_Errors(t *testing.T) {
	_, _, err := youtubeHandler(context.Background(), nil, engine.YouTubeInput{Action: "search"})
	if err == nil {
		t.Fatal("expected error for action=search with nil Search field, got nil")
	}
	if !strings.Contains(err.Error(), "search") {
		t.Errorf("error %q should name the missing \"search\" field", err.Error())
	}
}

// TestYoutubeHandler_TranscriptNilField_Errors: action="transcript" with no
// Transcript payload must fail clearly, naming the missing field.
func TestYoutubeHandler_TranscriptNilField_Errors(t *testing.T) {
	_, _, err := youtubeHandler(context.Background(), nil, engine.YouTubeInput{Action: "transcript"})
	if err == nil {
		t.Fatal("expected error for action=transcript with nil Transcript field, got nil")
	}
	if !strings.Contains(err.Error(), "transcript") {
		t.Errorf("error %q should name the missing \"transcript\" field", err.Error())
	}
}

// TestYoutubeHandler_MetadataNilField_Errors: action="metadata" with no
// Metadata payload must fail clearly, naming the missing field.
func TestYoutubeHandler_MetadataNilField_Errors(t *testing.T) {
	_, _, err := youtubeHandler(context.Background(), nil, engine.YouTubeInput{Action: "metadata"})
	if err == nil {
		t.Fatal("expected error for action=metadata with nil Metadata field, got nil")
	}
	if !strings.Contains(err.Error(), "metadata") {
		t.Errorf("error %q should name the missing \"metadata\" field", err.Error())
	}
}

// TestYoutubeHandler_HarvestNilField_Errors: action="harvest" with no
// Harvest payload must fail clearly, naming the missing field.
func TestYoutubeHandler_HarvestNilField_Errors(t *testing.T) {
	_, _, err := youtubeHandler(context.Background(), nil, engine.YouTubeInput{Action: "harvest"})
	if err == nil {
		t.Fatal("expected error for action=harvest with nil Harvest field, got nil")
	}
	if !strings.Contains(err.Error(), "harvest") {
		t.Errorf("error %q should name the missing \"harvest\" field", err.Error())
	}
}
