package engine

import "context"

// CallLLM sends a prompt using the configured temperature and max_tokens.
func CallLLM(ctx context.Context, prompt string) (string, error) {
	reg.Incr(MetricLLMCalls)
	raw, err := llmInst.Complete(ctx, prompt)
	if err != nil {
		reg.Incr(MetricLLMErrors)
		return "", err
	}
	return raw, nil
}

// CallLLMWithSystem sends a prompt with a custom system message using the configured LLM.
func CallLLMWithSystem(ctx context.Context, system, prompt string) (string, error) {
	reg.Incr(MetricLLMCalls)
	raw, err := llmInst.CompleteWithSystem(ctx, system, prompt)
	if err != nil {
		reg.Incr(MetricLLMErrors)
		return "", err
	}
	return raw, nil
}
