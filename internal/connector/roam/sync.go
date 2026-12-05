package roam

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/bluesky-social/diderot/internal/events"
	"github.com/bluesky-social/diderot/internal/source"
)

const (
	// fullSyncInterval is how often a sync reads every page, not only the
	// ones changed since the last: what an incremental sync can miss (a
	// referenced block's edit, a block deleted without an edit time on its
	// page, an edit made offline and synced later with its earlier time)
	// is caught within a day.
	fullSyncInterval = 24 * time.Hour
	// watermarkOverlap is how far before the last sync's latest edit time
	// the next one looks, for edits whose times arrive out of order.
	watermarkOverlap = int64(10 * time.Minute / time.Millisecond)
	// pullBatch is how many pages one pull reads.
	pullBatch = 25
	// refBatch is how many referenced blocks one query reads.
	refBatch = 200
	// appURL is where a page's link points.
	appURL = "https://roamresearch.com/#/app/"
)

// format is the version of how pages become events. A sync whose cursor
// was written under another reads every page again, so that no page keeps
// events of the old shape until the next daily full sync.
const format = 4

// syncStateKey is the source's state key for its sync cursor and how its
// last sync went, which its page shows on every replica.
const syncStateKey = "sync"

// syncState is the cursor and how the last sync that was not cancelled
// went.
type syncState struct {
	// Graph is the graph the cursor belongs to: another graph starts over.
	Graph string `json:"graph"`
	// Format is the format the last complete sync wrote events in.
	Format int `json:"format,omitempty"`
	// Watermark is the latest change time, in Unix milliseconds, that the
	// last complete sync read.
	Watermark int64 `json:"watermark"`
	// LastFull is when the last complete sync that read every page began.
	LastFull time.Time `json:"last_full"`
	At       time.Time `json:"at"`
	// Error is what the page says about the sync's failure, or "".
	Error string `json:"error,omitempty"`
	// Pages, Indexed and Skipped are the counts of the last complete sync:
	// the pages listed, the pages it read, and the empty daily notes it
	// left out.
	Pages   int64 `json:"pages"`
	Indexed int64 `json:"indexed"`
	Skipped int64 `json:"skipped"`
}

// counts are what a sync did.
type counts struct {
	pages, indexed, skipped int64
	changed, removed        int
}

// syncOnce runs one sync and records how it went, unless ctx ended first.
func syncOnce(ctx context.Context, deps source.Deps, c *Client, graph string, now func() time.Time) error {
	var state syncState
	if _, err := deps.State.Get(ctx, syncStateKey, &state); err != nil {
		return err
	}
	if state.Graph != graph {
		state = syncState{Graph: graph}
	}
	started := now().UTC()
	full := state.LastFull.IsZero() || started.Sub(state.LastFull) >= fullSyncInterval || state.Format != format
	done, watermark, err := syncPages(ctx, deps, c, graph, state.Watermark, full)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	state.At, state.Error = now().UTC(), ""
	if err != nil {
		state.Error = describe(err)
	} else {
		state.Watermark = watermark
		state.Pages, state.Indexed, state.Skipped = done.pages, done.indexed, done.skipped
		if full {
			state.LastFull, state.Format = started, format
		}
	}
	if setErr := deps.State.Set(ctx, syncStateKey, state); setErr != nil {
		return errors.Join(err, setErr)
	}
	if err != nil {
		return fmt.Errorf("roam sync: %w", err)
	}
	if done.changed > 0 || done.removed > 0 {
		deps.Logger.Info("roam sync changed the index", "full", full, "changed", done.changed, "removed", done.removed,
			"indexed", done.indexed, "skipped", done.skipped)
	}
	return nil
}

// syncPages lists the graph's pages and writes the events of each that
// changed after watermark, that has none yet (unless it is a daily note,
// which has none while it is empty), or, when full, every page. When it
// has read every page it meant to without an error, it deletes the events
// of pages the listing no longer has; an empty listing is errNoPages and
// deletes nothing. It returns the watermark for the next sync: the latest
// change time it listed, less the overlap.
func syncPages(ctx context.Context, deps source.Deps, c *Client, graph string, watermark int64, full bool) (counts, int64, error) {
	var done counts
	pages, err := listPages(ctx, c)
	if err != nil {
		return done, 0, err
	}
	if len(pages) == 0 {
		return done, 0, errNoPages
	}
	done.pages = int64(len(pages))
	indexed, err := deps.Sink.ExternalIDs(ctx, ConnectorName)
	if err != nil {
		return done, 0, err
	}
	byPage := map[string][]string{}
	for _, id := range indexed {
		byPage[pageOf(id)] = append(byPage[pageOf(id)], id)
	}
	listed := make(map[string]bool, len(pages))
	var todo []string
	next := watermark
	for _, p := range pages {
		listed[p.UID] = true
		next = max(next, p.Latest-watermarkOverlap)
		if full || (len(byPage[p.UID]) == 0 && !p.Daily) || p.Latest > watermark {
			todo = append(todo, p.UID)
		}
	}
	for batch := range slices.Chunk(todo, pullBatch) {
		if err := ctx.Err(); err != nil {
			return done, 0, err
		}
		if err := syncBatch(ctx, deps, c, graph, batch, byPage, &done); err != nil {
			return done, 0, err
		}
	}
	for _, id := range indexed {
		if listed[pageOf(id)] {
			continue
		}
		if _, err := deps.Sink.Delete(ctx, ConnectorName, id); err != nil {
			return done, 0, err
		}
		done.removed++
	}
	return done, next, nil
}

// syncBatch pulls a batch of pages, reads the blocks they reference, and
// writes each page's events, then deletes those of its earlier events it
// no longer has: the pull read the whole page. A page deleted since the
// listing is left for the next sync's listing to remove; an empty daily
// note is counted and has no events.
func syncBatch(ctx context.Context, deps source.Deps, c *Client, graph string, uids []string, byPage map[string][]string, done *counts) error {
	pages, err := pullPages(ctx, c, uids)
	if err != nil {
		return err
	}
	if err := resolveAgents(ctx, c, pages); err != nil {
		return err
	}
	wanted := map[string]bool{}
	for _, p := range pages {
		refUIDs(p, wanted)
	}
	// What the referenced blocks reference in turn is read too, as deep as
	// render follows references.
	refs := map[string]string{}
	for depth := 0; depth < refDepth && len(wanted) > 0; depth++ {
		found := map[string]bool{}
		for batch := range slices.Chunk(slices.Sorted(maps.Keys(wanted)), refBatch) {
			texts, err := blockStrings(ctx, c, batch)
			if err != nil {
				return err
			}
			for uid, text := range texts {
				refs[uid] = text
				stringRefUIDs(text, found)
			}
		}
		wanted = map[string]bool{}
		for uid := range found {
			if _, ok := refs[uid]; !ok {
				wanted[uid] = true
			}
		}
	}
	for _, uid := range uids {
		page, ok := pages[uid]
		if !ok {
			continue
		}
		evs := pageEvents(graph, page, render(page, refs))
		if len(evs) == 0 {
			done.skipped++
		}
		keep := map[string]bool{}
		for _, ev := range evs {
			written, err := deps.Sink.Upsert(ctx, ev)
			if err != nil {
				return fmt.Errorf("write page %s: %w", uid, err)
			}
			keep[ev.ExternalID] = true
			if !written.NoChange {
				done.changed++
			}
		}
		if len(evs) > 0 {
			done.indexed++
		}
		for _, id := range byPage[uid] {
			if keep[id] {
				continue
			}
			if _, err := deps.Sink.Delete(ctx, ConnectorName, id); err != nil {
				return fmt.Errorf("remove a section of page %s: %w", uid, err)
			}
			done.removed++
		}
	}
	return nil
}

// sectionRaw is what a section's event keeps of its place in its page.
type sectionRaw struct {
	// Order is the section's place among its page's.
	Order int `json:"order"`
	// Blocks are the uids of the section's blocks, so that a link to a
	// block, which Roam writes as a link to a page, finds its section.
	Blocks []string `json:"blocks,omitempty"`
	// Group is the block the section's group is under; see section.Group.
	Group string `json:"group,omitempty"`
}

// pageEvents is a page's events: one per section, named by the page's uid
// and the section's first block's, all with the page's uid as their
// thread so that a section expands to its page. A page with no text but a
// title is one event named by its uid, its title its text, by its
// creator; an empty daily note, whose title is a date, has none.
func pageEvents(graph string, page node, o outline) []events.Event {
	link := appURL + url.PathEscape(graph) + "/page/" + url.PathEscape(page.UID)
	var evs []events.Event
	for i, sec := range sections(page.Title, o) {
		if strings.TrimSpace(events.SanitizeText(sec.Body)) == "" {
			continue
		}
		raw, _ := json.Marshal(sectionRaw{Order: i, Blocks: sec.Blocks, Group: sec.Group})
		ev := events.Event{
			Source: ConnectorName, ExternalID: page.UID + "/" + sec.Root, ThreadID: page.UID,
			Scope: events.ScopeInternal, Title: page.Title, Body: sec.Body, EmbeddingText: sec.Embed, ContextPrefix: sec.Prefix,
			URL: link, Raw: raw, OccurredAt: time.UnixMilli(cmp.Or(sec.Latest, o.Latest)).UTC(),
		}
		setActor(&ev, sec.Author)
		evs = append(evs, ev)
	}
	if len(evs) > 0 || page.LogID != 0 || strings.TrimSpace(events.SanitizeText(page.Title)) == "" {
		return evs
	}
	raw, _ := json.Marshal(sectionRaw{})
	ev := events.Event{
		Source: ConnectorName, ExternalID: page.UID, ThreadID: page.UID, Scope: events.ScopeInternal,
		Title: page.Title, Body: page.Title, URL: link, Raw: raw,
		OccurredAt: time.UnixMilli(o.Latest).UTC(),
	}
	setActor(&ev, credited(page.author()))
	return []events.Event{ev}
}

// pageOf is the uid of the page an event of the source belongs to.
func pageOf(externalID string) string {
	page, _, _ := strings.Cut(externalID, "/")
	return page
}

// credited is u as an actor: a person an agent wrote for is shown as such,
// "Alice (via cybrarian-bot)".
func credited(u *user) *user {
	if u == nil || u.Via == "" {
		return u
	}
	c := *u
	c.DisplayName = displayName(u) + " (via " + u.Via + ")"
	return &c
}

// setActor makes u the event's actor: canonically their email when Roam
// has one, else their Roam uid.
func setActor(ev *events.Event, u *user) {
	if u == nil {
		return
	}
	ev.Actor, ev.ActorID = u.DisplayName, u.UID
	switch {
	case isEmail(u.Email):
		ev.ActorCanonical = u.Email
	case u.UID != "":
		ev.ActorCanonical = "roam:" + u.UID
	}
	if ev.Actor == "" {
		ev.Actor = ev.ActorCanonical
	}
}

// isEmail is whether s looks like an email address: an unprefixed local
// part and a dotted domain.
func isEmail(s string) bool {
	at := strings.IndexByte(s, '@')
	return at > 0 && !strings.Contains(s[:at], ":") && strings.Contains(s[at+1:], ".")
}
