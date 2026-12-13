package main

import (
	"context"
	"log/slog"
	"sync"

	"github.com/anatolykoptev/go-engine/text"

	"github.com/anatolykoptev/oxerrand/internal/engine"
	"github.com/anatolykoptev/oxerrand/internal/engine/sources"
)

type searxngSourceTask = func() []engine.SearxngResult

// runParallelTasks runs every task concurrently and returns results in task
// registration order. Each task writes only its own slot, matching the manual
// WaitGroup fan-outs this helper replaces.
func runParallelTasks[T any](tasks []func() T) []T {
	results := make([]T, len(tasks))
	var wg sync.WaitGroup
	wg.Add(len(tasks))
	for i, task := range tasks {
		go func(idx int, run func() T) {
			defer wg.Done()
			results[idx] = run()
		}(i, task)
	}
	wg.Wait()
	return results
}

func flattenSearxngResultSlots(slots [][]engine.SearxngResult) []engine.SearxngResult {
	var out []engine.SearxngResult
	for _, slot := range slots {
		out = append(out, slot...)
	}
	return out
}

func searchStackOverflowSource(ctx context.Context, query, logPrefix string) []engine.SearxngResult {
	return searchRegistrySource(ctx, query, logPrefix, "stackoverflow api", sources.SearchStackOverflow)
}

func searchAskUbuntuSource(ctx context.Context, query, logPrefix string) []engine.SearxngResult {
	return searchRegistrySource(ctx, query, logPrefix, "askubuntu api", sources.SearchAskUbuntu)
}

func searchContext7Source(ctx context.Context, query, logPrefix string) []engine.SearxngResult {
	libName := text.ExtractLibraryName(query)
	if libName == "" {
		return nil
	}
	results, err := sources.SearchContext7(ctx, query, libName)
	if err != nil {
		slog.Warn(logPrefix+": context7 error", slog.Any("error", err))
		return nil
	}
	return results
}

func searchRegistrySource(
	ctx context.Context,
	query, logPrefix, label string,
	search func(context.Context, string) ([]engine.SearxngResult, error),
) []engine.SearxngResult {
	results, err := search(ctx, query)
	if err != nil {
		slog.Warn(logPrefix+": "+label+" error", slog.Any("error", err))
		return nil
	}
	return results
}

// sharedCodeSourceTasks builds the source=code fan-out in the fixed slot order
// shared by research and raw. githubTask is the only differing leg: research
// searches code fragments, while raw searches repository pages.
func sharedCodeSourceTasks(ctx context.Context, query, logPrefix string, githubTask searxngSourceTask) []searxngSourceTask {
	return []searxngSourceTask{
		func() []engine.SearxngResult { return searchStackOverflowSource(ctx, query, logPrefix) },
		func() []engine.SearxngResult { return searchAskUbuntuSource(ctx, query, logPrefix) },
		githubTask,
		func() []engine.SearxngResult { return searchContext7Source(ctx, query, logPrefix) },
		func() []engine.SearxngResult {
			return searchRegistrySource(ctx, query, logPrefix, "crates.io", sources.SearchCratesIO)
		},
		func() []engine.SearxngResult {
			return searchRegistrySource(ctx, query, logPrefix, "npm", sources.SearchNPM)
		},
		func() []engine.SearxngResult {
			return searchRegistrySource(ctx, query, logPrefix, "packagist", sources.SearchPackagist)
		},
		func() []engine.SearxngResult {
			return searchRegistrySource(ctx, query, logPrefix, "pkg.go.dev", sources.SearchPkgGoDev)
		},
		func() []engine.SearxngResult {
			return searchRegistrySource(ctx, query, logPrefix, "rubygems", sources.SearchRubyGems)
		},
		func() []engine.SearxngResult {
			return searchRegistrySource(ctx, query, logPrefix, "nuget", sources.SearchNuGet)
		},
		func() []engine.SearxngResult {
			return searchRegistrySource(ctx, query, logPrefix, "hexpm", sources.SearchHexPM)
		},
		func() []engine.SearxngResult {
			return searchRegistrySource(ctx, query, logPrefix, "gitlab", sources.SearchGitLabProjects)
		},
	}
}
