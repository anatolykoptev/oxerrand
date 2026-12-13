package sources

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/go-engine/fetch"
	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// fastGitHubRetry shrinks the retry policy so exhaustion paths run in milliseconds.
func fastGitHubRetry(t *testing.T, maxRetries int) {
	t.Helper()
	orig := fetch.DefaultRetryConfig
	fetch.DefaultRetryConfig.MaxRetries = maxRetries
	fetch.DefaultRetryConfig.InitialWait = time.Millisecond
	fetch.DefaultRetryConfig.MaxWait = 2 * time.Millisecond
	t.Cleanup(func() { fetch.DefaultRetryConfig = orig })
}

func ghRT(t *testing.T, fn func(call int) (*http.Response, error)) *int {
	t.Helper()
	calls := new(int)
	orig := engine.HTTPClient().Transport
	engine.HTTPClient().Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		*calls++
		return fn(*calls)
	})
	t.Cleanup(func() { engine.HTTPClient().Transport = orig })
	return calls
}

func ghResp(status int, body string, hdr map[string]string) *http.Response {
	rec := httptest.NewRecorder()
	for k, v := range hdr {
		rec.Header().Set(k, v)
	}
	rec.WriteHeader(status)
	_, _ = rec.WriteString(body)
	return rec.Result()
}

func TestDoGitHubCodeSearchRequestCharacterization(t *testing.T) {
	do := func(ctx context.Context) (int, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/search/code?q=x", nil)
		resp, err := doGitHubCodeSearchRequest(ctx, req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		return resp.StatusCode, nil
	}

	t.Run("transient network error is retried then succeeds", func(t *testing.T) {
		fastGitHubRetry(t, 3)
		calls := ghRT(t, func(n int) (*http.Response, error) {
			if n == 1 {
				return nil, &net.OpError{Op: "dial", Err: errors.New("refused")}
			}
			return ghResp(200, `{}`, nil), nil
		})
		status, err := do(context.Background())
		if err != nil || status != http.StatusOK || *calls != 2 {
			t.Fatalf("status=%d err=%v calls=%d", status, err, *calls)
		}
	})
	t.Run("non-retryable network error is returned as is after one call", func(t *testing.T) {
		fastGitHubRetry(t, 3)
		boom := errors.New("tls: bad certificate")
		calls := ghRT(t, func(int) (*http.Response, error) { return nil, boom })
		_, err := do(context.Background())
		if err == nil || !strings.Contains(err.Error(), "bad certificate") || *calls != 1 {
			t.Fatalf("err=%v calls=%d", err, *calls)
		}
	})
	t.Run("retryable network error exhausts the retries", func(t *testing.T) {
		fastGitHubRetry(t, 2)
		calls := ghRT(t, func(int) (*http.Response, error) { return nil, &net.OpError{Op: "dial", Err: errors.New("refused")} })
		_, err := do(context.Background())
		if err == nil || *calls != 3 {
			t.Fatalf("err=%v calls=%d, want 3 calls", err, *calls)
		}
	})
	t.Run("5xx exhausts retries with the API error", func(t *testing.T) {
		fastGitHubRetry(t, 2)
		calls := ghRT(t, func(int) (*http.Response, error) { return ghResp(503, `{"message":"unavailable"}`, nil), nil })
		_, err := do(context.Background())
		if err == nil || !strings.Contains(err.Error(), "HTTP 503") || !strings.Contains(err.Error(), "unavailable") || *calls != 3 {
			t.Fatalf("err=%v calls=%d", err, *calls)
		}
	})
	t.Run("4xx other than rate limit fails at once", func(t *testing.T) {
		fastGitHubRetry(t, 3)
		calls := ghRT(t, func(int) (*http.Response, error) { return ghResp(422, `{"message":"Validation Failed"}`, nil), nil })
		_, err := do(context.Background())
		if err == nil || !strings.Contains(err.Error(), "HTTP 422") || *calls != 1 {
			t.Fatalf("err=%v calls=%d", err, *calls)
		}
	})
	t.Run("rate limit with zero wait retries immediately", func(t *testing.T) {
		fastGitHubRetry(t, 3)
		calls := ghRT(t, func(n int) (*http.Response, error) {
			if n == 1 {
				return ghResp(429, `{}`, map[string]string{"Retry-After": "0"}), nil
			}
			return ghResp(200, `{}`, nil), nil
		})
		status, err := do(context.Background())
		if err != nil || status != http.StatusOK || *calls != 2 {
			t.Fatalf("status=%d err=%v calls=%d", status, err, *calls)
		}
	})
	t.Run("rate limit past the retry budget reports reset details", func(t *testing.T) {
		fastGitHubRetry(t, 1)
		calls := ghRT(t, func(int) (*http.Response, error) {
			return ghResp(403, `{}`, map[string]string{"Retry-After": "0"}), nil
		})
		_, err := do(context.Background())
		if err == nil || !strings.Contains(err.Error(), "github code search: HTTP 403 — rate limit exceeded") || *calls != 2 {
			t.Fatalf("err=%v calls=%d", err, *calls)
		}
	})
	t.Run("cancelled context returns its error before any request", func(t *testing.T) {
		fastGitHubRetry(t, 3)
		calls := ghRT(t, func(int) (*http.Response, error) { return ghResp(200, `{}`, nil), nil })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := do(ctx)
		if !errors.Is(err, context.Canceled) || *calls != 0 {
			t.Fatalf("err=%v calls=%d", err, *calls)
		}
	})
}
