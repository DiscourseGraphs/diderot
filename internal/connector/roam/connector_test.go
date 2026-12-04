package roam

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluesky-social/diderot/internal/settings"
	"github.com/bluesky-social/diderot/internal/source"
)

// TestConnectorRegisters: the settings and source registries accept it.
func TestConnectorRegisters(t *testing.T) {
	require.NotPanics(t, func() { settings.NewRegistry(Connector{}) })
	require.NotPanics(t, func() { source.NewRegistry(Connector{}) })
}

func TestValidate(t *testing.T) {
	for _, tt := range []struct {
		name, graph, interval string
		errs                  settings.FieldErrors
	}{
		{name: "defaults", graph: "my-notes_2", interval: "10m0s"},
		{name: "the minimum", graph: "notes", interval: "1m0s"},
		{name: "too often", graph: "notes", interval: "30s", errs: settings.FieldErrors{FieldSyncInterval: "must be at least 1 minute"}},
		{name: "a path in the name", graph: "notes/../x", interval: "10m0s", errs: settings.FieldErrors{FieldGraph: "may hold only letters, digits, - and _"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := Connector{}.Validate(settings.Values{FieldGraph: tt.graph, FieldSyncInterval: tt.interval})
			if tt.errs == nil {
				require.NoError(t, err)
				return
			}
			require.Equal(t, tt.errs, err)
		})
	}
}

func resolved(graph, token string) settings.Resolved {
	return settings.NewResolved(ConnectorName, settings.Values{FieldGraph: graph, FieldSyncInterval: "10m0s"},
		map[string]string{FieldToken: token})
}

func passed(report settings.TestReport) []bool {
	var out []bool
	for _, c := range report.Checks {
		out = append(out, c.Passed)
	}
	return out
}

func TestTestCountsThePages(t *testing.T) {
	f := newFakeRoam(t, node{UID: "p1", Title: "One"}, node{UID: "p2", Title: "Two"})
	report := f.connector().Test(t.Context(), resolved("notes", fakeToken))
	require.Equal(t, []bool{true, true}, passed(report))
	require.Equal(t, "The graph has 2 pages.", report.Checks[1].Detail)
	require.Equal(t, "notes", report.Facts[0].Value)
}

func TestTestReportsWhatIsWrong(t *testing.T) {
	f := newFakeRoam(t)
	for _, tt := range []struct {
		name, graph, token, detail string
	}{
		{name: "no graph", token: fakeToken, detail: "No graph is set."},
		{name: "no token", graph: "notes", detail: "No token."},
		{name: "a rejected token", graph: "notes", token: "wrong", detail: "Roam rejected the token, or it does not give access to this graph."},
		{name: "another graph", graph: "other", token: fakeToken, detail: "Roam has no graph by this name."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report := f.connector().Test(t.Context(), resolved(tt.graph, tt.token))
			require.Equal(t, []bool{false, false}, passed(report))
			require.Equal(t, tt.detail, report.Checks[0].Detail)
		})
	}

	t.Run("an empty graph", func(t *testing.T) {
		report := f.connector().Test(t.Context(), resolved("notes", fakeToken))
		require.Equal(t, []bool{true, false}, passed(report))
		require.Equal(t, string(errNoPages), report.Checks[1].Detail)
	})

	t.Run("an error answer carries no body", func(t *testing.T) {
		f.failOn("count", http.StatusInternalServerError)
		t.Cleanup(func() { f.failOn("count", 0) })
		report := f.connector().Test(t.Context(), resolved("notes", fakeToken))
		require.Equal(t, "Roam answered HTTP 500.", report.Checks[0].Detail)
	})
}
