package extract

import (
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// prepareDOM rewrites a parsed page before trafilatura sees it, using
// structural evidence only (element names, classes, ARIA roles). Text
// patterns are never matched: once the page is serialized to markdown the
// provenance is gone, and "[4]" in prose is indistinguishable from arr[4].
//
//   - Citation references (<sup class="reference">, role="doc-noteref",
//     <a href="#cite_note-...">, <a href="#cite_ref-...">) are removed, so a
//     sentence reads as on the rendered page.
//   - Key/value tables (an infobox, or a table whose every row is a
//     th[scope=row] plus one td) become one <p>Key: Value</p> per row.
//     Trafilatura otherwise flattens their cells into one separator-less run
//     ("DeveloperLinux Foundation"). Any other table is left untouched.
func prepareDOM(doc *html.Node) {
	removeCitationRefs(doc)
	rewriteKeyValueTables(doc)
}

func removeCitationRefs(doc *html.Node) {
	var doomed []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			if target := citationRef(c); target != nil {
				doomed = append(doomed, target)
				continue
			}
			walk(c)
		}
	}
	walk(doc)
	for _, n := range doomed {
		if n.Parent == nil {
			continue
		}
		p := n.Parent // RemoveChild clears n.Parent, so keep the shell root
		p.RemoveChild(n)
		// Wikipedia reference-list backlinks wrap the anchor in <b>/<i>/<sup>
		// shells; drop each one the removal left with no children.
		removeEmptyShells(p)
	}
}

// removeEmptyShells removes ancestor <sup>, <i> or <b> elements left with no
// content, stopping at the first ancestor that still has content; no other
// element is ever removed.
func removeEmptyShells(n *html.Node) {
	for n != nil && n.Parent != nil {
		switch n.DataAtom {
		case atom.Sup, atom.I, atom.B:
		default:
			return
		}
		if !shellEmpty(n) {
			return
		}
		p := n.Parent // RemoveChild clears n.Parent, so step up before detaching
		p.RemoveChild(n)
		n = p
	}
}

// shellEmpty reports whether n has no children or only whitespace-only text
// children.
func shellEmpty(n *html.Node) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.TextNode || strings.TrimSpace(c.Data) != "" {
			return false
		}
	}
	return true
}

// citationRef returns the node to remove when el is a citation reference,
// else nil. A cite anchor takes its wrapping <sup> along when the anchor is
// all the <sup> holds.
func citationRef(el *html.Node) *html.Node {
	switch {
	case el.DataAtom == atom.Sup && hasClass(el, "reference"),
		attr(el, "role") == "doc-noteref":
		return el
	case el.DataAtom == atom.A:
		h := attr(el, "href")
		if strings.HasPrefix(h, "#cite_note-") || strings.HasPrefix(h, "#cite_ref-") {
			if p := el.Parent; p != nil && p.DataAtom == atom.Sup && nodeText(p) == nodeText(el) {
				return p
			}
			return el
		}
	}
	return nil
}

func rewriteKeyValueTables(doc *html.Node) {
	var tables []*html.Node
	var find func(*html.Node)
	find = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type != html.ElementNode {
				continue
			}
			if c.DataAtom == atom.Table {
				tables = append(tables, c)
			}
			find(c)
		}
	}
	find(doc)

	for _, t := range tables {
		if t.Parent == nil {
			continue // inside a table already rewritten
		}
		lines, ok := keyValueLines(t)
		if !ok {
			continue
		}
		div := &html.Node{Type: html.ElementNode, DataAtom: atom.Div, Data: "div"}
		for _, l := range lines {
			p := &html.Node{Type: html.ElementNode, DataAtom: atom.P, Data: "p"}
			p.AppendChild(&html.Node{Type: html.TextNode, Data: l})
			div.AppendChild(p)
		}
		t.Parent.InsertBefore(div, t)
		t.Parent.RemoveChild(t)
	}
}

// keyValueLines returns the "Key: Value" lines of table t, or ok=false when
// t lacks positive key/value evidence or has any row of another shape.
// Evidence is the infobox class, or - for an ordinary table - every row
// being th[scope=row] + td with no <caption>/<thead> (those carry a column
// heading or units the "Key: Value" form would drop).
func keyValueLines(t *html.Node) (lines []string, ok bool) {
	if containsTable(t) {
		return nil, false // nested table: the cell text is not a plain value
	}
	infobox := hasClass(t, "infobox") || hasClass(t, "infobox_v2")
	caption := tableCaption(t)
	if !infobox && (caption != "" || hasChild(t, atom.Caption) || hasChild(t, atom.Thead)) {
		return nil, false
	}

	if caption != "" {
		lines = append(lines, caption)
	}
	pairs := 0
	for _, tr := range tableRows(t) {
		line, isPair, rowOK := keyValueRow(rowCells(tr), infobox)
		if !rowOK {
			return nil, false
		}
		if isPair {
			pairs++
		}
		if line != "" {
			lines = append(lines, line)
		}
	}
	if pairs < 2 {
		return nil, false
	}
	return lines, true
}

// kvRowWidth is the width of a key/value row: a key cell plus a value cell.
const kvRowWidth = 2

// keyValueRow renders one row: a th+td pair (evidence: infobox table or
// th[scope=row]) or, in an infobox, a lone full-width cell (title, logo,
// section header). ok=false for any other shape.
func keyValueRow(cells []*html.Node, infobox bool) (line string, isPair, ok bool) {
	switch {
	case len(cells) == 2 && cells[0].DataAtom == atom.Th && cells[1].DataAtom == atom.Td &&
		(infobox || attr(cells[0], "scope") == "row"):
		k, v := cellText(cells[0]), cellText(cells[1])
		switch {
		case k != "" && v != "":
			return k + ": " + v, true, true
		case v != "":
			return v, true, true
		}
		return k, true, true
	case infobox && len(cells) == 1 && intAttr(cells[0], "colspan") >= kvRowWidth:
		// Only a cell spanning the whole row is a title or section header;
		// a one-column cell in a two-column row is data of unknown meaning.
		return cellText(cells[0]), false, true
	}
	return "", false, false
}

// tableRows returns the <tr> of t itself (through thead/tbody/tfoot).
func tableRows(t *html.Node) []*html.Node {
	var rows []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			switch c.DataAtom {
			case atom.Tr:
				if !isHidden(c) {
					rows = append(rows, c)
				}
			case atom.Thead, atom.Tbody, atom.Tfoot:
				walk(c)
			}
		}
	}
	walk(t)
	return rows
}

func rowCells(tr *html.Node) []*html.Node {
	var cells []*html.Node
	for c := tr.FirstChild; c != nil; c = c.NextSibling {
		if (c.DataAtom == atom.Th || c.DataAtom == atom.Td) && !isHidden(c) {
			cells = append(cells, c)
		}
	}
	return cells
}

func containsTable(t *html.Node) bool {
	for c := t.FirstChild; c != nil; c = c.NextSibling {
		if c.DataAtom == atom.Table || containsTable(c) {
			return true
		}
	}
	return false
}

// cellText is a cell's visible text on one line: <br> and list items become
// ", ", whitespace (including NBSP) collapses, script/style are skipped.
func cellText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			switch {
			case c.Type == html.TextNode:
				b.WriteString(c.Data)
			case c.DataAtom == atom.Script || c.DataAtom == atom.Style, isHidden(c):
			case c.DataAtom == atom.Br || c.DataAtom == atom.Li:
				b.WriteString(", ")
				walk(c)
			default:
				walk(c)
			}
		}
	}
	walk(n)
	s := strings.Join(strings.Fields(b.String()), " ")
	return strings.Trim(strings.ReplaceAll(s, " ,", ","), ", ")
}

// tableCaption returns the text of t's own <caption>, if any.
func tableCaption(t *html.Node) string {
	for c := t.FirstChild; c != nil; c = c.NextSibling {
		if c.DataAtom == atom.Caption {
			return cellText(c)
		}
	}
	return ""
}

func hasChild(n *html.Node, a atom.Atom) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.DataAtom == a {
			return true
		}
	}
	return false
}

func intAttr(n *html.Node, key string) int {
	v, _ := strconv.Atoi(strings.TrimSpace(attr(n, key)))
	return v
}

// hiddenStyleRe matches an inline style that hides an element.
var hiddenStyleRe = regexp.MustCompile(`(?i)(?:display\s*:\s*none|visibility\s*:\s*hidden)`)

// isHidden reports whether el is hidden from readers by structural signal:
// the hidden attribute, aria-hidden="true", class noprint, or an inline
// display:none / visibility:hidden. The same signals trafilatura's pruner
// acts on - it runs after this pre-pass, which would otherwise turn hidden
// subtrees into plain paragraph text it can no longer recognise.
func isHidden(el *html.Node) bool {
	if el.Type != html.ElementNode {
		return false
	}
	for _, a := range el.Attr {
		if a.Key == "hidden" {
			return true
		}
	}
	return attr(el, "aria-hidden") == "true" || hasClass(el, "noprint") ||
		hiddenStyleRe.MatchString(attr(el, "style"))
}

func nodeText(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.TextNode {
				b.WriteString(c.Data)
			}
			walk(c)
		}
	}
	walk(n)
	return strings.TrimSpace(b.String())
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasClass(n *html.Node, class string) bool {
	for _, c := range strings.Fields(attr(n, "class")) {
		if c == class {
			return true
		}
	}
	return false
}
