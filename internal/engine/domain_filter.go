package engine

import (
	"net/url"
	"strings"
)

// DomainFilter provides efficient suffix-based matching of hosts against a
// blacklist. It is used for raw_web_search and research domain filtering.
//
// It builds a trie of reversed domain labels, so a 100k-domain blocklist can be
// checked in O(labels in host) per result instead of O(blacklist size).
// An optional keyword list catches brand variants (e.g. "pornhub" matches
// pornhub.run, en-pornhub.com, pornhubpremium.com, pornhubxxx.com).
type DomainFilter struct {
	root     *domainTrieNode
	size     int
	keywords []string
}

type domainTrieNode struct {
	children map[string]*domainTrieNode
	end      bool
}

// NewDomainFilter builds a filter from a list of domain suffixes and optional
// keyword substrings. Each domain entry may be a plain domain ("example.com"),
// a wildcard suffix (".example.com" or "example.com" — both match subdomains and
// the exact host), or a comment/empty line (ignored). A leading "*." is also
// stripped. Keyword entries are lowercased and matched as substrings inside any
// host label (e.g. "pornhub" matches pornhub.run, en-pornhub.com, etc.).
// Returns nil for empty input.
func NewDomainFilter(blacklist []string, keywords ...string) *DomainFilter {
	root := &domainTrieNode{}
	var size int
	for _, entry := range blacklist {
		d := normalizeDomainEntry(entry)
		if d == "" {
			continue
		}
		n := root
		labels := strings.Split(d, ".")
		for i := len(labels) - 1; i >= 0; i-- {
			label := labels[i]
			if n.children == nil {
				n.children = make(map[string]*domainTrieNode)
			}
			child, ok := n.children[label]
			if !ok {
				child = &domainTrieNode{}
				n.children[label] = child
			}
			n = child
		}
		n.end = true
		size++
	}

	var kw []string
	for _, k := range keywords {
		k = strings.TrimSpace(k)
		k = strings.ToLower(k)
		if k != "" {
			kw = append(kw, k)
		}
	}

	if size == 0 && len(kw) == 0 {
		return nil
	}
	return &DomainFilter{root: root, size: size, keywords: kw}
}

// normalizeDomainEntry cleans a single blacklist line. It strips comments,
// whitespace, leading "*.", and optional trailing dots. It returns the empty
// string for blank/comment lines.
func normalizeDomainEntry(entry string) string {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return ""
	}
	if i := strings.IndexAny(entry, "#;"); i >= 0 {
		entry = entry[:i]
	}
	entry = strings.TrimSpace(entry)
	entry = strings.TrimPrefix(entry, "*.")
	entry = strings.TrimPrefix(entry, ".")
	entry = strings.TrimSuffix(entry, ".")
	entry = strings.ToLower(entry)
	if entry == "" || strings.Contains(entry, "/") || strings.Contains(entry, ":") {
		return ""
	}
	return entry
}

// Match returns true if host matches any blacklisted domain suffix or keyword.
func (f *DomainFilter) Match(host string) bool {
	if f == nil {
		return false
	}
	host = strings.ToLower(host)
	if i := strings.Index(host, ":"); i >= 0 {
		host = host[:i]
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return false
	}
	labels := strings.Split(host, ".")

	// Suffix-trie path.
	if f.root != nil {
		n := f.root
		for i := len(labels) - 1; i >= 0; i-- {
			child, ok := n.children[labels[i]]
			if !ok {
				break
			}
			if child.end {
				return true
			}
			n = child
		}
	}

	// Keyword path: any keyword appears as a substring of any label.
	for _, label := range labels {
		for _, kw := range f.keywords {
			if strings.Contains(label, kw) {
				return true
			}
		}
	}
	return false
}

// Size returns the number of non-empty entries in the filter.
func (f *DomainFilter) Size() int {
	if f == nil {
		return 0
	}
	return f.size + len(f.keywords)
}

// FilterByDomain drops results whose host matches any blacklisted domain suffix or keyword.
// Empty filter = no-op. Invalid URLs pass through unchanged.
func FilterByDomain(results []SearxngResult, filter *DomainFilter) []SearxngResult {
	if filter == nil || filter.Size() == 0 || len(results) == 0 {
		return results
	}
	out := make([]SearxngResult, 0, len(results))
	for _, r := range results {
		u, err := url.Parse(r.URL)
		if err != nil || u.Host == "" {
			out = append(out, r)
			continue
		}
		if filter.Match(u.Hostname()) {
			continue
		}
		out = append(out, r)
	}
	return out
}
