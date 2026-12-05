package roam

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/bluesky-social/diderot/internal/events"
	"github.com/bluesky-social/diderot/internal/identity"
	"github.com/bluesky-social/diderot/internal/settings"
	"github.com/bluesky-social/diderot/internal/source"
	"github.com/bluesky-social/diderot/internal/worker"
)

// Info is Roam's facts as a source. A section's actor is whoever wrote
// most of it; a page that is only its title, whoever created it.
func (Connector) Info() source.Info {
	return source.Info{
		EventSource: ConnectorName, Title: "Roam Research", ResultNoun: "Roam",
		Summary: "Every page of a Roam Research graph, in sections.",
		ToolDescription: "sections of Roam Research pages, each a run of a page's outline written as nested bullets, under the page's title and the bullets above it: notes, daily notes, research, and the ideas linked between them. " +
			"A page that is only its title, such as a claim, a person or a concept, is one result. Expand a section to read its whole page. " +
			"Use roam for notes and thinking recorded outside formal documents.",
		ActorRole:         identity.RoleMainAuthor,
		IdentityNamespace: func(string) string { return "roam_user" },
	}
}

// Run syncs the graph at once, then again every sync interval, until ctx
// ends.
func (c Connector) Run(ctx context.Context, deps source.Deps, resolved settings.Resolved) error {
	graph := resolved.String(FieldGraph)
	if graph == "" {
		return errNoGraph
	}
	client, err := c.newClient(resolved, 0)
	if err != nil {
		return err
	}
	sup := worker.NewSupervisor(deps.Logger, deps.Metrics)
	sup.AddRunner(worker.Runner{
		Name: "roam-sync", Interval: max(resolved.Duration(FieldSyncInterval), minSyncInterval), BootTick: true,
		Run: func(ctx context.Context) error { return syncOnce(ctx, deps, client, graph, time.Now) },
	})
	sup.Run(ctx)
	return nil
}

// expandStart and expandEnd mark the section that was expanded within its
// page.
const (
	expandStart = "<<< the section that matched >>>"
	expandEnd   = "<<< end of the section that matched >>>"
)

// expandMax is how much of a page Expand returns around a section. A page
// that grows a section per meeting or per day would otherwise come back
// whole, and a model reading it loses the section asked about among the
// rest.
const expandMax = 12 << 10

// Expand returns the page of a section: its title and its sections, in
// order, the section itself marked. A page over expandMax is cut to the
// sections around it, whole groups at a time (the sections under one
// outer block, such as one meeting's date), with a rule between groups;
// where sections are left out, a line says how many and which event to
// expand for the nearest one. The scope gate ran before it for the
// section; the page's other sections are read only where scopes may read
// them.
func (Connector) Expand(ctx context.Context, deps source.Deps, eventID int64, scopes []string) (source.Expanded, error) {
	var src, title, page string
	err := deps.Pool.QueryRow(ctx, `SELECT source, COALESCE(title, ''), COALESCE(thread_id, '') FROM events WHERE id = $1`, eventID).
		Scan(&src, &title, &page)
	if errors.Is(err, pgx.ErrNoRows) {
		return source.Expanded{}, events.ErrEventNotFound
	}
	if err != nil {
		return source.Expanded{}, fmt.Errorf("roam expand: %w", err)
	}
	if src != ConnectorName {
		// The event was re-ingested as another source since the caller
		// looked it up.
		return source.Expanded{}, source.ErrNotExpandable
	}
	rows, err := deps.Pool.Query(ctx, `SELECT id, body, COALESCE(raw->>'group', '') FROM events
		WHERE source = $1 AND thread_id = $2 AND NOT deleted AND (id = $3 OR scope = ANY($4))
		ORDER BY (raw->>'order')::int NULLS LAST, id`, ConnectorName, page, eventID, events.ReadableScopes(scopes))
	if err != nil {
		return source.Expanded{}, fmt.Errorf("roam expand: %w", err)
	}
	parts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (part, error) {
		var p part
		return p, row.Scan(&p.id, &p.body, &p.group)
	})
	if err != nil {
		return source.Expanded{}, fmt.Errorf("roam expand: %w", err)
	}
	hit := slices.IndexFunc(parts, func(p part) bool { return p.id == eventID })
	if hit < 0 {
		return source.Expanded{}, events.ErrEventNotFound
	}
	lo, hi := window(parts, hit)
	var b strings.Builder
	if title != "" {
		b.WriteString("# " + title + "\n\n")
	}
	if lo > 0 {
		fmt.Fprintf(&b, "[%s above not shown: expand event %d for the one before.]\n\n", sectionCount(lo), parts[lo-1].id)
	}
	for i := lo; i < hi; i++ {
		if i > lo {
			if parts[i].key() != parts[i-1].key() && (parts[i].group != "" || parts[i-1].group != "") {
				b.WriteString("\n\n---\n\n")
			} else {
				b.WriteString("\n\n")
			}
		}
		if len(parts) > 1 && i == hit {
			b.WriteString(expandStart + "\n" + parts[i].body + "\n" + expandEnd)
			continue
		}
		b.WriteString(parts[i].body)
	}
	if hi < len(parts) {
		fmt.Fprintf(&b, "\n\n[%s below not shown: expand event %d for the next one.]", sectionCount(len(parts)-hi), parts[hi].id)
	}
	return source.Expanded{Content: strings.TrimSpace(b.String()), Truncated: lo > 0 || hi < len(parts)}, nil
}

// part is one of a page's sections as Expand reads it.
type part struct {
	id    int64
	body  string
	group string
}

// key names the group a section is in: its group's block, or, for a
// section under no such block, the section alone.
func (p part) key() string {
	if p.group != "" {
		return p.group
	}
	return "#" + strconv.FormatInt(p.id, 10)
}

// window is the run of parts [lo, hi) that Expand shows around hit: the
// hit's group and as many whole groups on either side as fit in
// expandMax, or, when the hit's group alone is over it, as many of that
// group's sections around the hit as fit.
func window(parts []part, hit int) (lo, hi int) {
	size := func(lo, hi int) int {
		n := 0
		for _, p := range parts[lo:hi] {
			n += len(p.body)
		}
		return n
	}
	// groupAt is the run of parts in the same group as parts[i].
	groupAt := func(i int) (int, int) {
		lo, hi := i, i+1
		for lo > 0 && parts[lo-1].key() == parts[i].key() {
			lo--
		}
		for hi < len(parts) && parts[hi].key() == parts[i].key() {
			hi++
		}
		return lo, hi
	}
	glo, ghi := groupAt(hit)
	total := size(glo, ghi)
	if total > expandMax {
		// One group too big to show whole: its sections around the hit.
		lo, hi, total = hit, hit+1, len(parts[hit].body)
		for grew := true; grew; {
			grew = false
			if lo > glo && total+len(parts[lo-1].body) <= expandMax {
				lo, total, grew = lo-1, total+len(parts[lo-1].body), true
			}
			if hi < ghi && total+len(parts[hi].body) <= expandMax {
				hi, total, grew = hi+1, total+len(parts[hi].body), true
			}
		}
		return lo, hi
	}
	lo, hi = glo, ghi
	for grew := true; grew; {
		grew = false
		if lo > 0 {
			if plo, _ := groupAt(lo - 1); total+size(plo, lo) <= expandMax {
				lo, total, grew = plo, total+size(plo, lo), true
			}
		}
		if hi < len(parts) {
			if _, nhi := groupAt(hi); total+size(hi, nhi) <= expandMax {
				hi, total, grew = nhi, total+size(hi, nhi), true
			}
		}
	}
	return lo, hi
}

// sectionCount is n sections, in words.
func sectionCount(n int) string {
	if n == 1 {
		return "1 section of this page"
	}
	return strconv.Itoa(n) + " sections of this page"
}
