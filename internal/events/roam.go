package events

import (
	"context"
	"errors"
	"net/url"

	"github.com/jackc/pgx/v5"
)

// roamAppURL is where the Roam connector's events link: a page of graph g
// is roamAppURL + g + "/page/" + its uid.
const roamAppURL = "https://roamresearch.com/#/app/"

// RoamEventID resolves a Roam link, a graph and the uid it names, to an
// event of that graph. Roam links a page and a zoomed-in block alike, so
// uid is either: a page's uid names its first section, and a block's the
// section that shows it.
func (sink *DBSink) RoamEventID(ctx context.Context, graph, uid string, allowedScopes []string) (int64, error) {
	var eventID int64
	err := sink.pool.QueryRow(ctx, `SELECT id FROM events
		WHERE source = 'roam' AND NOT deleted AND scope = ANY($3::text[])
		AND starts_with(url, $1) AND (thread_id = $2 OR raw->'blocks' ? $2)
		ORDER BY (raw->'blocks' ? $2) DESC, COALESCE((raw->>'order')::int, 0), id
		LIMIT 1`, roamAppURL+url.PathEscape(graph)+"/page/", uid, ReadableScopes(allowedScopes)).Scan(&eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrEventNotFound
	}
	return eventID, err
}
