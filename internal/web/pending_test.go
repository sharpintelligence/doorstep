package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/promote"
	"github.com/sharpintelligence/doorstep/internal/store"
)

var (
	ntfy    = core.AppTarget("ntfy")
	ntfyApp = App{Name: "ntfy", Target: ntfy, Repository: "acme/homelab", Branch: "main", ArgoCDApplication: "argocd/ntfy", Promoted: true}
	shaMain = strings.Repeat("c", 40)
)

type fakePromotions struct {
	pending    promote.Pending
	pendingErr error
	pull       *promote.PullRequest
	pullErr    error
}

func (f *fakePromotions) Pending(_ context.Context, t core.Target) (promote.Pending, error) {
	if t != ntfy {
		return promote.Pending{}, fmt.Errorf("%w: %s", promote.ErrNotPromoted, t)
	}
	return f.pending, f.pendingErr
}

func (f *fakePromotions) MergedPullRequest(_ context.Context, d core.Deployment) (promote.PullRequest, bool, error) {
	if d.Target != ntfy || f.pull == nil {
		return promote.PullRequest{}, false, f.pullErr
	}
	return *f.pull, true, nil
}

func promotedPage(t *testing.T, p *fakePromotions, path string) string {
	t.Helper()
	f := newFakes()
	d := deployment(30, core.StateSucceeded)
	d.Target, d.Commit, d.Image = ntfy, core.Commit{Repository: "acme/homelab", SHA: shaApp}, core.ImageRef{}
	f.history.histories[30] = store.DeploymentHistory{Deployment: d}
	f.history.current = &d
	older, running := d, d
	older.ID, older.Number, running.ID, running.Number, running.State = 29, 29, 32, 32, core.StateSyncing
	f.history.histories[29] = store.DeploymentHistory{Deployment: older}
	f.history.histories[32] = store.DeploymentHistory{Deployment: running}
	f.history.histories[31] = store.DeploymentHistory{Deployment: deployment(31, core.StateSucceeded)}
	opts := f.options(io.Discard)
	opts.Apps = append(opts.Apps, ntfyApp)
	opts.Promotions = p
	rec := serve(t, newMux(t, opts), call{path: path, principal: &viewer})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d:\n%s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func carriedPending(files ...string) promote.Pending {
	return promote.Pending{
		Branch: "deploy/ntfy", Main: "main", Head: shaPin,
		Carries: core.Commit{Repository: "acme/homelab", SHA: shaApp}, MainHead: shaMain, Files: files,
	}
}

func truncated(p promote.Pending) promote.Pending {
	p.Truncated = true
	return p
}

func TestPromotedDeploymentPage(t *testing.T) {
	t.Parallel()

	p := &fakePromotions{
		pending: carriedPending("kubernetes/apps/ntfy/app.yaml"),
		pull:    &promote.PullRequest{Number: 12, URL: "https://github.example/acme/homelab/pull/12"},
	}
	html := promotedPage(t, p, "/apps/ntfy/deployments/30")
	for _, want := range []string{
		`<div><dt>Pull request</dt><dd><a href="https://github.example/acme/homelab/pull/12" rel="noopener noreferrer">#12</a></dd></div>`,
		`<h2 id="pending-heading">Pending changes</h2>`,
		`differ between <a href="https://github.example/acme/homelab/commit/` + shaApp + `" rel="noopener noreferrer"><code>aaaaaaa</code></a>, which <code>deploy/ntfy</code> carries, and <a href="https://github.example/acme/homelab/commit/` + shaMain + `"`,
		`<ul class="related"><li><code>kubernetes/apps/ntfy/app.yaml</code></li></ul>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(html, "too large to list") {
		t.Error("page says the list is cut short")
	}

	if html := promotedPage(t, p, "/apps/ntfy/deployments/32"); !strings.Contains(html, "Pending changes") {
		t.Error("the page of an in-flight deployment lacks the pending change")
	}
	older := promotedPage(t, p, "/apps/ntfy/deployments/29")
	if !strings.Contains(older, "#12</a>") || strings.Contains(older, "Pending changes") {
		t.Error("an older deployment's page should link its pull request but not show the app's pending change")
	}
	image := promotedPage(t, p, "/apps/blog/deployments/31")
	if strings.Contains(image, "Pull request") || strings.Contains(image, "Pending changes") {
		t.Error("an image app's deployment page shows promotion details")
	}
}

func TestPromotedPendingStates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pending promote.Pending
		err     error
		want    string
	}{
		{name: "nothing pending", pending: carriedPending(), want: `<p class="muted">Nothing pending: no file under <code>promote.paths</code> differs between`},
		{name: "truncated", pending: truncated(carriedPending("kubernetes/apps/ntfy/app.yaml")), want: "The change is too large to list in full"},
		{name: "truncated without a listed file", pending: truncated(carriedPending()), want: "The change is too large to list in full"},
		{name: "no deploy branch", pending: promote.Pending{Branch: "deploy/ntfy", Main: "main"}, want: `<code>deploy/ntfy</code> does not exist yet.`},
		{name: "foreign head", pending: promote.Pending{Branch: "deploy/ntfy", Main: "main", Head: shaPin, MainHead: shaMain}, want: `The head of <code>deploy/ntfy</code> names no <code>main</code> commit`},
		{name: "github down", err: errors.New("github down"), want: "GitHub could not be read, so the pending change is not shown."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			html := promotedPage(t, &fakePromotions{pending: tt.pending, pendingErr: tt.err, pullErr: tt.err}, "/apps/ntfy")
			if !strings.Contains(html, "<h2>Pending changes</h2>") || !strings.Contains(html, tt.want) {
				t.Errorf("app page lacks %q:\n%s", tt.want, html)
			}
		})
	}

	html := promotedPage(t, &fakePromotions{pullErr: errors.New("github down"), pendingErr: errors.New("github down")}, "/apps/ntfy/deployments/30")
	if strings.Contains(html, "Pull request") || !strings.Contains(html, "GitHub could not be read") {
		t.Error("the deployment page does not degrade when GitHub is down")
	}
	if strings.Contains(promotedPage(t, &fakePromotions{}, "/apps/blog"), "Pending changes") {
		t.Error("an image app's page shows a pending change")
	}
}
