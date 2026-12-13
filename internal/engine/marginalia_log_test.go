package engine

// marginalia_log_test.go — the Marginalia key rides in the request URL path, so a failing
// request must never write it to a log, at any layer of the vendored go-engine/go-stealth
// stack (dual_browser fallback warning, source-failed warning, retry logs).
//
// RED against go-engine < v1.57.3 (dual_browser logged the full URL and the raw transport
// error), green once go-engine, go-kit and go-stealth carry the URL redaction.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/anatolykoptev/go-engine/search"
)

const marginaliaLogSentinel = "KEY-SENTINEL-123"

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// failingDoer fails every request the way net/http does: a *url.Error that holds the
// full request URL, wrapping a dial error.
type failingDoer struct{}

func (failingDoer) Do(_, rawURL string, _ map[string]string, _ io.Reader) ([]byte, map[string]string, int, error) {
	return nil, nil, 0, &url.Error{Op: "Get", URL: rawURL, Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}
}

type allowAll struct{}

func (allowAll) Acquire() bool { return true }

func TestMarginaliaKeyNeverReachesLogs(t *testing.T) {
	buf := &lockedBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	dcfg := search.DirectConfig{
		Browser:          failingDoer{},
		FallbackBrowser:  failingDoer{},
		MarginaliaDoer:   failingDoer{},
		Marginalia:       true,
		MarginaliaKey:    marginaliaLogSentinel,
		MarginaliaBudget: allowAll{},
	}
	search.SearchDirect(context.Background(), dcfg, "indie web", "en")

	out := buf.String()
	if !strings.Contains(out, "marginalia") || !strings.Contains(out, "connection refused") {
		t.Fatalf("the Marginalia failure was not logged, so the test does not reach the leaking layer:\n%s", out)
	}
	if strings.Contains(out, marginaliaLogSentinel) {
		t.Fatalf("the Marginalia key reached the logs:\n%s", out)
	}
}
