package roam

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/bluesky-social/diderot/internal/events"
	"github.com/bluesky-social/diderot/internal/source"
	"github.com/bluesky-social/diderot/internal/testdb"
)

// writes counts the events a sink inserts or changes.
type writes struct{ n atomic.Int64 }

func (w *writes) Wrote() { w.n.Add(1) }

func testDeps(t *testing.T) (source.Deps, *writes) {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), testdb.URL(t, "roam"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), `DELETE FROM source_state WHERE source = $1`, ConnectorName)
	require.NoError(t, err)
	// The package's tests share one database: start each from no events,
	// tombstoned through the sink as a source's own deletes are.
	sink := events.NewDBSink(pool, prometheus.NewRegistry())
	ids, err := sink.ExternalIDs(t.Context(), ConnectorName)
	require.NoError(t, err)
	for _, id := range ids {
		_, err := sink.Delete(t.Context(), ConnectorName, id)
		require.NoError(t, err)
	}
	counted := &writes{}
	return source.Deps{
		Pool: pool, Sink: events.NewDBSink(pool, prometheus.NewRegistry()).Observed(counted),
		Logger: slog.New(slog.DiscardHandler),
	}.For(ConnectorName), counted
}

type indexedEvent struct {
	Title, URL, Body, Embed, Scope string
	Actor, ActorCanonical, ActorID string
	OccurredAt                     time.Time
	Deleted                        bool
}

func indexed(t *testing.T, deps source.Deps) map[string]indexedEvent {
	t.Helper()
	rows, err := deps.Pool.Query(t.Context(), `SELECT external_id, COALESCE(title, ''), COALESCE(url, ''), body, COALESCE(embedding_text, ''), scope,
		COALESCE(actor, ''), actor_canonical, COALESCE(actor_id, ''), occurred_at, deleted FROM events WHERE source = 'roam'`)
	require.NoError(t, err)
	defer rows.Close()
	got := map[string]indexedEvent{}
	for rows.Next() {
		var id string
		var e indexedEvent
		require.NoError(t, rows.Scan(&id, &e.Title, &e.URL, &e.Body, &e.Embed, &e.Scope, &e.Actor, &e.ActorCanonical, &e.ActorID, &e.OccurredAt, &e.Deleted))
		e.OccurredAt = e.OccurredAt.UTC()
		got[id] = e
	}
	require.NoError(t, rows.Err())
	return got
}

func live(t *testing.T, deps source.Deps) map[string]indexedEvent {
	t.Helper()
	out := map[string]indexedEvent{}
	for id, e := range indexed(t, deps) {
		if !e.Deleted {
			out[id] = e
		}
	}
	return out
}

var (
	t0    = time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	alice = &user{UID: "u-alice", DisplayName: "Alice", Email: "alice@example.com"}
	bob   = &user{UID: "u-bob", DisplayName: "Bob"}
)

func ms(d time.Duration) int64 { return t0.Add(d).UnixMilli() }

func spec() node {
	return node{UID: "spec00001", Title: "Spec", CreateTime: ms(0), EditTime: ms(0), Children: []node{
		{UID: "spec-b1", String: "decision: ship ((ref000001))", Order: 0, EditTime: ms(time.Hour), EditUser: alice},
	}}
}

func daily() node {
	return node{UID: "11-20-2026", Title: "November 20th, 2026", CreateTime: ms(0), Children: []node{
		{UID: "ref000001", String: "the vector-only design", Order: 0, EditTime: ms(2 * time.Hour), EditUser: bob},
	}}
}

// emptyPage is a page that is only its title.
func emptyPage() node {
	return node{UID: "empty0001", Title: "[[CLM]] - Titles carry claims", CreateTime: ms(0), CreateUser: alice}
}

// emptyDaily is a daily note with nothing written in it.
func emptyDaily() node {
	return node{UID: "11-21-2026", Title: "November 21st, 2026", CreateTime: ms(0), LogID: ms(24 * time.Hour)}
}

// clock is a settable now.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func TestSyncWritesEveryPage(t *testing.T) {
	deps, counted := testDeps(t)
	f := newFakeRoam(t, spec(), daily(), emptyPage(), emptyDaily())
	clk := &clock{t: t0.Add(3 * time.Hour)}
	require.NoError(t, syncOnce(t.Context(), deps, f.client(t), "notes", clk.now))

	got := live(t, deps)
	require.Len(t, got, 3, "the empty daily note has no event")
	require.Equal(t, indexedEvent{
		Title: "Spec", URL: "https://roamresearch.com/#/app/notes/page/spec00001",
		Body: "- decision: ship the vector-only design", Embed: "- decision: ship the vector-only design",
		Scope: events.ScopeInternal, Actor: "Alice", ActorCanonical: "alice@example.com", ActorID: "u-alice",
		OccurredAt: t0.Add(time.Hour),
	}, got["spec00001/spec-b1"])
	require.Equal(t, "roam:u-bob", got["11-20-2026/ref000001"].ActorCanonical)
	require.Equal(t, indexedEvent{
		Title: "[[CLM]] - Titles carry claims", URL: "https://roamresearch.com/#/app/notes/page/empty0001",
		Body: "[[CLM]] - Titles carry claims", Scope: events.ScopeInternal,
		Actor: "Alice", ActorCanonical: "alice@example.com", ActorID: "u-alice", OccurredAt: t0,
	}, got["empty0001"], "a page that is only its title is one event, by its creator")
	prefixes := map[string]string{}
	rows, err := deps.Pool.Query(t.Context(), `SELECT e.external_id, COALESCE(c.context_prefix, '') FROM event_chunks c
		JOIN events e ON e.id = c.event_id WHERE e.source = 'roam' AND NOT e.deleted`)
	require.NoError(t, err)
	for rows.Next() {
		var id, prefix string
		require.NoError(t, rows.Scan(&id, &prefix))
		prefixes[id] = prefix
	}
	require.NoError(t, rows.Err())
	require.Equal(t, map[string]string{
		"spec00001/spec-b1":    "Roam page: Spec",
		"11-20-2026/ref000001": "Roam page: November 20th, 2026",
		"empty0001":            "",
	}, prefixes, "each chunk is embedded under its page's title")
	require.Equal(t, int64(3), counted.n.Load())

	var state syncState
	_, err = deps.State.Get(t.Context(), syncStateKey, &state)
	require.NoError(t, err)
	state.LastFull, state.At = state.LastFull.UTC(), state.At.UTC()
	require.Equal(t, syncState{Graph: "notes", Format: format, Watermark: ms(2*time.Hour) - watermarkOverlap, LastFull: clk.t, At: clk.t,
		Pages: 4, Indexed: 3, Skipped: 1}, state)

	status, err := Connector{}.Status(t.Context(), deps)
	require.NoError(t, err)
	require.Empty(t, status.Waiting)

	// The empty daily note, unchanged, is not read again.
	clk.t = clk.t.Add(10 * time.Minute)
	require.NoError(t, syncOnce(t.Context(), deps, f.client(t), "notes", clk.now))
	require.NotContains(t, f.lastPull(), "11-21-2026")
}

func TestSyncReplacesAPagesSectionsWhenItChanges(t *testing.T) {
	deps, _ := testDeps(t)
	// An event of the earlier format: the whole page as one event.
	_, err := deps.Sink.Upsert(t.Context(), events.Event{Source: ConnectorName, ExternalID: "spec00001", Scope: events.ScopeInternal,
		Title: "Spec", Body: "- decision: ship", OccurredAt: t0})
	require.NoError(t, err)
	require.NoError(t, deps.State.Set(t.Context(), syncStateKey, syncState{Graph: "notes", Watermark: ms(2 * time.Hour), LastFull: t0}))

	f := newFakeRoam(t, spec())
	clk := &clock{t: t0.Add(3 * time.Hour)}
	c := f.client(t)
	require.NoError(t, syncOnce(t.Context(), deps, c, "notes", clk.now))
	require.Equal(t, []string{"spec00001/spec-b1"}, keys(live(t, deps)), "a sync in a new format reads every page and replaces its events")
	require.True(t, indexed(t, deps)["spec00001"].Deleted)

	// A block added above the first moves the section's start.
	edited := spec()
	edited.Children = append([]node{{UID: "spec-b0", String: "context first", Order: -1, EditTime: ms(4 * time.Hour), EditUser: bob}}, edited.Children...)
	f.setPages(edited)
	clk.t = clk.t.Add(2 * time.Hour)
	require.NoError(t, syncOnce(t.Context(), deps, c, "notes", clk.now))
	require.Equal(t, []string{"spec00001/spec-b0"}, keys(live(t, deps)))
	require.True(t, indexed(t, deps)["spec00001/spec-b1"].Deleted)

	// A page emptied of text is its title.
	emptied := spec()
	emptied.Children = []node{{UID: "spec-b1", String: " ", EditTime: ms(6 * time.Hour)}}
	f.setPages(emptied)
	clk.t = clk.t.Add(2 * time.Hour)
	require.NoError(t, syncOnce(t.Context(), deps, c, "notes", clk.now))
	require.Equal(t, []string{"spec00001"}, keys(live(t, deps)))
	require.Equal(t, "Spec", live(t, deps)["spec00001"].Body)
}

func TestSyncReadsOnlyChangedPagesUntilTheDailyFullSync(t *testing.T) {
	deps, counted := testDeps(t)
	old := node{UID: "old000001", Title: "Old", CreateTime: ms(-48 * time.Hour), Children: []node{
		{UID: "old-b1", String: "old text", EditTime: ms(-48 * time.Hour), EditUser: bob},
	}}
	f := newFakeRoam(t, spec(), old)
	clk := &clock{t: t0.Add(3 * time.Hour)}
	c := f.client(t)
	require.NoError(t, syncOnce(t.Context(), deps, c, "notes", clk.now))
	require.Equal(t, 1, f.count("pull"))

	require.ElementsMatch(t, []string{"spec00001", "old000001"}, f.lastPull())

	// Nothing changed: only the page edited within the overlap of the
	// latest edit is read again, and costs no write.
	clk.t = clk.t.Add(10 * time.Minute)
	require.NoError(t, syncOnce(t.Context(), deps, c, "notes", clk.now))
	require.Equal(t, 2, f.count("pull"))
	require.Equal(t, []string{"spec00001"}, f.lastPull())
	require.Equal(t, int64(2), counted.n.Load())

	// An edit to one page reads that page.
	edited := spec()
	edited.Children[0].String = "decision: wait"
	edited.Children[0].EditTime = ms(4 * time.Hour)
	f.setPages(edited, old)
	clk.t = clk.t.Add(time.Hour)
	require.NoError(t, syncOnce(t.Context(), deps, c, "notes", clk.now))
	require.Equal(t, []string{"spec00001"}, f.lastPull())
	require.Equal(t, "- decision: wait", live(t, deps)["spec00001/spec-b1"].Body)
	require.Equal(t, int64(3), counted.n.Load())

	// A day after the last full sync, every page is read again; the
	// unchanged ones cost no write.
	clk.t = t0.Add(27 * time.Hour)
	require.NoError(t, syncOnce(t.Context(), deps, c, "notes", clk.now))
	require.ElementsMatch(t, []string{"spec00001", "old000001"}, f.lastPull())
	require.Equal(t, int64(3), counted.n.Load())
}

func TestSyncRemovesPagesOnlyAfterAComplete(t *testing.T) {
	deps, _ := testDeps(t)
	f := newFakeRoam(t, spec(), daily())
	clk := &clock{t: t0.Add(3 * time.Hour)}
	c := f.client(t)
	require.NoError(t, syncOnce(t.Context(), deps, c, "notes", clk.now))
	require.Len(t, live(t, deps), 2)

	// A failed listing deletes nothing and says why on the page.
	f.setPages(spec())
	f.failOn("edits", http.StatusInternalServerError)
	require.Error(t, syncOnce(t.Context(), deps, c, "notes", clk.now))
	require.Len(t, live(t, deps), 2)
	status, err := Connector{}.Status(t.Context(), deps)
	require.NoError(t, err)
	require.Equal(t, "The last sync failed: Roam answered HTTP 500.", status.Waiting)

	// A failed pull deletes nothing and keeps the cursor.
	f.failOn("edits", 0)
	f.failOn("pull", http.StatusInternalServerError)
	clk.t = t0.Add(30 * time.Hour)
	require.Error(t, syncOnce(t.Context(), deps, c, "notes", clk.now))
	require.Len(t, live(t, deps), 2)
	var state syncState
	_, err = deps.State.Get(t.Context(), syncStateKey, &state)
	require.NoError(t, err)
	require.Equal(t, t0.Add(3*time.Hour), state.LastFull.UTC())

	// An empty listing is more likely an outage than a wiped graph.
	f.failOn("pull", 0)
	f.setPages()
	require.ErrorIs(t, syncOnce(t.Context(), deps, c, "notes", clk.now), errNoPages)
	require.Len(t, live(t, deps), 2)

	// A complete sync removes the page that is gone.
	f.setPages(spec())
	require.NoError(t, syncOnce(t.Context(), deps, c, "notes", clk.now))
	require.Equal(t, []string{"spec00001/spec-b1"}, keys(live(t, deps)))
	require.True(t, indexed(t, deps)["11-20-2026/ref000001"].Deleted)
}

func TestSyncCreditsWhatATokenWroteToItsCreator(t *testing.T) {
	deps, _ := testDeps(t)
	bot := &user{UID: tokenUIDPrefix + "local-token-SECRETPART0abc", TokenEntity: "tok000001",
		TokenDescription: "cybrarian-bot", TokenAI: true, TokenCreator: "u-alice"}
	orphan := &user{UID: tokenUIDPrefix + "token-SECRETPART1def", TokenEntity: "tok000002", TokenDescription: "importer"}
	page := node{UID: "notes0001", Title: "Notes", CreateTime: ms(0), Children: []node{
		{UID: "h1", String: "By the bot", Heading: 1, Order: 0, Children: []node{
			{UID: "n1", String: "an extracted claim", CreateUser: bot, EditUser: bot},
		}},
		{UID: "h2", String: "By the importer", Heading: 1, Order: 1, Children: []node{
			{UID: "n2", String: "an imported note", CreateUser: orphan},
		}},
	}}
	titled := node{UID: "claim0001", Title: "[[CLM]] - Agents write too", CreateTime: ms(0), CreateUser: bot}
	f := newFakeRoam(t, page, titled)
	f.setPeople(alice)
	require.NoError(t, syncOnce(t.Context(), deps, f.client(t), "notes", (&clock{t: t0}).now))

	got := live(t, deps)
	require.Equal(t, "Alice (via cybrarian-bot)", got["notes0001/h1"].Actor)
	require.Equal(t, "alice@example.com", got["notes0001/h1"].ActorCanonical)
	require.Equal(t, "u-alice", got["notes0001/h1"].ActorID)
	require.Equal(t, "Alice (via cybrarian-bot)", got["claim0001"].Actor)
	require.Equal(t, "importer", got["notes0001/h2"].Actor, "a token with no creator on record is its own agent")
	require.Equal(t, "roam:token:tok000002", got["notes0001/h2"].ActorCanonical)
	require.Equal(t, "token:tok000002", got["notes0001/h2"].ActorID)

	var leaked int
	require.NoError(t, deps.Pool.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE source = 'roam'
		AND (events::text LIKE '%SECRETPART%')`).Scan(&leaked))
	require.Zero(t, leaked, "no event keeps a token's uid")
}

func TestSyncOfAnotherGraphStartsOver(t *testing.T) {
	deps, _ := testDeps(t)
	f := newFakeRoam(t, spec())
	clk := &clock{t: t0.Add(3 * time.Hour)}
	require.NoError(t, syncOnce(t.Context(), deps, f.client(t), "notes", clk.now))
	require.NoError(t, deps.State.Set(t.Context(), syncStateKey, syncState{Graph: "elsewhere", Watermark: ms(100 * time.Hour), LastFull: clk.t}))
	before := f.count("pull")
	require.NoError(t, syncOnce(t.Context(), deps, f.client(t), "notes", clk.now))
	require.Equal(t, before+1, f.count("pull"), "the other graph's cursor was not used")
}

func TestRunSyncsUntilCancelledAndExpands(t *testing.T) {
	deps, _ := testDeps(t)
	f := newFakeRoam(t, spec(), daily())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- f.connector().Run(ctx, deps, resolved("notes", fakeToken)) }()
	require.Eventually(t, func() bool { return len(live(t, deps)) == 2 }, 10*time.Second, 20*time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}

	expanded, err := Connector{}.Expand(t.Context(), deps, eventID(t, deps, "spec00001/spec-b1"), nil)
	require.NoError(t, err)
	require.Equal(t, "# Spec\n\n- decision: ship the vector-only design", expanded.Content)

	require.ErrorIs(t, Connector{}.Run(t.Context(), deps, resolved("", fakeToken)), errNoGraph)
}

func TestExpandShowsTheSectionInItsPage(t *testing.T) {
	deps, _ := testDeps(t)
	page := node{UID: "week00001", Title: "Week", CreateTime: ms(0), Children: []node{
		{UID: "h1", String: "Goals", Heading: 1, Order: 0, Children: []node{{UID: "g", String: "ship"}}},
		{UID: "h2", String: "Notes", Heading: 1, Order: 1, Children: []node{{UID: "n", String: "slow week"}}},
	}}
	f := newFakeRoam(t, page)
	require.NoError(t, syncOnce(t.Context(), deps, f.client(t), "notes", (&clock{t: t0}).now))
	require.ElementsMatch(t, []string{"week00001/h1", "week00001/h2"}, keys(live(t, deps)))

	expanded, err := Connector{}.Expand(t.Context(), deps, eventID(t, deps, "week00001/h2"), []string{events.ScopeInternal})
	require.NoError(t, err)
	require.Equal(t, "# Week\n\n## Goals\n\n- ship\n\n"+expandStart+"\n## Notes\n\n- slow week\n"+expandEnd, expanded.Content)
	require.False(t, expanded.Truncated)

	// Sections the caller's scopes may not read are not shown.
	expanded, err = Connector{}.Expand(t.Context(), deps, eventID(t, deps, "week00001/h2"), nil)
	require.NoError(t, err)
	require.Equal(t, "# Week\n\n## Notes\n\n- slow week", expanded.Content)
}

func TestExpandShowsALongPageAroundTheSection(t *testing.T) {
	deps, _ := testDeps(t)
	var blocks []node
	for i := range 30 {
		blocks = append(blocks, node{UID: fmt.Sprintf("h%02d", i), String: fmt.Sprintf("Meeting %d", i), Heading: 1, Order: i, Children: []node{
			{UID: fmt.Sprintf("n%02d", i), String: filler(fmt.Sprintf("m%d", i), 1000)},
		}})
	}
	f := newFakeRoam(t, node{UID: "sync00001", Title: "Sync", CreateTime: ms(0), Children: blocks})
	require.NoError(t, syncOnce(t.Context(), deps, f.client(t), "notes", (&clock{t: t0}).now))
	scopes := []string{events.ScopeInternal}

	expanded, err := Connector{}.Expand(t.Context(), deps, eventID(t, deps, "sync00001/h15"), scopes)
	require.NoError(t, err)
	require.True(t, expanded.Truncated)
	require.LessOrEqual(t, len(expanded.Content), expandMax+300)
	require.Contains(t, expanded.Content, expandStart+"\n## Meeting 15\n")
	var shown []int
	for i := range 30 {
		if strings.Contains(expanded.Content, fmt.Sprintf("## Meeting %d\n", i)) {
			shown = append(shown, i)
		}
	}
	first, last := shown[0], shown[len(shown)-1]
	require.Equal(t, last-first+1, len(shown), "a run of sections: %v", shown)
	require.InDelta(t, 15-first, last-15, 1, "centred on the section: %v", shown)
	require.True(t, strings.HasPrefix(expanded.Content, fmt.Sprintf("# Sync\n\n[%d sections of this page above not shown: expand event %d for the one before.]",
		first, eventID(t, deps, fmt.Sprintf("sync00001/h%02d", first-1)))), expanded.Content[:200])
	require.True(t, strings.HasSuffix(expanded.Content, fmt.Sprintf("[%d sections of this page below not shown: expand event %d for the next one.]",
		29-last, eventID(t, deps, fmt.Sprintf("sync00001/h%02d", last+1)))))

	// At the top of the page, the window runs down from it.
	expanded, err = Connector{}.Expand(t.Context(), deps, eventID(t, deps, "sync00001/h00"), scopes)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(expanded.Content, "# Sync\n\n"+expandStart+"\n## Meeting 0\n"))
	require.Contains(t, expanded.Content, "## Meeting 5\n")
}

func TestExpandKeepsAGroupOfSectionsWhole(t *testing.T) {
	deps, _ := testDeps(t)
	var days []node
	for d := range 10 {
		var notes []node
		for n := range 3 {
			notes = append(notes, node{UID: fmt.Sprintf("d%dn%d", d, n), String: filler(fmt.Sprintf("d%dn%d", d, n), 1200), Order: n})
		}
		days = append(days, node{UID: fmt.Sprintf("day%d", d), String: fmt.Sprintf("[[Day %d]]", d), Order: d, Children: notes})
	}
	f := newFakeRoam(t, node{UID: "sync00002", Title: "Sync", CreateTime: ms(0), Children: []node{
		{UID: "meta", String: "type:: sync", Order: 0},
		{UID: "meetings", String: "Meetings", Heading: 2, Order: 1, Children: days},
	}})
	require.NoError(t, syncOnce(t.Context(), deps, f.client(t), "notes", (&clock{t: t0}).now))
	scopes := []string{events.ScopeInternal}
	shownNotes := func(content string) map[int]int {
		shown := map[int]int{}
		for d := range 10 {
			for n := range 3 {
				if strings.Contains(content, fmt.Sprintf("d%dn%d0q", d, n)) {
					shown[d]++
				}
			}
		}
		return shown
	}

	expanded, err := Connector{}.Expand(t.Context(), deps, eventID(t, deps, "sync00002/d5n1"), scopes)
	require.NoError(t, err)
	require.True(t, expanded.Truncated)
	require.LessOrEqual(t, len(expanded.Content), expandMax+300)
	shown := shownNotes(expanded.Content)
	require.Equal(t, 3, shown[5], "the hit's whole day")
	for d, n := range shown {
		require.Equal(t, 3, n, "day %d is shown whole or not at all: %v", d, shown)
	}
	require.Greater(t, len(shown), 1, "neighbouring days fill the window")
	require.Equal(t, len(shown)-1, strings.Count(expanded.Content, "\n---\n"), "a rule between days")

	// The page's first section has no day: the window runs down from it,
	// whole days at a time.
	expanded, err = Connector{}.Expand(t.Context(), deps, eventID(t, deps, "sync00002/meta"), scopes)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(expanded.Content, "# Sync\n\n"+expandStart+"\n- type:: sync\n"+expandEnd), expanded.Content[:120])
	shown = shownNotes(expanded.Content)
	require.Equal(t, 3, shown[0])
	for d, n := range shown {
		require.Equal(t, 3, n, "day %d: %v", d, shown)
	}
}

func eventID(t *testing.T, deps source.Deps, externalID string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, deps.Pool.QueryRow(t.Context(), `SELECT id FROM events WHERE source = 'roam' AND external_id = $1`, externalID).Scan(&id))
	return id
}

func keys(m map[string]indexedEvent) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
