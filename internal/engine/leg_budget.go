package engine

import "time"

// defaultPerSourceTimeout mirrors go-engine's (unexported) per-source default so
// the legs go-search owns (the always-on ox DDG leg, the ox escalation and its
// renderer fallback) share the deadline SearchDirect applies to each source.
const defaultPerSourceTimeout = 6 * time.Second

// directLegBudget is the deadline for one source leg, fallback included:
// SEARCH_PER_SOURCE_TIMEOUT, or go-engine's 6 s default when unset.
func directLegBudget() time.Duration {
	if cfg.SearchPerSourceTimeout > 0 {
		return cfg.SearchPerSourceTimeout
	}
	return defaultPerSourceTimeout
}
