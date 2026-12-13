package engine

import "testing"

func TestResolveTier_Confident(t *testing.T) {
	scored := []ScoredResult{{Score: 0.88, CosineScore: 0.88}, {Score: 0.75, CosineScore: 0.75}, {Score: 0.60, CosineScore: 0.60}}
	tier := ResolveTier(scored)
	if tier.Name != "confident" {
		t.Errorf("expected confident, got %s", tier.Name)
	}
	if tier.InputBudget != 3000 {
		t.Errorf("expected 3000, got %d", tier.InputBudget)
	}
	if tier.MaxOutput != 1500 {
		t.Errorf("expected 1500, got %d", tier.MaxOutput)
	}
	if tier.UseDeepPrompt {
		t.Error("confident should use PromptBase")
	}
}

func TestResolveTier_Standard(t *testing.T) {
	scored := []ScoredResult{{Score: 0.72, CosineScore: 0.72}, {Score: 0.65, CosineScore: 0.65}, {Score: 0.58, CosineScore: 0.58}}
	tier := ResolveTier(scored)
	if tier.Name != "standard" {
		t.Errorf("expected standard, got %s", tier.Name)
	}
	if tier.InputBudget != 6000 {
		t.Errorf("expected 6000, got %d", tier.InputBudget)
	}
}

func TestResolveTier_Uncertain(t *testing.T) {
	scored := []ScoredResult{{Score: 0.55}, {Score: 0.50}, {Score: 0.45}}
	tier := ResolveTier(scored)
	if tier.Name != "uncertain" {
		t.Errorf("expected uncertain, got %s", tier.Name)
	}
	if tier.InputBudget != 8000 {
		t.Errorf("expected 8000, got %d", tier.InputBudget)
	}
}

func TestResolveTier_Empty(t *testing.T) {
	tier := ResolveTier(nil)
	if tier.Name != "standard" {
		t.Errorf("expected standard fallback, got %s", tier.Name)
	}
}

func TestResolveTier_NoEmbedder(t *testing.T) {
	scored := []ScoredResult{{Score: 0}, {Score: 0}, {Score: 0}}
	tier := ResolveTier(scored)
	if tier.Name != "standard" {
		t.Errorf("expected standard for zero scores, got %s", tier.Name)
	}
}
