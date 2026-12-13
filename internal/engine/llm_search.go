package engine

import "context"

// ExpandWebSearchQueries generates semantically diverse web search query variants.
func ExpandWebSearchQueries(ctx context.Context, query string, n int) ([]string, error) {
	return llmInst.ExpandWebSearchQueries(ctx, query, n)
}

// SummarizeWithInstruction summarizes search results using a custom LLM instruction.
func SummarizeWithInstruction(ctx context.Context, query, instruction string, maxTokens int, charsPerToken float64, results []SearxngResult, contents map[string]string) (*LLMStructuredOutput, error) {
	return llmInst.SummarizeWithInstruction(ctx, query, instruction, maxTokens, charsPerToken, results, contents)
}
