package roam

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestQuerySendsTheTokenAndStripsKeywordColons(t *testing.T) {
	f := newFakeRoam(t, node{UID: "p1", Title: "One", Children: []node{{UID: "b1", String: "text"}}})
	pages, err := pullPages(t.Context(), f.client(t), []string{"p1"})
	require.NoError(t, err)
	require.Equal(t, "One", pages["p1"].Title)
	require.Equal(t, "text", pages["p1"].Children[0].String)
	require.Equal(t, []string{"Bearer " + fakeToken}, f.tokens)
}

// TestRedirectToAPeerIsFollowedAndKept: a redirect to a peer of the API
// host carries the token and the query, and later requests go to the peer
// directly.
func TestRedirectToAPeerIsFollowedAndKept(t *testing.T) {
	f := newFakeRoam(t, node{UID: "p1", Title: "One"})
	var redirected atomic.Int64
	base := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		http.Redirect(w, r, f.server.URL+r.URL.Path, http.StatusPermanentRedirect)
	}))
	t.Cleanup(base.Close)
	c, err := NewClient(Config{Graph: "notes", Token: fakeToken, BaseURL: base.URL, Rate: 1000, Burst: 1000})
	require.NoError(t, err)

	for range 2 {
		n, err := countPages(t.Context(), c)
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
	}
	require.Equal(t, int64(1), redirected.Load(), "the second request went to the peer")
	require.Equal(t, 2, f.count("count"))
}

func TestRedirectElsewhereIsRefused(t *testing.T) {
	var reached atomic.Bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	t.Cleanup(elsewhere.Close)
	// The base is 127.0.0.1; localhost is another host.
	target := strings.Replace(elsewhere.URL, "127.0.0.1", "localhost", 1)
	base := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(base.Close)
	c, err := NewClient(Config{Graph: "notes", Token: fakeToken, BaseURL: base.URL, Rate: 1000, Burst: 1000, MaxRetries: 1})
	require.NoError(t, err)
	_, err = countPages(t.Context(), c)
	require.ErrorContains(t, err, "refused a redirect")
	require.False(t, reached.Load(), "the token went to another host")
}

func TestQueryRetriesRateLimitsAndAGraphNotReady(t *testing.T) {
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch calls.Add(1) {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte(`{"result": [[7]]}`))
		}
	}))
	t.Cleanup(server.Close)
	c, err := NewClient(Config{Graph: "notes", Token: fakeToken, BaseURL: server.URL, Rate: 1000, Burst: 1000,
		RateLimitPause: 10 * time.Millisecond, NotReadyWait: time.Millisecond})
	require.NoError(t, err)
	n, err := countPages(t.Context(), c)
	require.NoError(t, err)
	require.Equal(t, int64(7), n)
	require.Equal(t, int64(3), calls.Load())
}

func TestQueryFailsFastOnAClientError(t *testing.T) {
	f := newFakeRoam(t)
	c, err := NewClient(Config{Graph: "notes", Token: "wrong", BaseURL: f.server.URL, Rate: 1000, Burst: 1000})
	require.NoError(t, err)
	_, err = countPages(t.Context(), c)
	status, ok := err.(*HTTPError)
	require.True(t, ok, "%v", err)
	require.Equal(t, http.StatusUnauthorized, status.StatusCode)
	require.Len(t, f.tokens, 1)
}
