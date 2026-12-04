package roam

import (
	"context"
	"fmt"
	"time"

	"github.com/bluesky-social/diderot/internal/settings"
	"github.com/bluesky-social/diderot/internal/source"
)

// Status is when the last sync finished and the last full one began, and
// the pages the last complete sync listed, read, and skipped (the empty
// daily notes). While the last sync failed, it says why.
func (Connector) Status(ctx context.Context, deps source.Deps) (settings.Status, error) {
	var status settings.Status
	var last syncState
	found, err := deps.State.Get(ctx, syncStateKey, &last)
	if err != nil {
		return settings.Status{}, fmt.Errorf("roam status: %w", err)
	}
	var at, full *time.Time
	var outcome string
	if found {
		at = &last.At
		if !last.LastFull.IsZero() {
			full = &last.LastFull
		}
		if last.Error != "" {
			outcome, status.Waiting = "failed", "The last sync failed: "+last.Error
		}
	}
	var skipped string
	if last.Skipped > 0 {
		skipped = "empty daily notes"
	}
	status.Rows = []settings.StatusRow{
		{Label: "Graph", Value: last.Graph},
		{Label: "Last sync", Value: at, Detail: outcome},
		{Label: "Last full sync", Value: full},
		{Label: "Pages", Value: last.Pages},
		{Label: "Pages read in the last sync", Value: last.Indexed},
		{Label: "Pages skipped", Value: last.Skipped, Detail: skipped},
	}
	return status, nil
}
