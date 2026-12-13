package sources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testCookieBody = "# Netscape HTTP Cookie File\nyoutube.com\tFALSE\t/\tFALSE\t0\tSID\ttest123\n"

func TestYTCookieFetcher_Disabled(t *testing.T) {
	f := NewYTCookieFetcher("", "", 0)
	path, err := f.Path(context.Background())
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if path != "" {
		t.Fatalf("expected empty path, got %q", path)
	}
}

func TestYTCookieFetcher_Success_Cached(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(testCookieBody))
	}))
	defer srv.Close()

	f := NewYTCookieFetcher(srv.URL, "", time.Hour)
	ctx := context.Background()

	path1, err := f.Path(ctx)
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	path2, err := f.Path(ctx)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if path1 != path2 {
		t.Fatalf("expected same path, got %q vs %q", path1, path2)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP call, got %d", calls.Load())
	}
	data, err := os.ReadFile(path1)
	if err != nil {
		t.Fatalf("read cache file: %v", err)
	}
	if string(data) != testCookieBody {
		t.Fatalf("file contents mismatch: %q", string(data))
	}
}

func TestYTCookieFetcher_BearerAuth(t *testing.T) {
	const token = "secret-token"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(testCookieBody))
	}))
	defer srv.Close()

	f := NewYTCookieFetcher(srv.URL, token, time.Hour)
	path, err := f.Path(context.Background())
	if err != nil {
		t.Fatalf("expected success with valid token: %v", err)
	}
	if path == "" {
		t.Fatal("expected non-empty path")
	}
}

func TestYTCookieFetcher_404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	f := NewYTCookieFetcher(srv.URL, "", time.Hour)
	path, err := f.Path(context.Background())
	if err == nil {
		t.Fatal("expected error on 404")
	}
	if !strings.Contains(err.Error(), "not provisioned") {
		t.Fatalf("error should mention 'not provisioned', got: %v", err)
	}
	if path != "" {
		t.Fatalf("expected empty path on error, got %q", path)
	}
}

func TestYTCookieFetcher_500(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	f := NewYTCookieFetcher(srv.URL, "", time.Hour)
	path, err := f.Path(context.Background())
	if err == nil {
		t.Fatal("expected error on 500")
	}
	if !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("error should mention 'status 500', got: %v", err)
	}
	if path != "" {
		t.Fatalf("expected empty path on error, got %q", path)
	}
}

func TestYTCookieFetcher_TTLExpired(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(testCookieBody))
	}))
	defer srv.Close()

	f := NewYTCookieFetcher(srv.URL, "", 10*time.Millisecond)
	ctx := context.Background()

	if _, err := f.Path(ctx); err != nil {
		t.Fatalf("first call: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := f.Path(ctx); err != nil {
		t.Fatalf("second call after TTL: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 HTTP calls after TTL expiry, got %d", calls.Load())
	}
}

func TestYTCookieFetcher_CacheFileDeleted(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(testCookieBody))
	}))
	defer srv.Close()

	f := NewYTCookieFetcher(srv.URL, "", time.Hour)
	ctx := context.Background()

	path, err := f.Path(ctx)
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	// Delete the cached file to simulate external removal.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove cache file: %v", err)
	}
	path2, err := f.Path(ctx)
	if err != nil {
		t.Fatalf("second call after file deleted: %v", err)
	}
	if path2 == "" {
		t.Fatal("expected non-empty path on refetch")
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 HTTP calls (file was deleted), got %d", calls.Load())
	}
}
