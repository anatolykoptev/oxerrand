package engine

import (
	"testing"
)

func TestRewriteQueryDeterministic(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"passthrough short", "golang slog best practices", "golang slog practices"},
		{"remove how to", "how to use slog in golang", "use slog in golang"},
		{"remove what is", "what is structured logging", "structured logging"},
		{"normalize golang", "go language http server", "golang http server"},
		{"normalize js", "js async await tutorial", "js async await tutorial"},
		{"normalize js mid-sentence", "use js async await", "use javascript async await"},
		{"remove please", "please explain goroutines", "explain goroutines"},
		{"keep short query", "slog", "slog"},
		{"empty query", "", ""},
		{"preserve technical terms", "kubernetes pod affinity rules", "kubernetes pod affinity rules"},
		{"remove what are", "what are goroutines in go", "goroutines in go"},
		{"remove how do i", "how do i parse json in go", "parse json in go"},
		{"remove explain prefix", "explain goroutines", "goroutines"},
		{"normalize ts", "use ts decorators", "use typescript decorators"},
		{"normalize ts mid-sentence", "use ts with react", "use typescript with react"},
		{"normalize k8s", "k8s pod scheduling", "k8s pod scheduling"},
		{"normalize k8s mid-sentence", "deploy with k8s cluster", "deploy with kubernetes cluster"},
		{"strip the a an", "the best way to use a goroutine in an app", "way to use goroutine in app"},
		{"all words stripped becomes original", "the a an", "the a an"},
		{"go lang normalize", "go lang concurrency patterns", "golang concurrency patterns"},
		{"case insensitive input", "How To Use SLOG in GoLang", "use slog in golang"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := RewriteQueryDeterministic(tc.input)
			if got != tc.want {
				t.Errorf("RewriteQueryDeterministic(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}
