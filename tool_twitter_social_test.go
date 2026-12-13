package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	stealth "github.com/anatolykoptev/go-stealth"
	twitter "github.com/anatolykoptev/go-twitter"
	"github.com/anatolykoptev/go-twitter/social"
)

// fakeGoSocial records lease queries and usage reports. Every lease is a
// distinct account whose proxy refuses connections, so the go-twitter call
// fails fast with an account-level verdict that must be reported back.
type fakeGoSocial struct {
	mu      sync.Mutex
	leases  []string // raw query of each GET /twitter/account
	reports []map[string]any
	n       int
	// identity, when set, is the browser identity every lease states.
	identity *social.Identity
}

func (f *fakeGoSocial) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /twitter/account", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.n++
		id := fmt.Sprintf("acc-%d", f.n)
		f.leases = append(f.leases, r.URL.RawQuery)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(social.Credentials{
			ID:          id,
			Credentials: map[string]string{"username": "u" + id, "auth_token": "t", "ct0": "c"},
			Proxy:       "http://127.0.0.1:1", // refused: no real X traffic from the test
			ExpiresIn:   60,
			Identity:    f.identity,
		})
	})
	mux.HandleFunc("POST /twitter/report/{id}", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["_id"] = r.PathValue("id")
		f.mu.Lock()
		f.reports = append(f.reports, body)
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

// TestTwitterSocial_LeaseCarriesEndpointHintAndReports pins the go-twitter
// v0.7.0 contract go-search depends on: the production socialTwitterAPI leases
// with ?endpoint=SearchTimeline and reports a verdict back to account service.
// Mutation: in tool_twitter.go socialTwitterAPI.SearchTweets, replace the
// twitter.SearchTweetsWithSocial call with a bare a.sc.AcquireAccount(ctx,
// "twitter") => no endpoint hint and no report => both assertions go RED.
// The rate_limit window needs a real X response and cannot be faked from a
// consumer (the GraphQL base URL is package-private); go-twitter covers it in
// ratelimit_headers_test.go.
func TestTwitterSocial_LeaseCarriesEndpointHintAndReports(t *testing.T) {
	f := &fakeGoSocial{}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)

	api := socialTwitterAPI{sc: social.NewClient(srv.URL, "test-token", "go-search-test")}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, _ = api.SearchTweets(ctx, "golang", twitter.SearchLatest, 5) // fails: proxy refuses

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.leases) == 0 {
		t.Fatal("no lease request reached account service")
	}
	for _, q := range f.leases {
		if !strings.Contains(q, "endpoint=SearchTimeline") {
			t.Errorf("lease query %q lacks endpoint=SearchTimeline", q)
		}
	}
	if len(f.reports) == 0 {
		t.Fatal("no usage report reached account service")
	}
	for _, r := range f.reports {
		if s, _ := r["status"].(string); s == "" {
			t.Errorf("report %v has no status", r["_id"])
		}
	}
}

// TestFlushSocialReports_CallsGoTwitterFlushWithDeadline pins the shutdown
// flush. The reports it waits for are only queued on a final success verdict
// from a real X response, which a consumer cannot fake, so the test swaps the
// go-twitter entry point and checks it is called, with a bounded ctx, and that
// its error does not escape.
// Mutation: delete the flushReports(ctx) call in tool_twitter.go
// flushSocialReports => "FlushSocialReports not called" goes RED.
func TestFlushSocialReports_CallsGoTwitterFlushWithDeadline(t *testing.T) {
	orig := flushReports
	t.Cleanup(func() { flushReports = orig })
	var calls int
	var hasDeadline bool
	flushReports = func(ctx context.Context) error {
		calls++
		_, hasDeadline = ctx.Deadline()
		return context.DeadlineExceeded
	}
	flushSocialReports(time.Second)
	if calls != 1 {
		t.Fatalf("FlushSocialReports not called exactly once (calls=%d)", calls)
	}
	if !hasDeadline {
		t.Fatal("flush ctx has no deadline: a stuck account service would hang shutdown")
	}
}

// TestShutdown_DefersSocialReportFlush pins the wiring: main must defer
// flushSocialReports, otherwise a SIGTERM drops the last queued reports.
// Mutation: delete the `defer flushSocialReports(...)` line in main.go => RED.
func TestShutdown_DefersSocialReportFlush(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "main" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ds, ok := n.(*ast.DeferStmt)
			if !ok {
				return true
			}
			if id, ok := ds.Call.Fun.(*ast.Ident); ok && id.Name == "flushSocialReports" {
				found = true
			}
			return true
		})
	}
	if !found {
		t.Fatal("main() does not defer flushSocialReports")
	}
}

// TestTwitterSocial_LeaseIdentity pins how go-twitter >= v0.8.6 treats the
// browser identity a lease states: a go-stealth profile name it knows is
// applied (the call proceeds to the network, here refused by the proxy), one it
// does not know skips the lease with ErrLeaseIdentity instead of presenting a
// different browser. An account service that sends a stale profile name would
// turn every X call into this error.
func TestTwitterSocial_LeaseIdentity(t *testing.T) {
	cases := []struct {
		name     string
		identity social.Identity
		wantErr  bool
	}{
		{"known profile", social.Identity{TLSProfile: string(stealth.ProfileChrome152), UserAgent: stealth.UserAgentForProfile(stealth.ProfileChrome152)}, false},
		{"unknown profile", social.Identity{TLSProfile: "chrome_999", UserAgent: "Mozilla/5.0 test"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := tc.identity
			f := &fakeGoSocial{identity: &id}
			srv := httptest.NewServer(f.handler())
			t.Cleanup(srv.Close)
			api := socialTwitterAPI{sc: social.NewClient(srv.URL, "test-token", "go-search-test")}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			_, err := api.SearchTweets(ctx, "golang", twitter.SearchLatest, 5)
			if got := errors.Is(err, twitter.ErrLeaseIdentity); got != tc.wantErr {
				t.Fatalf("errors.Is(err, ErrLeaseIdentity) = %v, want %v (err: %v)", got, tc.wantErr, err)
			}
		})
	}
}
