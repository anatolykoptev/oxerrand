package main

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/oxerrand/internal/engine"
)

// The "youtube" tool splits its ceiling in two: the three fast actions
// (search/transcript/metadata) run under an inner 90s fail-fast wrap
// (ytFastActionTimeout in tool_youtube.go), while harvest keeps the full
// outer toolTimeouts["youtube"] = 600s ceiling. Issue #175: nothing pinned
// that split.
//
// The derived deadline is NOT runtime-observable from the per-action
// functions: they are plain package-level funcs with no seam, and nothing on
// their fast paths reads ctx.Deadline() (verified: no Deadline() reader in
// internal/engine/sources/youtube_*.go or go-kit). So the split is pinned
// three ways:
//
//  1. TestYoutubeHandler_FastActionsWrapIncomingCtx — runtime: the handler is
//     called with a ctx that carries no deadline; a fast arm must consult the
//     parent's deadline (context.WithTimeout does exactly that, once, to clamp
//     against the parent), the harvest arm must not.
//  2. TestYoutubeHandler_FastActionTimeoutWiring — AST: the three arms wrap
//     with context.WithTimeout(ctx, ytFastActionTimeout) and feed the wrapped
//     ctx to the action function; the harvest arm passes the caller ctx
//     unwrapped (repo precedent: TestShutdown_DefersSocialReportFlush).
//  3. TestYtFastActionTimeout_Pinned90Seconds /
//     TestToolTimeouts_YoutubeHarvestCeiling600s — the two values.

// recordingCtx is a context that carries no deadline and is never canceled.
// context.WithTimeout consults the parent's Deadline() exactly once (to clamp
// the new deadline against any parent deadline) and Done() once (cancel
// propagation); downstream code only ever sees the derived timerCtx. A
// Deadline() call on the parent is therefore proof that the handler wrapped
// the incoming ctx in a timeout.
type recordingCtx struct {
	deadlineCalls int
}

func (r *recordingCtx) Deadline() (time.Time, bool) { r.deadlineCalls++; return time.Time{}, false }
func (r *recordingCtx) Done() <-chan struct{}       { return nil }
func (r *recordingCtx) Err() error                  { return nil }
func (r *recordingCtx) Value(key any) any           { return nil }

// TestYoutubeHandler_FastActionsWrapIncomingCtx proves at runtime that the
// three fast actions run under a timeout wrap while harvest does not: each
// subtest calls youtubeHandler with a ctx that carries no deadline and takes
// a deterministic fast path (cache hit, or a non-allowlisted target that
// fails validation before any network/exec). The fast arms must consult the
// parent's deadline (the handler's context.WithTimeout does, exactly once);
// the harvest arm must not touch it.
//
// Mutation: remove any one `context.WithTimeout(ctx, ytFastActionTimeout)`
// wrap in tool_youtube.go => the matching subtest goes RED (deadlineCalls
// stays 0).
func TestYoutubeHandler_FastActionsWrapIncomingCtx(t *testing.T) {
	t.Run("search wraps the incoming ctx", func(t *testing.T) {
		initTestEngine(t)
		ctx := &recordingCtx{}
		// Cache hit keeps the arm off the network: youtubeSearch reads the
		// cache with the wrapped ctx and returns the cached summary.
		key := engine.CacheKey("youtube_search", "yt-timeout-search", "", "3")
		engine.CacheSet(context.Background(), key, engine.SmartSearchOutput{
			Query: "yt-timeout-search", Answer: "cached summary",
		})
		_, got, err := youtubeHandler(ctx, nil, engine.YouTubeInput{
			Action: "search",
			Search: &engine.YouTubeSearchInput{Query: "yt-timeout-search"},
		})
		if err != nil {
			t.Fatalf("handler err = %v", err)
		}
		if got.Search == nil || got.Search.Summary != "cached summary" {
			t.Fatalf("unexpected search output: %+v", got.Search)
		}
		if ctx.deadlineCalls == 0 {
			t.Fatal("search arm did not wrap the incoming ctx with context.WithTimeout")
		}
	})

	t.Run("transcript wraps the incoming ctx", func(t *testing.T) {
		initTestEngine(t)
		ctx := &recordingCtx{}
		ct := &engine.CachedTranscript{VideoID: "yt-timeout-xfer", CachedAt: time.Now()}
		ct.Chunks = append(ct.Chunks, engine.TranscriptChunk{Index: 0, Text: "chunk 0"})
		engine.TranscriptCacheSet(context.Background(), "yt-timeout-xfer", ct)
		_, got, err := youtubeHandler(ctx, nil, engine.YouTubeInput{
			Action:     "transcript",
			Transcript: &engine.TranscriptInput{VideoID: "yt-timeout-xfer"},
		})
		if err != nil {
			t.Fatalf("handler err = %v", err)
		}
		if got.Transcript == nil || got.Transcript.ChunkCount != 1 {
			t.Fatalf("unexpected transcript output: %+v", got.Transcript)
		}
		if ctx.deadlineCalls == 0 {
			t.Fatal("transcript arm did not wrap the incoming ctx with context.WithTimeout")
		}
	})

	t.Run("metadata wraps the incoming ctx", func(t *testing.T) {
		initTestEngine(t)
		ctx := &recordingCtx{}
		// Non-allowlisted host: normalizeTarget rejects it before any
		// network/yt-dlp work, so the arm stays deterministic.
		_, _, err := youtubeHandler(ctx, nil, engine.YouTubeInput{
			Action:   "metadata",
			Metadata: &engine.YouTubeMetadataInput{Target: "https://example.com/not-youtube"},
		})
		if err == nil {
			t.Fatal("expected the non-allowlisted target to fail fast, got nil error")
		}
		if ctx.deadlineCalls == 0 {
			t.Fatal("metadata arm did not wrap the incoming ctx with context.WithTimeout")
		}
	})

	t.Run("harvest keeps the caller ctx unwrapped", func(t *testing.T) {
		initTestEngine(t)
		ctx := &recordingCtx{}
		_, _, err := youtubeHandler(ctx, nil, engine.YouTubeInput{
			Action:  "harvest",
			Harvest: &engine.ChannelHarvestInput{Target: "https://example.com/not-youtube"},
		})
		if err == nil {
			t.Fatal("expected the non-allowlisted target to fail fast, got nil error")
		}
		if ctx.deadlineCalls != 0 {
			t.Fatalf("harvest arm wrapped the incoming ctx (parent deadline consulted %d time(s)); "+
				"harvest must keep the outer toolTimeouts ceiling only", ctx.deadlineCalls)
		}
	})
}

// TestYoutubeHandler_FastActionTimeoutWiring pins the wiring structurally:
// the search/transcript/metadata arms must call their action function with
// the context returned by context.WithTimeout(ctx, ytFastActionTimeout), and
// the harvest arm must pass the caller's ctx straight through with no inner
// WithTimeout at all. The runtime test above proves the wrap happens; this
// test proves the wrap uses ytFastActionTimeout and that the wrapped ctx —
// not the bare one — reaches the action function.
//
// Mutation: remove any one `fctx, cancel := context.WithTimeout(ctx,
// ytFastActionTimeout)` line in tool_youtube.go => RED.
func TestYoutubeHandler_FastActionTimeoutWiring(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "tool_youtube.go", nil, 0)
	if err != nil {
		t.Fatalf("parse tool_youtube.go: %v", err)
	}

	var handler *ast.FuncDecl
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "youtubeHandler" {
			handler = fn
			break
		}
	}
	if handler == nil {
		t.Fatal("youtubeHandler not found in tool_youtube.go")
	}

	sw := ytTimeoutSwitch(handler)
	cases := ytTimeoutCases(sw)

	for action, fnName := range map[string]string{
		"search":     "youtubeSearch",
		"transcript": "youtubeTranscript",
		"metadata":   "youtubeMetadata",
	} {
		c, ok := cases[action]
		if !ok {
			t.Fatalf("switch arm %q not found in youtubeHandler", action)
		}
		wrapped := ytTimeoutWrappedIdents(c.Body)
		if len(wrapped) == 0 {
			t.Errorf("action %q: arm has no context.WithTimeout(ctx, ytFastActionTimeout) wrap", action)
			continue
		}
		if !ytActionCalledWithAny(c.Body, fnName, wrapped) {
			t.Errorf("action %q: %s is not called with a context wrapped by "+
				"context.WithTimeout(ctx, ytFastActionTimeout) (%v)", action, fnName, wrapped)
		}
	}

	h, ok := cases["harvest"]
	if !ok {
		t.Fatal("switch arm \"harvest\" not found in youtubeHandler")
	}
	if n := len(ytAnyWithTimeoutCalls(h.Body)); n != 0 {
		t.Errorf("harvest arm must not apply an inner timeout, found %d context.WithTimeout call(s)", n)
	}
	if !ytActionCalledWith(h.Body, "youtubeHarvest", "ctx") {
		t.Error("harvest arm: youtubeHarvest is not called with the caller ctx unwrapped")
	}
}

// ytTimeoutSwitch returns the first switch statement in fn's body.
func ytTimeoutSwitch(fn *ast.FuncDecl) *ast.SwitchStmt {
	var sw *ast.SwitchStmt
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if sw == nil {
			if s, ok := n.(*ast.SwitchStmt); ok {
				sw = s
			}
		}
		return true
	})
	return sw
}

// ytTimeoutCases maps the string-labeled case clauses of sw by their label.
func ytTimeoutCases(sw *ast.SwitchStmt) map[string]*ast.CaseClause {
	cases := map[string]*ast.CaseClause{}
	if sw == nil {
		return cases
	}
	for _, stmt := range sw.Body.List {
		c, ok := stmt.(*ast.CaseClause)
		if !ok {
			continue
		}
		for _, expr := range c.List {
			if lit, ok := expr.(*ast.BasicLit); ok {
				cases[strings.Trim(lit.Value, `"`)] = c
			}
		}
	}
	return cases
}

// ytAnyWithTimeoutCalls returns every context.WithTimeout(...) call in stmts,
// whatever its arguments.
func ytAnyWithTimeoutCalls(stmts []ast.Stmt) []*ast.CallExpr {
	var out []*ast.CallExpr
	for _, s := range stmts {
		ast.Inspect(s, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "WithTimeout" {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "context" {
				out = append(out, call)
			}
			return true
		})
	}
	return out
}

// ytTimeoutWrappedIdents returns the identifiers bound from a
// context.WithTimeout(ctx, ytFastActionTimeout) call in stmts (the production
// arm binds `fctx, cancel := ...`).
func ytTimeoutWrappedIdents(stmts []ast.Stmt) []string {
	var out []string
	for _, s := range stmts {
		assign, ok := s.(*ast.AssignStmt)
		if !ok || (assign.Tok != token.DEFINE && assign.Tok != token.ASSIGN) {
			continue
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			continue
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "WithTimeout" {
			continue
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "context" || len(call.Args) != 2 {
			continue
		}
		first, ok1 := call.Args[0].(*ast.Ident)
		second, ok2 := call.Args[1].(*ast.Ident)
		if !ok1 || !ok2 || first.Name != "ctx" || second.Name != "ytFastActionTimeout" {
			continue
		}
		for _, lhs := range assign.Lhs {
			if id, ok := lhs.(*ast.Ident); ok {
				out = append(out, id.Name)
			}
		}
	}
	return out
}

// ytActionCalledWith reports whether stmts contain a call to fnName whose
// first argument is the identifier ctxIdent.
func ytActionCalledWith(stmts []ast.Stmt, fnName, ctxIdent string) bool {
	return ytActionCalledWithAny(stmts, fnName, []string{ctxIdent})
}

// ytActionCalledWithAny reports whether stmts contain a call to fnName whose
// first argument is one of the idents in want.
func ytActionCalledWithAny(stmts []ast.Stmt, fnName string, want []string) bool {
	found := false
	for _, s := range stmts {
		ast.Inspect(s, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id, ok := call.Fun.(*ast.Ident)
			if !ok || id.Name != fnName || len(call.Args) == 0 {
				return true
			}
			arg, ok := call.Args[0].(*ast.Ident)
			if !ok {
				return true
			}
			for _, name := range want {
				if arg.Name == name {
					found = true
				}
			}
			return true
		})
	}
	return found
}

// TestYtFastActionTimeout_Pinned90Seconds pins the fast-action ceiling value.
// The wiring test references the constant by name; without this pin a silent
// 90s -> 600s edit would keep the wiring green while destroying the fail-fast
// behavior the inner wrap exists for (pre-consolidation youtube actions
// failed fast at 90s; the outer 600s ceiling must not swallow them).
func TestYtFastActionTimeout_Pinned90Seconds(t *testing.T) {
	if ytFastActionTimeout != 90*time.Second {
		t.Fatalf("ytFastActionTimeout = %v, want 90s", ytFastActionTimeout)
	}
}

// TestToolTimeouts_YoutubeHarvestCeiling600s pins the outer half of the
// split: the transport-level timeout that harvest legitimately relies on must
// stay 600s. TestToolTimeouts_HarvestPresent only pins the >=300s floor; the
// split comment in tool_youtube.go and main.go both document 600s as the
// harvest ceiling the fast actions must NOT inherit.
func TestToolTimeouts_YoutubeHarvestCeiling600s(t *testing.T) {
	if got := toolTimeouts["youtube"]; got != 600*time.Second {
		t.Fatalf("toolTimeouts[\"youtube\"] = %v, want 600s (harvest ceiling)", got)
	}
}
