package queryclass

import (
	"errors"
	"fmt"
)

// Cost separates legs that are cheap to add from ones that spend quota, render
// pages or fetch transcripts.
type Cost int

// Costs. The zero value is Cheap.
const (
	Cheap Cost = iota
	Expensive
)

// Descriptor is what a source declares beside its adapter: the tags it serves,
// the tags it must not run for, and whether it is part of today's default set.
// It is the one place a source's applicability is stated.
type Descriptor struct {
	ID string
	// Serves lists tags (or parents: "code" serves every "code.*") that ADD
	// this source when it is not Default.
	Serves []Tag
	// Avoids lists tags that REMOVE this source, even a Default one.
	Avoids []Tag
	Cost   Cost
	// Default sources run for every query (today's legs).
	Default bool
}

// Skip records why a descriptor is not in the chosen set.
type Skip struct {
	ID     string
	Reason string // the Avoids tag that fired, or SkipCost
}

// SkipCost marks an Expensive source whose Serves tag matched below the
// strong-score bar and was not asserted.
const SkipCost = "cost"

// Select picks sources for r (plan D5): start from the Default set, ADD every
// non-default descriptor whose Serves matches a tag scoring >= tau, REMOVE one
// only when its Avoids matches a tag. An Expensive source is added only on an
// asserted tag or a strong score. Tags never remove a Default source on their
// own, so a misclassified query still gets today's legs. Order of all is kept.
func Select(all []Descriptor, r Result) (chosen []Descriptor, skipped []Skip) {
	for _, d := range all {
		if tag, hit := matchAny(d.Avoids, r, tau); hit {
			skipped = append(skipped, Skip{ID: d.ID, Reason: string(tag)})
			continue
		}
		if d.Default {
			chosen = append(chosen, d)
			continue
		}
		if _, hit := matchAny(d.Serves, r, tau); !hit {
			continue
		}
		if d.Cost == Expensive {
			if _, ok := matchAny(d.Serves, r, scoreStrong); !ok && !assertedMatch(d.Serves, r) {
				skipped = append(skipped, Skip{ID: d.ID, Reason: SkipCost})
				continue
			}
		}
		chosen = append(chosen, d)
	}
	return chosen, skipped
}

// matchAny returns the first descriptor tag that a result tag with score >= min
// falls within (result tag "code.wordpress" matches descriptor tag "code").
func matchAny(dtags []Tag, r Result, minScore float64) (Tag, bool) {
	for _, dt := range dtags {
		for _, ts := range r.Tags {
			if ts.Score >= minScore && ts.Tag.Within(dt) {
				return dt, true
			}
		}
	}
	return "", false
}

func assertedMatch(dtags []Tag, r Result) bool {
	for _, dt := range dtags {
		for _, ts := range r.Tags {
			if ts.Method == MethodAsserted && ts.Tag.Within(dt) {
				return true
			}
		}
	}
	return false
}

// Validate checks a descriptor set at startup: unique non-empty IDs, only
// known tags, and every descriptor either Default or Serving something (one
// with neither would silently never route). Consumers call it on their real
// registry in a test, so the check is derived from the registry, not a list.
func Validate(all []Descriptor) error {
	seen := map[string]struct{}{}
	var errs []error
	for _, d := range all {
		if d.ID == "" {
			errs = append(errs, errors.New("queryclass: descriptor with empty ID"))
			continue
		}
		if _, dup := seen[d.ID]; dup {
			errs = append(errs, fmt.Errorf("queryclass: duplicate descriptor %q", d.ID))
		}
		seen[d.ID] = struct{}{}
		if !d.Default && len(d.Serves) == 0 {
			errs = append(errs, fmt.Errorf("queryclass: descriptor %q is neither Default nor Serves any tag", d.ID))
		}
		for _, t := range append(append([]Tag(nil), d.Serves...), d.Avoids...) {
			if _, ok := ParseTag(string(t)); !ok {
				errs = append(errs, fmt.Errorf("queryclass: descriptor %q uses unknown tag %q", d.ID, t))
			}
		}
	}
	return errors.Join(errs...)
}
