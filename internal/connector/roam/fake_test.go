package roam

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// fakeRoam answers the queries the source sends, over a synthetic graph,
// in Roam's JSON rendering: keyword keys keep their leading colon.
type fakeRoam struct {
	t      *testing.T
	server *httptest.Server

	mu    sync.Mutex
	pages []node
	// fail, when set, answers a query containing its key with its status.
	fail map[string]int
	// queries counts the queries received, by kind.
	queries map[string]int
	// tokens is the Authorization headers received.
	tokens []string
	// pulled is the uids each pull asked for.
	pulled [][]string
	// people are the users a query for users finds.
	people []*user
}

const fakeToken = "roam-graph-token-test"

func newFakeRoam(t *testing.T, pages ...node) *fakeRoam {
	t.Helper()
	f := &fakeRoam{t: t, pages: pages, fail: map[string]int{}, queries: map[string]int{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeRoam) connector() Connector {
	return Connector{BaseURL: f.server.URL, Rate: 1000}
}

func (f *fakeRoam) client(t *testing.T) *Client {
	t.Helper()
	c, err := NewClient(Config{Graph: "notes", Token: fakeToken, BaseURL: f.server.URL, Rate: 1000, Burst: 1000, MaxRetries: 1})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// lastPull is the uids the latest pull asked for.
func (f *fakeRoam) lastPull() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pulled) == 0 {
		return nil
	}
	return f.pulled[len(f.pulled)-1]
}

func (f *fakeRoam) setPages(pages ...node) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pages = pages
}

func (f *fakeRoam) setPeople(people ...*user) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.people = people
}

func (f *fakeRoam) failOn(kind string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if status == 0 {
		delete(f.fail, kind)
		return
	}
	f.fail[kind] = status
}

func (f *fakeRoam) count(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queries[kind]
}

var ednLiteral = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`)

func (f *fakeRoam) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, r.Header.Get("Authorization"))
	if r.Method != http.MethodPost || r.URL.Path != "/api/graph/notes/q" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+fakeToken || r.Header.Get("X-Authorization") != "Bearer "+fakeToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var req struct {
		Query string `json:"query"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var kind string
	var result any
	switch {
	case req.Query == pageCountQuery:
		kind, result = "count", [][]int{{len(f.pages)}}
		if len(f.pages) == 0 {
			result = [][]int{}
		}
	case req.Query == pageListQuery:
		kind = "list"
		rows := [][]any{}
		for _, p := range f.pages {
			rows = append(rows, []any{p.UID, p.Title, p.CreateTime, p.EditTime, p.LogID})
		}
		result = rows
	case req.Query == blockEditQuery:
		kind = "edits"
		rows := [][]any{}
		for _, p := range f.pages {
			var latest int64
			var walk func([]node)
			walk = func(ns []node) {
				for _, n := range ns {
					latest = max(latest, n.EditTime)
					walk(n.Children)
				}
			}
			walk(p.Children)
			if latest > 0 {
				rows = append(rows, []any{p.UID, latest})
			}
		}
		result = rows
	case strings.Contains(req.Query, "(pull ?p"):
		kind = "pull"
		rows := [][]any{}
		f.pulled = append(f.pulled, literals(req.Query))
		for _, uid := range literals(req.Query) {
			for _, p := range f.pages {
				if p.UID == uid {
					rows = append(rows, []any{wire(p)})
				}
			}
		}
		result = rows
	case strings.Contains(req.Query, "(pull ?u"):
		kind = "users"
		rows := [][]any{}
		for _, uid := range literals(req.Query) {
			for _, u := range f.people {
				if u.UID == uid {
					rows = append(rows, []any{wireUser(u)})
				}
			}
		}
		result = rows
	case strings.Contains(req.Query, ":find ?uid ?s"):
		kind = "refs"
		rows := [][]string{}
		for _, uid := range literals(req.Query) {
			if text, ok := f.text(uid); ok {
				rows = append(rows, []string{uid, text})
			}
		}
		result = rows
	default:
		f.t.Errorf("fake Roam: unexpected query %s", req.Query)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.queries[kind]++
	if status := f.fail[kind]; status != 0 {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"result": result})
}

// literals is the string literals of a query's ground vector.
func literals(query string) []string {
	var out []string
	for _, m := range ednLiteral.FindAllStringSubmatch(query, -1) {
		out = append(out, strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(m[1]))
	}
	return out
}

// text is the string of the block, or the title of the page, with uid.
func (f *fakeRoam) text(uid string) (string, bool) {
	var found string
	var ok bool
	var walk func([]node)
	walk = func(ns []node) {
		for _, n := range ns {
			if n.UID == uid {
				found, ok = n.String, true
				if n.Title != "" {
					found = n.Title
				}
			}
			walk(n.Children)
		}
	}
	walk(f.pages)
	return found, ok
}

// wire is n as Roam renders a pull of it.
func wire(n node) map[string]any {
	m := map[string]any{":block/uid": n.UID}
	if n.Title != "" {
		m[":node/title"] = n.Title
	}
	if n.String != "" {
		m[":block/string"] = n.String
	}
	m[":block/order"] = n.Order
	if n.Heading != 0 {
		m[":block/heading"] = n.Heading
	}
	if n.CreateTime != 0 {
		m[":create/time"] = n.CreateTime
	}
	if n.EditTime != 0 {
		m[":edit/time"] = n.EditTime
	}
	if n.LogID != 0 {
		m[":log/id"] = n.LogID
	}
	if u := n.CreateUser; u != nil {
		m[":create/user"] = wireUser(u)
	}
	if u := n.EditUser; u != nil {
		m[":edit/user"] = wireUser(u)
	}
	if len(n.Children) > 0 {
		var children []any
		for _, c := range n.Children {
			children = append(children, wire(c))
		}
		m[":block/children"] = children
	}
	return m
}

func wireUser(u *user) map[string]any {
	m := map[string]any{":user/uid": u.UID}
	if u.DisplayName != "" {
		m[":user/display-name"] = u.DisplayName
	}
	if u.Email != "" {
		m[":user/email"] = u.Email
	}
	if u.TokenEntity != "" {
		m[":block/uid"] = u.TokenEntity
	}
	if u.TokenDescription != "" {
		m[":token/description"] = u.TokenDescription
	}
	if u.TokenAI {
		m[":token/ai"] = true
	}
	if u.TokenCreator != "" {
		m[":token/created-by-uid"] = u.TokenCreator
	}
	return m
}
