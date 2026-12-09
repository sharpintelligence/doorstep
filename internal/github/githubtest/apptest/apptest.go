package apptest

import (
	"net/http"
	"testing"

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
	app, err := github.New(github.Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL, HTTPClient: client})
	if err != nil {
		tb.Fatalf("github.New: %v", err)
	}
	return app
}
