package main

import (
	"bytes"
	"log/slog"
	"testing"
)

// An unparseable CE_OFFTOPIC_MIN (e.g. "abc") falls back to the default AND
// emits a warning naming the key and the rejected value.
// Mutation: config.go resolveCEOffTopicMin — revert the env.FloatE + Warn
// call site to plain env.Float: the default assertion still passes but the
// warning assertion fails.
func TestResolveCEOffTopicMinUnparseableWarns(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	t.Setenv("CE_OFFTOPIC_MIN", "abc")
	if got := resolveCEOffTopicMin(); got != float32(defaultCEOffTopicMin) {
		t.Fatalf("unparseable = %v, want %v", got, defaultCEOffTopicMin)
	}
	out := buf.String()
	if !bytes.Contains(buf.Bytes(), []byte("CE_OFFTOPIC_MIN")) || !bytes.Contains(buf.Bytes(), []byte("abc")) {
		t.Fatalf("expected warning naming key and rejected value, got %q", out)
	}
}
