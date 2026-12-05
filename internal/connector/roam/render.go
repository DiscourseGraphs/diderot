package roam

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// maxBodyBytes is the most of a page's text its sections keep; the rest is
// cut and marked.
const maxBodyBytes = 1 << 20

// truncatedMark ends the last section of a page cut at maxBodyBytes.
const truncatedMark = "\n\n[The rest of this page is not indexed: it is over 1 MiB.]\n"

var (
	// embedRef is a block embed, {{embed: ((uid))}} or
	// {{[[embed]]: ((uid))}}, and its variants (embed-path,
	// embed-children).
	embedRef = regexp.MustCompile(`\{\{\s*(?:\[\[)?embed(?:-[a-z]+)?(?:\]\])?\s*:\s*\(\(([\w-]+)\)\)\s*\}\}`)
	// blockRef is a block reference, ((uid)).
	blockRef = regexp.MustCompile(`\(\(([\w-]+)\)\)`)
	// anyRef is an embed or, where there is none, a block reference, so
	// that one pass replaces an embed whole before the reference inside
	// it.
	anyRef = regexp.MustCompile(embedRef.String() + `|` + blockRef.String())
	// todoMarker and doneMarker are Roam's checkboxes.
	todoMarker = regexp.MustCompile(`\{\{\s*(?:\[\[)?TODO(?:\]\])?\s*\}\}\s*`)
	doneMarker = regexp.MustCompile(`\{\{\s*(?:\[\[)?DONE(?:\]\])?\s*\}\}\s*`)
	// queryBlock is a query builder block, {{query block}}, optionally
	// named ({{query block:name}}): its children are the query's settings,
	// not text.
	queryBlock = regexp.MustCompile(`\{\{\s*(?:\[\[)?query block(?:\]\])?(?::[^}]*)?\s*\}\}`)
	// styleTag is a tag that only styles its block, such as #.properties.
	styleTag = regexp.MustCompile(`(?:^|\s)#\.[\w-]+`)
	// emptyAttribute is an attribute with no value, Key::.
	emptyAttribute = regexp.MustCompile(`^[^\n:]+::\s*$`)
)

// refUIDs adds the uids that the blocks under n reference or embed to into.
func refUIDs(n node, into map[string]bool) {
	stringRefUIDs(n.String, into)
	for _, child := range n.Children {
		refUIDs(child, into)
	}
}

// stringRefUIDs adds the uids that s references or embeds to into.
func stringRefUIDs(s string, into map[string]bool) {
	for _, m := range blockRef.FindAllStringSubmatch(s, -1) {
		into[m[1]] = true
	}
}

// outline is a page's blocks as its sections are cut from: the blocks with
// text, each nested under its parent, in Roam's order.
type outline struct {
	Items []*item
	// Latest is the latest creation or edit time, in Unix milliseconds, of
	// the page or a block on it.
	Latest int64
	// Truncated is whether blocks past maxBodyBytes of text were left out.
	Truncated bool
}

// item is a block with text.
type item struct {
	UID string
	// Text is the block's text, trimmed, with references resolved; it may
	// span lines.
	Text string
	// Heading is the block's heading level, which only a top-level block
	// shows.
	Heading int
	// Author is who wrote the block, nil when Roam does not say.
	Author *user
	// Time is the block's latest creation or edit time.
	Time int64
	// Empty is whether the block heads an empty part: a heading with no
	// children, or a block whose children have no text, such as a label
	// left for notes not written yet.
	Empty    bool
	Children []*item
}

// render reads a page's blocks into an outline. A block reference or embed
// is replaced by the referenced block's text, from refs; one refs does not
// have stays as written. Page links ([[Page]], #tag) and attributes
// (Key:: value) stay as written: they are already text. What is not text
// is left out: a query block's settings, style tags (#.properties), and
// attributes with no value. A block left with no text holds its children's
// place.
func render(page node, refs map[string]string) outline {
	r := renderer{refs: refs, out: outline{Latest: max(page.CreateTime, page.EditTime)}}
	r.out.Items = r.blocks(page.Children)
	return r.out
}

type renderer struct {
	refs  map[string]string
	out   outline
	bytes int
}

func (r *renderer) blocks(blocks []node) []*item {
	sorted := slices.Clone(blocks)
	slices.SortStableFunc(sorted, func(a, b node) int { return a.Order - b.Order })
	var out []*item
	for _, n := range sorted {
		out = append(out, r.block(n)...)
	}
	return out
}

// block is n as items: one, none, or, for a block with no text, its
// children's.
func (r *renderer) block(n node) []*item {
	r.out.Latest = max(r.out.Latest, n.CreateTime, n.EditTime)
	if r.bytes >= maxBodyBytes {
		// Past the cap, only the times still count.
		r.out.Truncated = true
		for _, child := range n.Children {
			r.block(child)
		}
		return nil
	}
	text, children := n.String, n.Children
	if queryBlock.MatchString(text) {
		text, children = queryBlock.ReplaceAllString(text, ""), nil
	}
	text = strings.TrimSpace(r.text(styleTag.ReplaceAllString(text, "")))
	if room := maxBodyBytes - r.bytes; len(text) > room {
		// One block over the cap: its start is kept.
		for room > 0 && !utf8.RuneStart(text[room]) {
			room--
		}
		text, r.out.Truncated = text[:room], true
		r.bytes = maxBodyBytes - len(text)
	}
	r.bytes += len(text)
	items := r.blocks(children)
	switch {
	case text == "":
		return items
	case len(items) == 0 && emptyAttribute.MatchString(text):
		r.bytes -= len(text)
		return nil
	}
	return []*item{{
		UID: n.UID, Text: text, Heading: n.Heading, Author: n.author(),
		Time:     max(n.CreateTime, n.EditTime),
		Empty:    len(items) == 0 && (n.Heading > 0 || len(n.Children) > 0),
		Children: items,
	}}
}

// refDepth is how many levels of references and embeds are followed: a
// block that embeds a block that is itself an embed or holds a reference
// shows the text at the end of the chain.
const refDepth = 3

// text is a block's string with its references and embeds replaced by
// what they point to, as many levels deep as refDepth, and then its
// checkboxes, its own and those of the text brought in, written as
// Markdown's.
func (r *renderer) text(s string) string {
	for range refDepth {
		next := anyRef.ReplaceAllStringFunc(s, func(m string) string {
			sub := anyRef.FindStringSubmatch(m)
			if text, ok := r.refs[sub[1]+sub[2]]; ok {
				return text
			}
			return m
		})
		if next == s {
			break
		}
		s = next
	}
	s = todoMarker.ReplaceAllString(s, "[ ] ")
	return doneMarker.ReplaceAllString(s, "[x] ")
}

// markdown writes items as Markdown, the outermost at depth: each block a
// list item, nested under its parent, except that a top-level heading
// block is a heading with its children listed under it. With skipEmpty,
// blocks that head an empty part are left out.
func markdown(b *strings.Builder, items []*item, depth int, skipEmpty bool) {
	for _, it := range items {
		if skipEmpty && it.Empty {
			continue
		}
		if depth == 0 && it.Heading > 0 {
			writeHeading(b, it.Text, it.Heading)
			markdown(b, it.Children, 0, skipEmpty)
			continue
		}
		writeBullet(b, it.Text, depth)
		markdown(b, it.Children, depth+1, skipEmpty)
	}
}

func writeHeading(b *strings.Builder, text string, level int) {
	if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n\n") {
		b.WriteByte('\n')
	}
	b.WriteString(strings.Repeat("#", min(level+1, 6)) + " " + strings.ReplaceAll(text, "\n", " ") + "\n\n")
}

func writeBullet(b *strings.Builder, text string, depth int) {
	indent := strings.Repeat("  ", depth)
	for i, line := range strings.Split(text, "\n") {
		if i == 0 {
			b.WriteString(indent + "- " + line + "\n")
		} else {
			b.WriteString(indent + "  " + line + "\n")
		}
	}
}

// hasText is whether any of items, or their children, is more than the
// label of an empty part.
func hasText(items []*item) bool {
	for _, it := range items {
		if !it.Empty || hasText(it.Children) {
			return true
		}
	}
	return false
}
