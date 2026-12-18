package apptest

import (
	"net/http"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
)

func New(tb testing.TB, srv *githubtest.Server) *github.App {
	tb.Helper()
	return NewWithTransport(tb, srv, nil)
}

func NewWithTransport(tb testing.TB, srv *githubtest.Server, transport http.RoundTripper) *github.App {
	tb.Helper()
	var client *http.Client
	if transport != nil {
		client = &http.Client{Transport: transport}
	}
	return newApp(tb, github.Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL, HTTPClient: client})
}

func NewAt(tb testing.TB, srv *githubtest.Server, now func() time.Time) *github.App {
	tb.Helper()
	return newApp(tb, github.Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL, Now: now})
}

func newApp(tb testing.TB, opts github.Options) *github.App {
	tb.Helper()
	app, err := github.New(opts)
	if err != nil {
		tb.Fatalf("github.New: %v", err)
	}
	return app
}
