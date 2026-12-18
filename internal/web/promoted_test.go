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
	older := deployment(40, core.StateSucceeded)
	older.Target, older.Image, older.Commit.Repository = ntfy, core.ImageRef{}, "acme/homelab"
	older.Commit.SHA, older.PinCommitSHA, older.GitOpsRepository, older.ContentVersion = shaPin, shaPin, "acme/homelab", strings.Repeat("d", 64)
	blockedOne := deployment(39, core.StateSucceeded)
	blockedOne.Target, blockedOne.Image, blockedOne.Commit.Repository = ntfy, core.ImageRef{}, "acme/homelab"
	blockedOne.Commit.SHA, blockedOne.PinCommitSHA, blockedOne.ContentVersion = shaApp, shaPin, strings.Repeat("e", 64)
	f.history.pages[0] = store.DeploymentPage{Items: []core.Deployment{good, older, blockedOne}}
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
		`content <code class="muted" title="` + strings.Repeat("c", 64) + `">ccccccc</code>`,
		`<a href="/apps/ntfy?rollback_to=40#rollback">Roll back to this</a>`,
		`<option value="40">#40 · ` + shaPin[:7],
		`Writes the content of that version to <code>deploy/ntfy</code>`,
		`with other content</option>`,
		`<li><code>kubernetes/apps/ntfy/Chart.yaml</code></li><li><code>kubernetes/apps/ntfy/old.yaml</code> (deleted)</li>`,
		`<label for="block_ref">Full commit SHA on main</label>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app page lacks %q", want)
		}
	}
	for _, reject := range []string{`rollback=41#`, `rollback=39#`} {
		if strings.Contains(body, reject) {
			t.Errorf("app page offers %q", reject)
		}
	}
}
