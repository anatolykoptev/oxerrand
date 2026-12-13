package main

import (
	"testing"
	"time"
)

// TestToolTimeouts_HarvestPresent guards BUG-4: the harvest action's bulk
// orchestrator (enumerate + bounded per-video transcript fetch) timed out in
// live use at 1m30s MCP default when harvesting @veritasium with limit=4.
// The bulk path has a plan QA p95 < 600s for limit=200; the per-tool timeout
// must be at least 300s to give meaningful headroom even for small limits.
//
// The 4 youtube_* tools were later consolidated into one "youtube" tool with
// an `action` field (search/transcript/metadata/harvest); the transport-level
// timeout is keyed by tool NAME, so it now lives under "youtube" — sized for
// the harvest action, with search/transcript/metadata kept fast-failing via
// an inner context.WithTimeout(90s) in tool_youtube.go.
//
// RED on commit 6ebcdeb (entry absent); GREEN after toolTimeouts gains
// "youtube_channel_harvest": 600*time.Second (later renamed to "youtube").
func TestToolTimeouts_HarvestPresent(t *testing.T) {
	timeout, ok := toolTimeouts["youtube"]
	if !ok {
		t.Fatal("toolTimeouts missing \"youtube\" entry; harvest action will time out at 90s default")
	}
	const minRequired = 300 * time.Second
	if timeout < minRequired {
		t.Errorf("youtube timeout %v < required minimum %v", timeout, minRequired)
	}
}
