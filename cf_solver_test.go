package main

// cf_solver_test.go — the go-stealth CF solver authenticates to ox-browser
// (ox-browser#173).
//
// Falsification contract:
//   - TestCFSolver_SendsInternalSecret: pin go-stealth back to v1.22.2 (go.mod
//     + vendor) → the solver's POST /solve carries no X-Internal-Secret → RED.
//     Equally RED if newCFSolver (config.go) stops building the ox-browser
//     solver from oxURL.
//   - TestCFSolver_NoSecretToOtherOrigins: a library that attached the secret
//     unscoped (or let a redirect carry it off-origin) → foreign origin sees
//     the header → RED.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	stealth "github.com/anatolykoptev/go-stealth"
)

const testCFSecret = "cf-solver-secret-under-test"

// headerLog records X-Internal-Secret per inbound request.
type headerLog struct {
	mu   sync.Mutex
	vals []string
}

func (h *headerLog) add(v string) { h.mu.Lock(); h.vals = append(h.vals, v); h.mu.Unlock() }
func (h *headerLog) all() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.vals...)
}

func solveOnce(t *testing.T, oxURL string) {
	t.Helper()
	s := newCFSolver(oxURL, "")
	solver, ok := s.(interface {
		Solve(string, *stealth.CloudflareError) (string, error)
	})
	if !ok {
		t.Fatalf("newCFSolver(%q) = %T, want a solver with Solve", oxURL, s)
	}
	// Result is irrelevant to the header assertions (a redirected foreign
	// origin may answer anything); only what each origin received matters.
	_, _ = solver.Solve("example.com", nil)
}

func solveBody(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "ok", "cookies": map[string]string{"cf_clearance": "tok"},
	})
}

func TestCFSolver_SendsInternalSecret(t *testing.T) {
	t.Setenv("INTERNAL_SERVICE_SECRET", testCFSecret)
	var log headerLog
	ox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/solve" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		log.add(r.Header.Get("X-Internal-Secret"))
		solveBody(w)
	}))
	defer ox.Close()

	solveOnce(t, ox.URL)

	got := log.all()
	if len(got) != 1 {
		t.Fatalf("ox-browser stand-in got %d /solve requests, want 1", len(got))
	}
	if got[0] != testCFSecret {
		t.Fatalf("X-Internal-Secret on /solve = %q, want the configured secret", got[0])
	}
}

func TestCFSolver_NoSecretToOtherOrigins(t *testing.T) {
	t.Setenv("INTERNAL_SERVICE_SECRET", testCFSecret)
	var foreign headerLog
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreign.add(r.Header.Get("X-Internal-Secret"))
		solveBody(w)
	}))
	defer other.Close()

	// The stand-in answers /solve with a 307 (method + headers preserved by
	// net/http) to a different origin.
	ox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/solve", http.StatusTemporaryRedirect)
	}))
	defer ox.Close()

	solveOnce(t, ox.URL)

	got := foreign.all()
	if len(got) == 0 {
		t.Fatal("redirect target was never reached; test does not exercise the off-origin hop")
	}
	for _, v := range got {
		if v != "" {
			t.Fatalf("off-origin redirect target received X-Internal-Secret %q, want none", v)
		}
	}
}

// Empty INTERNAL_SERVICE_SECRET: the solver sends no header (and no error), the
// documented soft-rollout behaviour; the startup WARN lives in engine init.
func TestCFSolver_EmptySecretSendsNoHeader(t *testing.T) {
	t.Setenv("INTERNAL_SERVICE_SECRET", "")
	var log headerLog
	ox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r.Header.Get("X-Internal-Secret"))
		solveBody(w)
	}))
	defer ox.Close()

	solveOnce(t, ox.URL)

	got := log.all()
	if len(got) != 1 || got[0] != "" {
		t.Fatalf("empty INTERNAL_SERVICE_SECRET must send no header, got %q", got)
	}
}
