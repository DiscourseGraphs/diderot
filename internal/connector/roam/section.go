package roam

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bluesky-social/diderot/internal/chunk"
)

// A page is indexed as sections: runs of sibling subtrees of its outline,
// each one event, so that a section is about one thing and has the author
// who wrote it. Where a run of siblings is cut is chosen by how much
// vocabulary the subtrees on either side of each gap share, measured
// within the page alone, so a page's sections change only when the page
// does.

const (
	// sectionMax is the most text, in characters, a section's embedded
	// text holds when its blocks allow: the chunker's threshold, so that a
	// section is one chunk.
	sectionMax = chunk.Threshold
	// prefixMax is the most characters of a section's context prefix.
	prefixMax = 300
	// sectionMin is the size under which a section costs a penalty, so
	// that small siblings join their neighbours.
	sectionMin = 250
	// smallPenalty is that penalty, in units of the gap cost.
	smallPenalty = 0.6
	// cutCost is what every cut costs beyond its gap's, so that between
	// two equal cuttings the one with fewer sections wins.
	cutCost = 0.02
	// gapQuantile places the gap cost's zero: gaps whose similarity is in
	// the lowest share of a sibling list's are worth cutting at.
	gapQuantile = 0.35
	// gapWindow is how many subtrees on each side of a gap are compared.
	gapWindow = 2
	// crumbMax is the most characters of an ancestor's first line a
	// breadcrumb shows.
	crumbMax = 120
	// authorShare is the least share of a section's text that names its
	// writer in the section's authors line.
	authorShare = 0.1
	// maxAuthors is the most authors the line names.
	maxAuthors = 3
)

// section is a run of a page's outline as one event's text.
type section struct {
	// Root is the uid of the section's first block, which with the page's
	// names its event.
	Root string
	// Body is what Ask reads: the breadcrumb, the blocks, and, when more
	// than one person wrote them, an authors line.
	Body string
	// Embed is what is chunked and embedded: the blocks, without the
	// labels of empty parts or the authors line.
	Embed string
	// Prefix is what the embedder puts before each of its chunks: the
	// page's title and the breadcrumb.
	Prefix string
	// Author wrote most of the section's text; nil when Roam does not say.
	Author *user
	// Latest is the latest creation or edit time of the section's blocks.
	Latest int64
	// Blocks are the uids of the blocks the section shows as its own, in
	// page order, so that a link to one finds its section.
	Blocks []string
	// Group is the uid of the outermost block above the section that is
	// not a heading, such as one meeting's date on a page of meetings, so
	// that expand can keep the sections under it together. Empty when
	// only headings, or nothing, are above it.
	Group string
}

// sections cuts a page's outline into sections, in page order. A page with
// no text has none.
func sections(title string, o outline) []section {
	if !hasText(o.Items) {
		return nil
	}
	var texts []string
	var collect func([]*item)
	collect = func(items []*item) {
		for _, it := range items {
			texts = append(texts, it.Text)
			collect(it.Children)
		}
	}
	collect(o.Items)
	s := sectioner{title: title, weights: newTermWeights(texts)}
	s.walk(nil, nil, o.Items, 0)
	if o.Truncated && len(s.out) > 0 {
		s.out[len(s.out)-1].Body += strings.TrimRight(truncatedMark, "\n")
	}
	return s.out
}

type sectioner struct {
	title   string
	weights termWeights
	out     []section
	// pending is Markdown of labels of empty parts that came before any
	// section, for the first one to open with, and pendingUIDs their uids.
	pending     string
	pendingUIDs []string
}

// crumb is an ancestor of a section's blocks, shown above them.
type crumb struct {
	it    *item
	depth int
}

// unit is a subtree that a sibling list is cut between: one block with
// text, and the labels of empty parts that follow it (or, at the start of
// the list, precede it).
type unit struct {
	items []*item
	main  *item
	size  int
}

// walk cuts items, siblings at depth, into sections. path is their
// ancestors shown as a breadcrumb; heads are ancestors not yet shown in any
// section, whose whole text opens the first section walk writes, and which
// later ones show in their breadcrumb.
func (s *sectioner) walk(path, heads []crumb, items []*item, depth int) {
	path = slices.Clone(path)
	budget := sectionMax
	emit := func(its []*item) {
		s.out = append(s.out, s.section(path, heads, its, depth))
		path, heads = append(path, heads...), nil
	}
	var run []unit
	flush := func() {
		for _, group := range s.cut(run, budget) {
			var its []*item
			for _, u := range group {
				its = append(its, u.items...)
			}
			emit(its)
		}
		run = nil
	}
	for _, u := range units(items, depth) {
		top := depth == 0 && u.main.Heading > 0
		if top {
			// A heading starts a section.
			flush()
		}
		if u.size <= budget || len(u.main.Children) == 0 {
			run = append(run, u)
			continue
		}
		flush()
		// Too big for one section: its children are cut, under it.
		i := slices.Index(u.items, u.main)
		s.addLabels(u.items[:i], depth)
		childDepth := depth + 1
		if top {
			childDepth = 0
		}
		s.walk(path, append(slices.Clone(heads), crumb{it: u.main, depth: depth}), u.main.Children, childDepth)
		path, heads = append(path, heads...), nil
		s.addLabels(u.items[i+1:], depth)
	}
	flush()
}

// addLabels adds labels of empty parts, at depth, to the end of the last
// section, or, before any, to what the first will open with.
func (s *sectioner) addLabels(labels []*item, depth int) {
	if len(labels) == 0 {
		return
	}
	var b strings.Builder
	markdown(&b, labels, depth, false)
	if len(s.out) == 0 {
		s.pending += b.String()
		s.pendingUIDs = blockUIDs(s.pendingUIDs, labels)
		return
	}
	last := &s.out[len(s.out)-1]
	last.Body = insertBeforeAuthors(last.Body, b.String())
	last.Blocks = blockUIDs(last.Blocks, labels)
}

// blockUIDs appends the uids of items and their children to into.
func blockUIDs(into []string, items []*item) []string {
	for _, it := range items {
		into = append(into, it.UID)
		into = blockUIDs(into, it.Children)
	}
	return into
}

// units groups siblings into units: each block with text starts one, and
// a label of an empty part joins the unit before it.
func units(items []*item, depth int) []unit {
	var out []unit
	var lead []*item
	for _, it := range items {
		if it.Empty {
			if len(out) > 0 {
				out[len(out)-1].items = append(out[len(out)-1].items, it)
			} else {
				lead = append(lead, it)
			}
			continue
		}
		out = append(out, unit{items: append(lead, it), main: it})
		lead = nil
	}
	if len(lead) > 0 {
		if len(out) == 0 {
			// Only labels: they stand as one unit, as a page's do.
			return []unit{{items: lead, main: lead[0], size: size(lead, depth)}}
		}
		out[len(out)-1].items = append(out[len(out)-1].items, lead...)
	}
	for i := range out {
		out[i].size = size(out[i].items, depth)
	}
	return out
}

// cut partitions a run of units into groups of at most budget characters,
// cutting where the vocabulary on either side of a gap differs most. It is
// exact: a dynamic program over the run's gaps.
func (s *sectioner) cut(run []unit, budget int) [][]unit {
	n := len(run)
	if n <= 1 {
		if n == 0 {
			return nil
		}
		return [][]unit{run}
	}
	gap := s.gapCosts(run)
	pre := make([]int, n+1)
	for i, u := range run {
		pre[i+1] = pre[i] + u.size
	}
	best := make([]float64, n+1)
	back := make([]int, n+1)
	for j := 1; j <= n; j++ {
		best[j] = math.Inf(1)
		for i := j - 1; i >= 0; i-- {
			size := pre[j] - pre[i]
			if size > budget && j-i > 1 {
				break
			}
			c := best[i]
			if i > 0 {
				c += gap[i]
			}
			if size < sectionMin {
				c += smallPenalty
			}
			if c < best[j] {
				best[j], back[j] = c, i
			}
		}
	}
	var groups [][]unit
	for j := n; j > 0; j = back[j] {
		groups = append(groups, run[back[j]:j])
	}
	slices.Reverse(groups)
	return groups
}

// gapCosts is, for each gap i (between units i-1 and i), what cutting
// there costs: the similarity of the windows on either side, less the
// run's gapQuantile similarity, plus cutCost.
func (s *sectioner) gapCosts(run []unit) []float64 {
	vecs := make([]termVector, len(run))
	for i, u := range run {
		var b strings.Builder
		for _, it := range u.items {
			subtreeText(&b, it)
		}
		vecs[i] = s.weights.vector(b.String())
	}
	sims := make([]float64, len(run))
	for g := 1; g < len(run); g++ {
		sims[g] = cosine(sum(vecs[max(0, g-gapWindow):g]), sum(vecs[g:min(len(run), g+gapWindow)]))
	}
	tau := quantile(slices.Clone(sims[1:]), gapQuantile)
	costs := make([]float64, len(run))
	for g := 1; g < len(run); g++ {
		costs[g] = sims[g] - tau + cutCost
	}
	return costs
}

// section writes one section: path's breadcrumb, the whole text of heads,
// and items, siblings at depth.
func (s *sectioner) section(path, heads []crumb, items []*item, depth int) section {
	crumbs := breadcrumb(path)
	var body, embed strings.Builder
	body.WriteString(s.pending)
	blocks := s.pendingUIDs
	s.pending, s.pendingUIDs = "", nil
	for _, h := range heads {
		writeItemLine(&body, h.it, h.depth, true)
		writeItemLine(&embed, h.it, h.depth, true)
	}
	markdown(&body, items, depth, false)
	markdown(&embed, items, depth, true)
	out := section{
		Body:   strings.TrimSpace(crumbs + body.String()),
		Embed:  strings.TrimSpace(embed.String()),
		Prefix: cutRunes(strings.TrimSpace("Roam page: "+s.title+"\n"+crumbs), prefixMax),
	}
	for _, c := range append(slices.Clone(path), heads...) {
		if c.depth > 0 || c.it.Heading == 0 {
			out.Group = c.it.UID
			break
		}
	}
	// What the section shows as its own: the heads without their children
	// (other sections hold those), and items.
	var written []*item
	for _, h := range heads {
		written = append(written, &item{UID: h.it.UID, Text: h.it.Text, Author: h.it.Author, Time: h.it.Time})
	}
	written = append(written, items...)
	out.Blocks = blockUIDs(blocks, written)
	for _, it := range written {
		if !it.Empty {
			out.Root = it.UID
			break
		}
	}
	if out.Root == "" {
		out.Root = written[0].UID
	}
	// Shares are counted by person: what agents wrote for someone is
	// theirs, and the agents are named after them.
	shares := map[string]int{}
	people := map[string]*user{}
	direct := map[string]bool{}
	agents := map[string][]string{}
	var total int
	var walk func([]*item)
	walk = func(items []*item) {
		for _, it := range items {
			out.Latest = max(out.Latest, it.Time)
			if !it.Empty && it.Author != nil {
				a := it.Author
				n := runes(it.Text)
				shares[a.UID] += n
				people[a.UID] = a
				total += n
				if a.Via == "" {
					direct[a.UID] = true
				} else if !slices.Contains(agents[a.UID], a.Via) {
					agents[a.UID] = append(agents[a.UID], a.Via)
				}
			}
			walk(it.Children)
		}
	}
	walk(written)
	named := func(uid string) string {
		name := displayName(people[uid])
		switch {
		case len(agents[uid]) == 0:
			return name
		case direct[uid]:
			return name + " (with " + strings.Join(agents[uid], ", ") + ")"
		default:
			return name + " (via " + strings.Join(agents[uid], ", ") + ")"
		}
	}
	ranked := slices.Collect(maps.Keys(shares))
	slices.SortFunc(ranked, func(a, b string) int {
		return cmp.Or(cmp.Compare(shares[b], shares[a]), cmp.Compare(a, b))
	})
	if len(ranked) > 0 {
		author := *people[ranked[0]]
		if len(agents[ranked[0]]) > 0 {
			author.DisplayName = named(ranked[0])
		}
		out.Author = &author
	}
	var names []string
	for _, uid := range ranked {
		if float64(shares[uid]) >= authorShare*float64(total) {
			names = append(names, named(uid))
		}
	}
	if len(names) > 1 {
		line := strings.Join(names[:min(len(names), maxAuthors)], ", ")
		if len(names) > maxAuthors {
			line += " and " + strconv.Itoa(len(names)-maxAuthors) + " others"
		}
		out.Body += "\n\n" + authorsPrefix + line
	}
	return out
}

// authorsPrefix starts a section's authors line.
const authorsPrefix = "Authors: "

// insertBeforeAuthors adds text to the end of a section's body, above its
// authors line if it has one.
func insertBeforeAuthors(body, text string) string {
	text = strings.TrimRight(text, "\n")
	if i := strings.LastIndex(body, "\n\n"+authorsPrefix); i >= 0 {
		return body[:i] + "\n" + text + body[i:]
	}
	return body + "\n" + text
}

// breadcrumb writes path as the lines above a section, each ancestor's
// first line cut to crumbMax characters.
func breadcrumb(path []crumb) string {
	var b strings.Builder
	for _, c := range path {
		writeItemLine(&b, &item{Text: cutRunes(firstLine(c.it.Text), crumbMax), Heading: c.it.Heading}, c.depth, false)
	}
	return b.String()
}

// writeItemLine writes one block without its children, as markdown would
// at depth; whole keeps every line of its text.
func writeItemLine(b *strings.Builder, it *item, depth int, whole bool) {
	text := it.Text
	if !whole {
		text = firstLine(text)
	}
	if depth <= 0 && it.Heading > 0 {
		writeHeading(b, text, it.Heading)
		return
	}
	writeBullet(b, text, max(depth, 0))
}

func subtreeText(b *strings.Builder, it *item) {
	b.WriteString(it.Text)
	b.WriteByte('\n')
	for _, c := range it.Children {
		subtreeText(b, c)
	}
}

// size is how many characters items take written as Markdown at depth.
func size(items []*item, depth int) int {
	var b strings.Builder
	markdown(&b, items, depth, false)
	return runes(b.String())
}

func displayName(u *user) string {
	switch {
	case u.DisplayName != "":
		return u.DisplayName
	case isEmail(u.Email):
		return u.Email
	case u.UID != "":
		return "roam:" + u.UID
	default:
		return "an unknown Roam user"
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func cutRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

func runes(s string) int { return utf8.RuneCountInString(s) }

func quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	slices.Sort(xs)
	pos := q * float64(len(xs)-1)
	lo := int(math.Floor(pos))
	hi := min(lo+1, len(xs)-1)
	return xs[lo] + (pos-float64(lo))*(xs[hi]-xs[lo])
}

// termWeights weighs a page's words by how many of its blocks use them,
// leaving out the words of a single block (they join no two) and those of
// more than half (they tell no part from another).
type termWeights map[string]float64

// termVector is a text's weighted terms, normalized.
type termVector map[string]float64

func newTermWeights(blocks []string) termWeights {
	df := map[string]int{}
	for _, text := range blocks {
		seen := map[string]bool{}
		for _, w := range words(text) {
			if !seen[w] {
				seen[w] = true
				df[w]++
			}
		}
	}
	n := float64(len(blocks))
	weights := termWeights{}
	for w, c := range df {
		if c > 1 && float64(c) < 0.5*n {
			weights[w] = math.Log(n / float64(c))
		}
	}
	return weights
}

func (tw termWeights) vector(text string) termVector {
	tf := map[string]int{}
	for _, w := range words(text) {
		if _, ok := tw[w]; ok {
			tf[w]++
		}
	}
	v := termVector{}
	var norm float64
	for w, c := range tf {
		x := (1 + math.Log(float64(c))) * tw[w]
		v[w] = x
		norm += x * x
	}
	if norm > 0 {
		norm = math.Sqrt(norm)
		for w := range v {
			v[w] /= norm
		}
	}
	return v
}

func sum(vs []termVector) termVector {
	out := termVector{}
	for _, v := range vs {
		for w, x := range v {
			out[w] += x
		}
	}
	return out
}

func cosine(a, b termVector) float64 {
	var dot, na, nb float64
	for w, x := range a {
		dot += x * b[w]
		na += x * x
	}
	for _, x := range b {
		nb += x * x
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

// words is text's words of two letters or more, lower-cased.
func words(text string) []string {
	fields := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '_'
	})
	return slices.DeleteFunc(fields, func(w string) bool { return utf8.RuneCountInString(w) < 2 })
}
