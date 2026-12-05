package events

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestRoamEventIDFindsAPagesOrABlocksSection(t *testing.T) {
	ctx := context.Background()
	pool := setupPool(t)
	sink := NewDBSink(pool, prometheus.NewRegistry())
	seed := func(graph, page, root, raw string) int64 {
		result, err := sink.Upsert(ctx, Event{
			Source: "roam", ExternalID: page + "/" + root, ThreadID: page, Scope: ScopeInternal,
			Body: "text of " + root, URL: roamAppURL + graph + "/page/" + page, Raw: []byte(raw), OccurredAt: time.Now(),
		})
		require.NoError(t, err)
		return result.EventID
	}
	second := seed("g", "p1", "b5", `{"order":1,"blocks":["b5","b6"]}`)
	first := seed("g", "p1", "b1", `{"order":0,"blocks":["b1","b2"]}`)
	other := seed("other", "p2", "b7", `{"order":0,"blocks":["b7","b6"]}`)
	readable := []string{ScopePublic, ScopeInternal}

	for uid, want := range map[string]int64{"p1": first, "b2": first, "b6": second} {
		got, err := sink.RoamEventID(ctx, "g", uid, readable)
		require.NoError(t, err, uid)
		require.Equal(t, want, got, uid)
	}
	got, err := sink.RoamEventID(ctx, "other", "b6", readable)
	require.NoError(t, err)
	require.Equal(t, other, got, "the graph in the link decides")
	_, err = sink.RoamEventID(ctx, "g", "nope", readable)
	require.ErrorIs(t, err, ErrEventNotFound)
	_, err = sink.RoamEventID(ctx, "g", "p1", []string{ScopePublic})
	require.ErrorIs(t, err, ErrEventNotFound, "out of scope")
}
