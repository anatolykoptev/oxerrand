package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	kithttputil "github.com/anatolykoptev/go-kit/httputil"
)

// ProxyRequest without a proxy dials URLs taken from responses, so it must not
// reach internal addresses. The shared httpClient is unguarded on purpose; the
// fallback uses its own guarded client.
// Mutation: internal/engine/fetch.go proxyRequestDirect, send the request with
// httpClient.Do instead of proxyDirectClient.Do.
func TestProxyRequest_NoProxy_RefusesInternalDestination(t *testing.T) {
	origProxy, origHTTP := fetcherProxy, httpClient
	t.Cleanup(func() { fetcherProxy, httpClient = origProxy, origHTTP })
	fetcherProxy = fetch.New() // no proxy pool: BrowserClient() is nil
	if fetcherProxy.BrowserClient() != nil {
		t.Fatal("setup: want no proxy-backed client")
	}
	httpClient = &http.Client{Timeout: 10 * time.Second}

	var hits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("internal"))
	}))
	defer internal.Close()

	for name, target := range map[string]string{
		"loopback server":  internal.URL + "/health",
		"metadata literal": "http://169.254.169.254/latest/meta-data/",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ProxyRequest(context.Background(), http.MethodGet, target, nil, nil)
			if !errors.Is(err, kithttputil.ErrSSRFBlocked) {
				t.Fatalf("ProxyRequest(%s) error = %v, want errors.Is go-kit ErrSSRFBlocked", target, err)
			}
		})
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("internal server saw %d request(s), want 0", got)
	}
}
