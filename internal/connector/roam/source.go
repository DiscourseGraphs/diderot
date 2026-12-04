package roam

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

// Expand returns the page of a section: its title and its sections, in
// order, as many around the section as fit in maxBodyBytes, the section
// itself marked. The scope gate ran before it for the section; the page's
// other sections are read only where scopes may read them.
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
	rows, err := deps.Pool.Query(ctx, `SELECT id, body FROM events
		WHERE source = $1 AND thread_id = $2 AND NOT deleted AND (id = $3 OR scope = ANY($4))
		ORDER BY (raw->>'order')::int NULLS LAST, id`, ConnectorName, page, eventID, events.ReadableScopes(scopes))
	if err != nil {
		return source.Expanded{}, fmt.Errorf("roam expand: %w", err)
	}
	type part struct {
		id   int64
		body string
	}
	parts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (part, error) {
		var p part
		return p, row.Scan(&p.id, &p.body)
	})
	if err != nil {
		return source.Expanded{}, fmt.Errorf("roam expand: %w", err)
	}
	hit := slices.IndexFunc(parts, func(p part) bool { return p.id == eventID })
	if hit < 0 {
		return source.Expanded{}, events.ErrEventNotFound
	}
	lo, hi, total := hit, hit+1, len(parts[hit].body)
	for grew := true; grew; {
		grew = false
		if lo > 0 && total+len(parts[lo-1].body) <= maxBodyBytes {
			lo, total, grew = lo-1, total+len(parts[lo-1].body), true
		}
		if hi < len(parts) && total+len(parts[hi].body) <= maxBodyBytes {
			hi, total, grew = hi+1, total+len(parts[hi].body), true
		}
	}
	var b strings.Builder
	if title != "" {
		b.WriteString("# " + title + "\n\n")
	}
	for i := lo; i < hi; i++ {
		if i > lo {
			b.WriteString("\n\n")
		}
		if len(parts) > 1 && i == hit {
			b.WriteString(expandStart + "\n" + parts[i].body + "\n" + expandEnd)
			continue
		}
		b.WriteString(parts[i].body)
	}
	return source.Expanded{Content: strings.TrimSpace(b.String()), Truncated: lo > 0 || hi < len(parts)}, nil
}
