package web

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

func TestPromotedAppPage(t *testing.T) {
	t.Parallel()

	ntfy := core.AppTarget("ntfy")
	app := App{Name: "ntfy", Target: ntfy, Repository: "acme/homelab", Branch: "main", Promoted: true}
	f := newFakes()
	good := deployment(41, core.StateSucceeded)
	good.Target, good.Image, good.Commit.Repository = ntfy, core.ImageRef{}, "acme/homelab"
	good.PinCommitSHA, good.GitOpsRepository, good.ContentVersion = shaPin, "acme/homelab", strings.Repeat("c", 64)
	f.history.pages[0] = store.DeploymentPage{Items: []core.Deployment{good}}
	f.rollbacks.blocks = []core.Block{{
		ID: 3, Target: ntfy, Commit: core.Commit{Repository: "acme/homelab", SHA: shaApp}, Reason: "broke ntfy", CreatedBy: "system:doorstep",
		CreatedAt: testNow, Files: []core.BlockFile{{Path: "kubernetes/apps/ntfy/Chart.yaml", Blob: strings.Repeat("a", 40)}, {Path: "kubernetes/apps/ntfy/old.yaml"}},
	}}
	opts := f.options(io.Discard)
	opts.Apps = []App{app}
	rec := serve(t, newMux(t, opts), call{path: "/apps/ntfy", principal: &deployer})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /apps/ntfy = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`content <code title="` + strings.Repeat("c", 64) + `">ccccccc</code>`,
		`<summary>Roll back to this</summary>`,
		`Writes the content of commit <code>` + shaApp[:7] + `</code> from #41 to <code>deploy/ntfy</code>`,
		`<li><code>kubernetes/apps/ntfy/Chart.yaml</code></li><li><code>kubernetes/apps/ntfy/old.yaml</code> (deleted)</li>`,
		`<label for="block_ref">Full commit SHA on main</label>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app page lacks %q", want)
		}
	}
}
