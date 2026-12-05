package roam

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

// body is an outline written whole, as its sections' bodies together show
// it.
func body(o outline) string {
	var b strings.Builder
	markdown(&b, o.Items, 0, false)
	return strings.TrimSpace(b.String())
}

func TestRenderNestsBlocksInOrder(t *testing.T) {
	page := node{UID: "p1", Title: "Plan", Children: []node{
		{UID: "b2", String: "second", Order: 1},
		{UID: "b1", String: "first", Order: 0, Children: []node{
			{UID: "b1b", String: "child two", Order: 1},
			{UID: "b1a", String: "child one\ncontinued", Order: 0, Children: []node{
				{UID: "b1a1", String: "grandchild", Order: 0},
			}},
		}},
	}}
	require.Equal(t, strings.Join([]string{
		"- first",
		"  - child one",
		"    continued",
		"    - grandchild",
		"  - child two",
		"- second",
	}, "\n"), body(render(page, nil)))
}

func TestRenderHeadingsAndCheckboxes(t *testing.T) {
	page := node{UID: "p1", Title: "Week", Children: []node{
		{UID: "h", String: "Goals", Heading: 1, Order: 0, Children: []node{
			{UID: "t", String: "{{[[TODO]]}} write the spec", Order: 0},
			{UID: "d", String: "{{DONE}} review", Order: 1},
		}},
		{UID: "h2", String: "Notes", Heading: 2, Order: 1, Children: []node{
			{UID: "n", String: "Status:: green", Order: 0},
		}},
	}}
	require.Equal(t, strings.Join([]string{
		"## Goals",
		"",
		"- [ ] write the spec",
		"- [x] review",
		"",
		"### Notes",
		"",
		"- Status:: green",
	}, "\n"), body(render(page, nil)))
}

func TestRenderResolvesReferencesAndEmbeds(t *testing.T) {
	refs := map[string]string{"abcdefghi": "the decision", "embedded1": "embedded text"}
	page := node{UID: "p1", Title: "Refs", Children: []node{
		{UID: "a", String: "see ((abcdefghi)) and [[Other Page]] #tag", Order: 0},
		{UID: "b", String: "{{[[embed]]: ((embedded1))}}", Order: 1},
		{UID: "c", String: "{{embed: ((embedded1))}}", Order: 2},
		{UID: "d", String: "gone ((missing99))", Order: 3},
	}}
	require.Equal(t, strings.Join([]string{
		"- see the decision and [[Other Page]] #tag",
		"- embedded text",
		"- embedded text",
		"- gone ((missing99))",
	}, "\n"), body(render(page, refs)))

	wanted := map[string]bool{}
	refUIDs(page, wanted)
	require.Equal(t, map[string]bool{"abcdefghi": true, "embedded1": true, "missing99": true}, wanted)
}

func TestRenderFollowsReferencesSeveralLevelsDeep(t *testing.T) {
	refs := map[string]string{
		"outer0001": "{{[[embed]]: ((inner0001))}}",
		"inner0001": "{{[[DONE]]}} schedule the review with ((person01))",
		"person01":  "[[Alice]]",
		"loop00001": "again ((loop00001))",
	}
	page := node{UID: "p1", Children: []node{
		{UID: "a", String: "{{[[embed-children]]: ((outer0001))}}", Order: 0},
		{UID: "b", String: "see ((loop00001))", Order: 1},
	}}
	require.Equal(t, strings.Join([]string{
		"- [x] schedule the review with [[Alice]]",
		"- see again again again ((loop00001))",
	}, "\n"), body(render(page, refs)), "a checkbox brought in by an embed is converted; a cycle stops")
}

func TestRenderPromotesTheChildrenOfAnEmptyBlock(t *testing.T) {
	page := node{UID: "p1", Children: []node{
		{UID: "e", String: "  ", Order: 0, Children: []node{{UID: "c", String: "kept", Order: 0}}},
		{UID: "e2", Order: 1},
	}}
	require.Equal(t, "- kept", body(render(page, nil)))
	require.Empty(t, render(node{UID: "empty"}, nil).Items)
}

func TestRenderLeavesOutWhatIsNotText(t *testing.T) {
	settings := []node{
		{UID: "q1", String: "results", Children: []node{{UID: "q2", String: "size", Children: []node{{UID: "q3", String: "5"}}}}},
		{UID: "q4", String: "scratch", Order: 1, Children: []node{{UID: "q5", String: "conditions"}}},
	}
	page := node{UID: "p1", Children: []node{
		{UID: "props", String: "**Properties** #.properties", Order: 0, Children: []node{
			{UID: "a1", String: "Linear:: ", Order: 0},
			{UID: "a2", String: "Status:: [[Considering]]", Order: 1},
			{UID: "a3", String: "Lead::", Order: 2, Children: []node{{UID: "a3c", String: "[[Alice]]"}}},
		}},
		{UID: "qb", String: "{{query block}}", Order: 1, Children: settings},
		{UID: "qn", String: "{{query block:active milestones}} #.log", Order: 2, Children: settings},
		{UID: "qt", String: "Open todos {{[[query block]]}}", Order: 3, Children: settings},
	}}
	require.Equal(t, strings.Join([]string{
		"- **Properties**",
		"  - Status:: [[Considering]]",
		"  - Lead::",
		"    - [[Alice]]",
		"- Open todos",
	}, "\n"), body(render(page, nil)))
}

func TestRenderMarksTheLabelsOfEmptyParts(t *testing.T) {
	page := node{UID: "p1", Children: []node{
		{UID: "h", String: "Goals", Heading: 1, Order: 0},
		{UID: "r", String: "Resources", Order: 1, Children: []node{{UID: "r1", String: " "}}},
		{UID: "t", String: "Todos", Order: 2, Children: []node{{UID: "tq", String: "{{query block}}", Children: []node{{UID: "x", String: "results"}}}}},
		{UID: "n", String: "a note", Order: 3},
		{UID: "p", String: "a parent", Order: 4, Children: []node{{UID: "pc", String: "a child"}}},
	}}
	empty := map[string]bool{}
	for _, it := range render(page, nil).Items {
		empty[it.UID] = it.Empty
	}
	require.Equal(t, map[string]bool{"h": true, "r": true, "t": true, "n": false, "p": false}, empty)
}

func TestRenderFindsTheLatestTimeAndEachBlocksAuthor(t *testing.T) {
	alice := &user{UID: "u-alice", DisplayName: "Alice"}
	bob := &user{UID: "u-bob", DisplayName: "Bob"}
	page := node{UID: "p1", CreateTime: 100, EditTime: 200, Children: []node{
		{UID: "a", String: "a", CreateTime: 150, EditTime: 300, CreateUser: alice, EditUser: bob, Children: []node{
			{UID: "b", String: "b", EditTime: 500, EditUser: bob},
		}},
		{UID: "c", String: "c", CreateTime: 600, Order: 1},
	}}
	got := render(page, nil)
	require.Equal(t, int64(600), got.Latest)
	require.Equal(t, alice, got.Items[0].Author, "the creator, not the last editor")
	require.Equal(t, bob, got.Items[0].Children[0].Author, "the last editor when Roam names no creator")
	require.Nil(t, got.Items[1].Author)
}

func TestRenderCutsAnOversizedPage(t *testing.T) {
	line := strings.Repeat("é", 1000)
	var blocks []node
	for i := range 1200 {
		blocks = append(blocks, node{UID: "b", String: line, Order: i, EditTime: int64(i)})
	}
	got := render(node{UID: "p", Children: blocks}, nil)
	require.True(t, got.Truncated)
	require.Less(t, len(got.Items), 1200)
	require.LessOrEqual(t, len(body(got)), maxBodyBytes+len(blocks[0].String)+len("- \n")*len(got.Items))
	require.Equal(t, int64(1199), got.Latest, "blocks past the cap still count")
}

func TestRenderCutsABlockOverTheCap(t *testing.T) {
	huge := strings.Repeat("é", maxBodyBytes)
	got := render(node{UID: "p", Children: []node{
		{UID: "a", String: "first", Order: 0},
		{UID: "b", String: huge, Order: 1},
		{UID: "c", String: "after", Order: 2, CreateTime: 9},
	}}, nil)
	require.True(t, got.Truncated)
	require.Len(t, got.Items, 2, "blocks past the cap are left out")
	kept := len(got.Items[0].Text) + len(got.Items[1].Text)
	require.LessOrEqual(t, kept, maxBodyBytes)
	require.Greater(t, kept, maxBodyBytes-utf8.UTFMax, "the cut stops at the cap, at a character's edge")
	require.True(t, utf8.ValidString(got.Items[1].Text))
	require.Equal(t, int64(9), got.Latest)
}

func TestEDNString(t *testing.T) {
	require.Equal(t, `"plain"`, ednString("plain"))
	require.Equal(t, `"a\"b\\c\nd"`, ednString("a\"b\\c\nd"))
	require.Equal(t, `["x" "y\""]`, ednStrings([]string{"x", `y"`}))
}
