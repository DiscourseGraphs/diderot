package roam

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Every read is a Datalog query through the q endpoint. Values a query
// names (page and block uids) are written into it as EDN string literals,
// escaped by ednString, and bound with ground.

// pageListQuery is every page: its uid, title, its own creation and edit
// times (0 when it has none), and its daily-note id (0 for any other page).
const pageListQuery = `[:find ?uid ?title ?ct ?et ?log
 :where [?p :node/title ?title] [?p :block/uid ?uid]
        [(get-else $ ?p :create/time 0) ?ct] [(get-else $ ?p :edit/time 0) ?et]
        [(get-else $ ?p :log/id 0) ?log]]`

// blockEditQuery is, for every page with blocks, the latest edit time of
// any block on it.
const blockEditQuery = `[:find ?uid (max ?t)
 :where [?p :node/title] [?p :block/uid ?uid] [?b :block/page ?p] [?b :edit/time ?t]]`

// pageCountQuery counts the graph's pages.
const pageCountQuery = `[:find (count ?p) :where [?p :node/title]]`

// userSelector is what a pull reads of a user. A graph API token writes as
// a user of its own, whose uid is made from the token, with the token's
// description, whether it is an AI's, and who created it.
const userSelector = `[:user/uid :user/display-name :user/email
 :block/uid :token/description :token/ai :token/created-by-uid]`

// personSelector is what a pull reads of a person.
const personSelector = `[:user/uid :user/display-name :user/email]`

// pageSelector pulls a page or block and, recursively, its children.
const pageSelector = `[:block/uid :node/title :block/string :block/order :block/heading :log/id
 :create/time :edit/time {:create/user ` + userSelector + `} {:edit/user ` + userSelector + `}
 {:block/children ...}]`

// pageInfo is one page as the listing reads it.
type pageInfo struct {
	UID   string
	Title string
	// Latest is the latest creation or edit time, in Unix milliseconds,
	// of the page or any of its blocks.
	Latest int64
	// Daily is whether the page is a daily note.
	Daily bool
}

// user is a Roam user as a pull reads them, or, after resolveAgents, the
// person a token user writes for.
type user struct {
	UID         string `json:"user/uid"`
	DisplayName string `json:"user/display-name"`
	Email       string `json:"user/email"`
	// The token's, when the user is a graph API token: its entity's uid,
	// its description, whether it is an AI's, and its creator's uid.
	TokenEntity      string `json:"block/uid"`
	TokenDescription string `json:"token/description"`
	TokenAI          bool   `json:"token/ai"`
	TokenCreator     string `json:"token/created-by-uid"`
	// Via is the agent that wrote for the person: a token's description.
	Via string `json:"-"`
}

// tokenUIDPrefix starts the uid of a token's user, which holds part of
// the token: it is never stored or shown.
const tokenUIDPrefix = "roam-graph-"

// isToken is whether u is a graph API token's user.
func (u *user) isToken() bool {
	return strings.HasPrefix(u.UID, tokenUIDPrefix) || u.TokenCreator != "" || u.TokenDescription != ""
}

// agentName is how a token's user is named: its description.
func (u *user) agentName() string {
	if d := strings.TrimSpace(u.TokenDescription); d != "" {
		return d
	}
	return "a Roam API token"
}

// resolveAgents credits what graph API tokens wrote in pages to the people
// who created the tokens, naming each token as the agent that wrote it. A
// token whose creator is not on record is an agent of its own, named by
// its description and known by its entity's uid. No user left in pages
// has a token's uid.
func resolveAgents(ctx context.Context, c *Client, pages map[string]node) error {
	creators := map[string]bool{}
	for _, p := range pages {
		eachUser(&p, func(u **user) {
			if *u != nil && (*u).isToken() && (*u).TokenCreator != "" {
				creators[(*u).TokenCreator] = true
			}
		})
	}
	people := map[string]*user{}
	for batch := range slices.Chunk(slices.Sorted(maps.Keys(creators)), refBatch) {
		query := `[:find (pull ?u ` + personSelector + `)
 :where [(ground ` + ednStrings(batch) + `) [?uid ...]] [?u :user/uid ?uid]]`
		var rows [][]user
		if err := c.Query(ctx, query, &rows); err != nil {
			return fmt.Errorf("read token creators: %w", err)
		}
		for _, row := range rows {
			if len(row) == 1 && row[0].UID != "" && !row[0].isToken() {
				people[row[0].UID] = &row[0]
			}
		}
	}
	for uid, p := range pages {
		eachUser(&p, func(u **user) {
			if *u == nil || !(*u).isToken() {
				return
			}
			token := *u
			if person, ok := people[token.TokenCreator]; ok {
				*u = &user{UID: person.UID, DisplayName: person.DisplayName, Email: person.Email, Via: token.agentName()}
				return
			}
			agent := &user{DisplayName: token.agentName()}
			if token.TokenEntity != "" {
				agent.UID = "token:" + token.TokenEntity
			}
			*u = agent
		})
		pages[uid] = p
	}
	return nil
}

// eachUser calls f with each user field of n and of the blocks under it.
func eachUser(n *node, f func(**user)) {
	f(&n.CreateUser)
	f(&n.EditUser)
	for i := range n.Children {
		eachUser(&n.Children[i], f)
	}
}

// node is a page or a block as a pull reads it.
type node struct {
	UID     string `json:"block/uid"`
	Title   string `json:"node/title"`
	String  string `json:"block/string"`
	Order   int    `json:"block/order"`
	Heading int    `json:"block/heading"`
	// LogID is set on a daily note's page.
	LogID      int64  `json:"log/id"`
	CreateTime int64  `json:"create/time"`
	EditTime   int64  `json:"edit/time"`
	CreateUser *user  `json:"create/user"`
	EditUser   *user  `json:"edit/user"`
	Children   []node `json:"block/children"`
}

// author is who wrote n: its creator, or when Roam does not say, its
// last editor.
func (n node) author() *user {
	if n.CreateUser != nil {
		return n.CreateUser
	}
	return n.EditUser
}

// listPages reads every page of the graph, with the latest time anything
// on it changed. It is one complete read or an error.
func listPages(ctx context.Context, c *Client) ([]pageInfo, error) {
	var rows [][]json.RawMessage
	if err := c.Query(ctx, pageListQuery, &rows); err != nil {
		return nil, fmt.Errorf("list pages: %w", err)
	}
	var edits [][]json.RawMessage
	if err := c.Query(ctx, blockEditQuery, &edits); err != nil {
		return nil, fmt.Errorf("list block edits: %w", err)
	}
	latest := make(map[string]int64, len(edits))
	for _, row := range edits {
		var uid string
		var t int64
		if err := decodeRow(row, &uid, &t); err != nil {
			return nil, fmt.Errorf("list block edits: %w", err)
		}
		latest[uid] = t
	}
	pages := make([]pageInfo, 0, len(rows))
	for _, row := range rows {
		var p pageInfo
		var created, edited, logID int64
		if err := decodeRow(row, &p.UID, &p.Title, &created, &edited, &logID); err != nil {
			return nil, fmt.Errorf("list pages: %w", err)
		}
		p.Latest = max(created, edited, latest[p.UID])
		p.Daily = logID != 0
		pages = append(pages, p)
	}
	return pages, nil
}

// countPages counts the graph's pages.
func countPages(ctx context.Context, c *Client) (int64, error) {
	var rows [][]int64
	if err := c.Query(ctx, pageCountQuery, &rows); err != nil {
		return 0, err
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		// count over no pages finds no row.
		return 0, nil
	}
	return rows[0][0], nil
}

// pullPages reads the pages with uids, each with its whole block tree. A
// page deleted since it was listed is missing from the result.
func pullPages(ctx context.Context, c *Client, uids []string) (map[string]node, error) {
	query := `[:find (pull ?p ` + pageSelector + `)
 :where [(ground ` + ednStrings(uids) + `) [?uid ...]] [?p :block/uid ?uid] [?p :node/title]]`
	var rows [][]node
	if err := c.Query(ctx, query, &rows); err != nil {
		return nil, fmt.Errorf("pull pages: %w", err)
	}
	pages := make(map[string]node, len(rows))
	for _, row := range rows {
		if len(row) == 1 && row[0].UID != "" {
			pages[row[0].UID] = row[0]
		}
	}
	return pages, nil
}

// blockStrings reads the text of the blocks with uids, for block
// references; a page's uid gives its title. A uid that names nothing is
// missing from the result.
func blockStrings(ctx context.Context, c *Client, uids []string) (map[string]string, error) {
	query := `[:find ?uid ?s
 :where [(ground ` + ednStrings(uids) + `) [?uid ...]] [?b :block/uid ?uid]
        (or [?b :block/string ?s] [?b :node/title ?s])]`
	var rows [][]string
	if err := c.Query(ctx, query, &rows); err != nil {
		return nil, fmt.Errorf("read referenced blocks: %w", err)
	}
	texts := make(map[string]string, len(rows))
	for _, row := range rows {
		if len(row) == 2 {
			texts[row[0]] = row[1]
		}
	}
	return texts, nil
}

// decodeRow decodes one result row into dsts, one value each.
func decodeRow(row []json.RawMessage, dsts ...any) error {
	if len(row) != len(dsts) {
		return fmt.Errorf("a row has %d values, not %d", len(row), len(dsts))
	}
	for i, raw := range row {
		if err := json.Unmarshal(raw, dsts[i]); err != nil {
			return fmt.Errorf("value %d of a row: %w", i, err)
		}
	}
	return nil
}

// ednStrings is uids as an EDN vector of string literals.
func ednStrings(uids []string) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, uid := range uids {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(ednString(uid))
	}
	b.WriteByte(']')
	return b.String()
}

// ednString is s as an EDN string literal.
func ednString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
