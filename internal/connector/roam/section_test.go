package roam

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// sectionsOf cuts a page made of blocks into sections.
func sectionsOf(title string, blocks ...node) []section {
	for i := range blocks {
		blocks[i].Order = i
	}
	return sections(title, render(node{UID: "page", Title: title, Children: blocks}, nil))
}

// filler is n characters of words found in no other block.
func filler(tag string, n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "%s%dq ", tag, i)
	}
	return strings.TrimSpace(b.String())
}

func TestASmallPageIsOneSection(t *testing.T) {
	got := sectionsOf("Spec",
		node{UID: "a", String: "the decision", CreateUser: alice, EditTime: 20},
		node{UID: "b", String: "the reason", CreateUser: alice, CreateTime: 30},
	)
	require.Equal(t, []section{{
		Root:   "a",
		Body:   "- the decision\n- the reason",
		Embed:  "- the decision\n- the reason",
		Prefix: "Roam page: Spec",
		Author: alice, Latest: 30,
		Blocks: []string{"a", "b"},
	}}, got)
	require.Nil(t, sectionsOf("Empty"))
	require.Nil(t, sectionsOf("Labels", node{UID: "h", String: "Goals", Heading: 1}), "a page of labels has no text")
}

func TestASectionNamesItsAuthorsWhenSeveralWroteIt(t *testing.T) {
	carol := &user{UID: "u-carol", DisplayName: "Carol"}
	dave := &user{UID: "u-dave", Email: "dave@example.com"}
	erin := &user{UID: "u-erin"}
	got := sectionsOf("Shared",
		node{UID: "a", String: strings.Repeat("a", 400), CreateUser: alice},
		node{UID: "b", String: strings.Repeat("b", 300), CreateUser: bob},
		node{UID: "c", String: strings.Repeat("c", 20), CreateUser: carol},
	)
	require.Len(t, got, 1)
	require.Equal(t, alice, got[0].Author, "most of the text")
	require.True(t, strings.HasSuffix(got[0].Body, "\n\nAuthors: Alice, Bob"), "under a tenth is not named: %q", got[0].Body)
	require.NotContains(t, got[0].Embed, "Authors:")

	got = sectionsOf("Many",
		node{UID: "a", String: strings.Repeat("a", 200), CreateUser: alice},
		node{UID: "b", String: strings.Repeat("b", 190), CreateUser: bob},
		node{UID: "c", String: strings.Repeat("c", 180), CreateUser: carol},
		node{UID: "d", String: strings.Repeat("d", 170), CreateUser: dave},
		node{UID: "e", String: strings.Repeat("e", 160), CreateUser: erin},
	)
	require.Len(t, got, 1)
	require.True(t, strings.HasSuffix(got[0].Body, "\n\nAuthors: Alice, Bob, Carol and 2 others"), got[0].Body)

	got = sectionsOf("Alone", node{UID: "a", String: "mine", CreateUser: alice})
	require.NotContains(t, got[0].Body, "Authors:")
}

func TestAPersonsAgentsAreNamedAfterThem(t *testing.T) {
	viaBot := &user{UID: alice.UID, DisplayName: alice.DisplayName, Email: alice.Email, Via: "cybrarian-bot"}
	got := sectionsOf("Mixed",
		node{UID: "a", String: strings.Repeat("a", 300), CreateUser: viaBot},
		node{UID: "b", String: strings.Repeat("b", 200), CreateUser: alice},
		node{UID: "c", String: strings.Repeat("c", 200), CreateUser: bob},
	)
	require.Len(t, got, 1)
	require.Equal(t, "Alice (with cybrarian-bot)", got[0].Author.DisplayName, "what the agent wrote is hers")
	require.Equal(t, alice.Email, got[0].Author.Email)
	require.True(t, strings.HasSuffix(got[0].Body, "\n\nAuthors: Alice (with cybrarian-bot), Bob"), got[0].Body)

	got = sectionsOf("Bot", node{UID: "a", String: "extracted", CreateUser: viaBot})
	require.Equal(t, "Alice (via cybrarian-bot)", got[0].Author.DisplayName)
}

func TestHeadingsStartSections(t *testing.T) {
	got := sectionsOf("Week",
		node{UID: "h1", String: "Goals", Heading: 1, Children: []node{{UID: "g", String: "ship"}}},
		node{UID: "h2", String: "Notes", Heading: 1, Children: []node{{UID: "n", String: "slow week"}}},
	)
	require.Len(t, got, 2)
	require.Equal(t, "h1", got[0].Root)
	require.Equal(t, "## Goals\n\n- ship", got[0].Body)
	require.Equal(t, "h2", got[1].Root)
	require.Equal(t, "## Notes\n\n- slow week", got[1].Embed)
	require.Equal(t, "Roam page: Week", got[1].Prefix)
}

func TestLabelsOfEmptyPartsStayInTheBodyNotTheEmbedding(t *testing.T) {
	got := sectionsOf("Issue",
		node{UID: "r", String: "Resources", Children: []node{{UID: "r1", String: " "}}},
		node{UID: "a", String: "the plan"},
		node{UID: "t", String: "Todos", Children: []node{{UID: "tq", String: "{{query block}}"}}},
	)
	require.Len(t, got, 1)
	require.Equal(t, "a", got[0].Root, "a label does not name a section")
	require.Equal(t, "- Resources\n- the plan\n- Todos", got[0].Body)
	require.Equal(t, "- the plan", got[0].Embed)
	require.Equal(t, []string{"r", "a", "t"}, got[0].Blocks, "labels are the section's blocks too")
}

func TestALongParentIsCutUnderItsBreadcrumb(t *testing.T) {
	var children []node
	for i := range 12 {
		children = append(children, node{UID: fmt.Sprintf("c%02d", i), String: filler(fmt.Sprintf("w%d", i), 200), Order: i})
	}
	got := sectionsOf("Long",
		node{UID: "intro", String: "an introduction"},
		node{UID: "p", String: "the parent\nwith a second line", Children: children},
		node{UID: "after", String: "Later", Children: []node{{UID: "x", String: " "}}},
	)
	require.Greater(t, len(got), 2)
	require.Equal(t, "intro", got[0].Root)
	require.Equal(t, "- an introduction", got[0].Body)

	require.Equal(t, "p", got[1].Root, "the parent opens the first section of its children")
	require.True(t, strings.HasPrefix(got[1].Body, "- the parent\n  with a second line\n  - w0"), got[1].Body)
	for _, sec := range got[2:] {
		require.True(t, strings.HasPrefix(sec.Body, "- the parent\n  - w"), "the breadcrumb is the parent's first line: %q", sec.Body)
		require.Equal(t, "Roam page: Long\n- the parent", sec.Prefix)
		require.True(t, strings.HasPrefix(sec.Embed, "- w"), sec.Embed)
	}
	require.True(t, strings.HasSuffix(got[len(got)-1].Body, "\n- Later"), "a label after joins the last section")

	var seen []string
	for _, sec := range got {
		require.LessOrEqual(t, runes(sec.Embed), sectionMax)
		for _, line := range strings.Split(sec.Body, "\n") {
			if f := strings.Fields(line); len(f) > 1 && strings.HasPrefix(f[1], "w") {
				seen = append(seen, f[1])
			}
		}
	}
	var want []string
	for i := range 12 {
		want = append(want, fmt.Sprintf("w%d0q", i))
	}
	require.Equal(t, want, seen, "each child once, in order")

	var blocks []string
	for _, sec := range got {
		blocks = append(blocks, sec.Blocks...)
	}
	wantBlocks := []string{"intro", "p"}
	for i := range 12 {
		wantBlocks = append(wantBlocks, fmt.Sprintf("c%02d", i))
	}
	require.Equal(t, append(wantBlocks, "after"), blocks, "each block in one section: the parent in the first under it, not the breadcrumbs")
}

func TestSiblingsAreCutWhereTheirVocabularyChanges(t *testing.T) {
	// Each block shares a word with the next on its topic, as notes on one
	// subject do, and none with the other topic's.
	topics := map[string][]string{
		"a": {"sourdough", "starter", "hydration", "levain", "crumb", "proofing", "banneton"},
		"b": {"kubernetes", "ingress", "controller", "helm", "sidecar", "namespace", "operator"},
	}
	var blocks []node
	for _, topic := range []string{"a", "b"} {
		for i := range 6 {
			words := topics[topic]
			blocks = append(blocks, node{UID: fmt.Sprintf("%s%d", topic, i),
				String: words[i] + " " + words[i+1] + " " + filler(fmt.Sprintf("%s%d", topic, i), 180)})
		}
	}
	got := sectionsOf("Mixed", blocks...)
	require.Len(t, got, 2)
	require.Equal(t, "a0", got[0].Root)
	require.Equal(t, "b0", got[1].Root, "the cut falls between the topics")
}

func TestATruncatedPageSaysSoInItsLastSection(t *testing.T) {
	o := render(node{UID: "p", Children: []node{{UID: "a", String: "kept"}}}, nil)
	o.Truncated = true
	got := sections("Big", o)
	require.True(t, strings.HasSuffix(got[len(got)-1].Body, strings.TrimSpace(truncatedMark)))
	require.NotContains(t, got[len(got)-1].Embed, "not indexed")
}
