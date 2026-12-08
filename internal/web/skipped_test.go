package web

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const skipReason = "No code changes since #6, which is already running. 1 file changed: README.md."

func skippedDeployment(id core.DeploymentID) core.Deployment {
	d := deployment(id, core.StateSkipped)
	finished := d.CreatedAt
	d.FinishedAt = &finished
	d.SkipReason = skipReason
	return d
}

func TestAppHistoryShowsSkippedDeployments(t *testing.T) {
	t.Parallel()

	f := newFakes()
	succeeded := deployment(6, core.StateSucceeded)
	succeeded.Digest = digestA
	f.history.pages[0] = store.DeploymentPage{Items: []core.Deployment{skippedDeployment(7), succeeded}}
	mux := newMux(t, f.options(io.Discard))

	rec := serve(t, mux, call{path: "/apps/blog", principal: &deployer})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<a href="/apps/blog/deployments/7">#7</a>`,
		chipHTML(roleSkip, iconSkip, "skipped"),
		`<div class="app-note">` + skipReason + `</div>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app page lacks %q", want)
		}
	}
	if strings.Contains(body, `value="7"`) || strings.Contains(body, "rollback=7") {
		t.Error("app page offers to roll back to a skipped deployment")
	}
	if !strings.Contains(body, `<a href="/apps/blog?rollback_to=6#rollback">Roll back to this</a>`) || !strings.Contains(body, `<option value="6">`) {
		t.Error("app page no longer offers to roll back to the succeeded deployment")
	}
}

func TestDeploymentPageShowsASkippedDeployment(t *testing.T) {
	t.Parallel()

	f := newFakes()
	d := skippedDeployment(7)
	f.history.histories[7] = store.DeploymentHistory{
		Deployment: d,
		Events: []core.Event{
			{ID: 2, DeploymentID: 7, Type: core.EventTransition, From: core.StateQueued, To: core.StateSkipped, Actor: "doorstep", Message: skipReason, OccurredAt: d.CreatedAt},
			{ID: 1, DeploymentID: 7, Type: core.EventTransition, To: core.StateQueued, Actor: "octocat", Message: "queued from webhook", OccurredAt: d.CreatedAt},
		},
	}
	mux := newMux(t, f.options(io.Discard))

	rec := serve(t, mux, call{path: "/apps/blog/deployments/7", principal: &deployer})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		chipHTML(roleSkip, iconSkip, "skipped"),
		`<dt>Not deployed</dt><dd>` + skipReason + `</dd>`,
		"No gate ran: the deployment was skipped.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("deployment page lacks %q", want)
		}
	}
	if strings.Contains(body, "/apps/blog/deployments/7/cancel") || strings.Contains(body, `hx-get="/apps/blog/deployments/7"`) {
		t.Error("deployment page offers to cancel or keeps refreshing a skipped deployment")
	}
}
