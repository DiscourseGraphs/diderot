// Package roam is the Roam Research source: it indexes every page of one
// graph through Roam's backend API, as sections, each a run of the page's
// block tree written as Markdown and one event, by whoever wrote most of
// it. A page that is only its title is one event; an empty daily note is
// none.
package roam

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/bluesky-social/diderot/internal/settings"
)

// ConnectorName is the source's connector_settings row and its events'
// source.
const ConnectorName = "roam"

// Roam fields.
const (
	FieldGraph        = "graph"
	FieldToken        = "token"
	FieldSyncInterval = "sync_interval"
)

// minSyncInterval is the shortest sync interval Validate accepts.
const minSyncInterval = time.Minute

// graphName is what Roam allows in a graph's name.
var graphName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Connector is the Roam source: its page's fields, their validation, and
// the pre-flight Test; in source.go, its facts, its leader worker, and its
// expansion; in status.go, its page's status.
type Connector struct {
	// BaseURL is the API root; empty is Roam's. Tests point it at a fake.
	BaseURL string
	// HTTP makes the API requests; nil is the client's default.
	HTTP *http.Client
	// Rate overrides the client's requests a second; zero is the default.
	// Tests raise it.
	Rate float64
}

func (Connector) Name() string { return ConnectorName }

func (Connector) Fields() []settings.Field {
	return []settings.Field{
		{Key: FieldGraph, Label: "Graph", Kind: settings.KindText, Required: true,
			Help: "The graph's name, as in roamresearch.com/#/app/<graph>. Encrypted graphs can't be read through Roam's API."},
		{Key: FieldToken, Label: "Graph API token", Kind: settings.KindSecret, Required: true,
			Help: "Starts with roam-graph-token-. Create one in the graph's Settings, Graph, API tokens, with read access."},
		{Key: FieldSyncInterval, Label: "Sync every", Kind: settings.KindDuration, Required: true, Default: "10m",
			Help: "How often the graph is read for changed pages, such as 10 minutes or 1 hour. At least 1 minute. Every page is read again once a day."},
	}
}

// Validate checks the graph name's characters and the sync interval's
// minimum.
func (Connector) Validate(values settings.Values) error {
	errs := settings.FieldErrors{}
	if graph, _ := values[FieldGraph].(string); graph != "" && !graphName.MatchString(graph) {
		errs[FieldGraph] = "may hold only letters, digits, - and _"
	}
	interval, _ := values[FieldSyncInterval].(string)
	if d, err := time.ParseDuration(interval); err == nil && d < minSyncInterval {
		errs[FieldSyncInterval] = "must be at least 1 minute"
	}
	if len(errs) > 0 {
		return errs
	}
	return nil
}

// newClient builds the API client for the settings.
func (c Connector) newClient(r settings.Resolved, maxRetries int) (*Client, error) {
	return NewClient(Config{Graph: r.String(FieldGraph), Token: r.Secret(FieldToken), BaseURL: c.BaseURL, HTTPClient: c.HTTP, MaxRetries: maxRetries, Rate: c.Rate, Burst: burst(c.Rate)})
}

// Test counts the graph's pages with the token: one query, which says
// whether the token reads the graph. The report carries the count, never a
// page or a response body.
func (c Connector) Test(ctx context.Context, r settings.Resolved) settings.TestReport {
	var report settings.TestReport
	add := func(check settings.Check) { report.Checks = append(report.Checks, check) }
	tokenRemedy := r.SupplySecret(FieldToken, "a read-only API token from the graph's Settings, Graph, API tokens") + "."
	notChecked := settings.Check{Name: "Pages", Detail: "Not checked: the graph can't be read.", Remedy: "Fix the graph and token, then test again."}

	graph := r.String(FieldGraph)
	if graph == "" {
		add(settings.Check{Name: "Graph", Detail: "No graph is set.", Remedy: "Enter the graph's name."})
		add(notChecked)
		return report
	}
	client, err := c.newClient(r, 1)
	if err != nil {
		add(settings.Check{Name: "Graph", Detail: "No token.", Remedy: tokenRemedy})
		add(notChecked)
		return report
	}
	pages, err := countPages(ctx, client)
	if err != nil {
		remedy := "Test again. If it keeps failing, check the graph's name and that it is not encrypted."
		if s, ok := errors.AsType[*HTTPError](err); ok && (s.StatusCode == http.StatusUnauthorized || s.StatusCode == http.StatusForbidden) {
			remedy = tokenRemedy
		}
		add(settings.Check{Name: "Graph", Detail: describe(err), Remedy: remedy})
		add(notChecked)
		return report
	}
	add(settings.Check{Name: "Graph", Passed: true, Detail: "The token reads graph " + graph + "."})
	report.Facts = append(report.Facts, settings.Fact{Key: "graph", Label: "Graph", Value: graph})
	if pages == 0 {
		add(settings.Check{Name: "Pages", Detail: string(errNoPages), Remedy: "Check that this is the graph to index."})
		return report
	}
	add(settings.Check{Name: "Pages", Passed: true, Detail: fmt.Sprintf("The graph has %d pages.", pages)})
	return report
}

// problem is an error whose text is a sentence for the source's page.
type problem string

func (p problem) Error() string { return string(p) }

const (
	errNoGraph problem = "No graph is set."
	errNoPages problem = "The graph has no pages."
)

// describe is what the source's page says about err, without a response
// body.
func describe(err error) string {
	if p, ok := errors.AsType[problem](err); ok {
		return string(p)
	}
	var syntax *json.SyntaxError
	var shape *json.UnmarshalTypeError
	if s, ok := errors.AsType[*HTTPError](err); ok {
		switch s.StatusCode {
		case http.StatusUnauthorized:
			return "Roam rejected the token, or it does not give access to this graph."
		case http.StatusForbidden:
			return "The token does not give access to this graph."
		case http.StatusNotFound:
			return "Roam has no graph by this name."
		case http.StatusTooManyRequests:
			return "Roam is limiting this graph's requests; the next sync tries again."
		case http.StatusServiceUnavailable:
			return "Roam was still loading the graph; the next sync tries again."
		}
		return fmt.Sprintf("Roam answered HTTP %d.", s.StatusCode)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "Roam did not answer in time."
	case errors.As(err, &syntax), errors.As(err, &shape):
		return "Roam's answer was not understood."
	}
	return "Roam is unreachable."
}

// burst is the client's burst for rate: the default for the default rate,
// and a second's worth for a test's higher one.
func burst(rate float64) int {
	if rate == 0 {
		return 0
	}
	return max(int(rate), 1)
}
