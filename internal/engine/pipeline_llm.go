package engine

// LLM summarization stage. Translates tier-based budgeting into the
// engllm.SummarizeOpts shape consumed by the summarization primitive.

import (
	"context"

	engllm "github.com/anatolykoptev/go-engine/llm"
)

// runLLMSummarizeChain calls SummarizeWithTier on the shared llmInst.
// Failover across LLMModelFallbacks is handled by the transport-level chain
// wired in Init() via engllm.WithModelFallbackChain + WithPerAttemptTimeout +
// WithModelChainObserver — no per-attempt loop required here.
//
// The second return value (model string) is always "" because the transport
// chain does not surface which endpoint succeeded. The only caller
// (pipeline.go runLLM) uses it for a cosmetic log field (llm_model=...) that
// is omitted when the string is empty; no downstream logic depends on it.
func runLLMSummarizeChain(ctx context.Context, query string, opts PipelineOpts, tier LLMTier, charsPerToken float64, top []SearxngResult, contents map[string]string) (*LLMStructuredOutput, string, error) {
	if llmInst == nil {
		return nil, "", engllm.ErrUnavailable
	}

	sopts := engllm.SummarizeOpts{
		Query:           query,
		Instruction:     opts.Instruction,
		TotalBudget:     tier.InputBudget,
		CharsPerToken:   charsPerToken,
		MaxOutputTokens: tier.MaxOutput,
	}

	// DisableReasoning: cerebras-glm-4.7 at tierConfident burns all MaxOutput
	// tokens on chain-of-thought when reasoning_effort is not suppressed,
	// leaving content="". Models that do not support reasoning_effort ignore
	// this option; OpenAI/Anthropic models are unaffected.
	out, err := llmInst.SummarizeWithTier(ctx, sopts, top, contents, tier.Weights, tier.UseDeepPrompt, engllm.WithReasoningEffort("none"))
	if err != nil {
		return nil, "", err
	}
	return out, "", nil
}
