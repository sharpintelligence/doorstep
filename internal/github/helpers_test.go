package github

import (
	"context"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/clocktest"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
)

func newFakeClock() *clocktest.Clock {
	return clocktest.New(time.Date(2026, 3, 14, 15, 9, 26, 0, time.UTC))
}

type fixture struct {
	srv   *githubtest.Server
	clock *clocktest.Clock
	app   *App
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	srv := githubtest.NewServer(t)
	clock := newFakeClock()
	srv.SetNow(clock.Now)
	return &fixture{srv: srv, clock: clock, app: newApp(t, srv, srv.URL, clock)}
}

func newApp(t *testing.T, srv *githubtest.Server, baseURL string, clock *clocktest.Clock) *App {
	t.Helper()
	app, err := New(Options{
		AppID:      srv.AppID,
		PrivateKey: srv.PrivateKey,
		BaseURL:    baseURL,
		UserAgent:  "doorstep/test",
		Now:        clock.Now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return app
}

func (f *fixture) repoClient(t *testing.T, owner, repo string) *Client {
	t.Helper()
	client, err := f.app.RepoClient(t.Context(), owner, repo, allPermissions)
	if err != nil {
		t.Fatalf("RepoClient(%s, %s): %v", owner, repo, err)
	}
	return client
}

var allPermissions = Permissions{
	Checks:       AccessRead,
	Contents:     AccessWrite,
	Deployments:  AccessWrite,
	Metadata:     AccessRead,
	PullRequests: AccessWrite,
	Statuses:     AccessWrite,
}

func testScope(id int64, repo string) tokenScope {
	return tokenScope{installationID: id, repository: repo, permissions: ReadRepository}
}

func (a *App) installationID(ctx context.Context, owner, repo string) (int64, error) {
	entry, err := a.installation(ctx, owner, repo)
	return entry.id, err
}

func (a *App) invalidateAll() {
	a.mu.Lock()
	defer a.mu.Unlock()
	clear(a.tokens)
}

func (a *App) cachedTokens(id int64) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for scope := range a.tokens {
		if scope.installationID == id {
			n++
		}
	}
	return n
}
