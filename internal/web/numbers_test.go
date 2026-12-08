package web

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deploys"
	"github.com/sharpintelligence/doorstep/internal/rollback"
	"github.com/sharpintelligence/doorstep/internal/store"
)

func numberedFakes() *fakes {
	f := newFakes()
	good := deployment(57, core.StateSucceeded)
	good.Number, good.Digest = 1, digestA
	running := deployment(58, core.StateSyncing)
	running.Number, running.Digest = 2, digestB
	rollback := deployment(61, core.StateQueued)
	rollback.Number, rollback.Kind, rollback.RollbackOfID, rollback.RollbackOfNumber = 3, core.KindRollback, &running.ID, running.Number
	retired := deployment(59, core.StateSucceeded)
	retired.Target, retired.Number = core.AppTarget("retired"), 1
	for _, d := range []core.Deployment{good, running, rollback, retired} {
		f.history.histories[d.ID] = store.DeploymentHistory{Deployment: d}
	}
	f.history.current = &running
	f.history.pages[0] = store.DeploymentPage{Items: []core.Deployment{rollback, running, good}}
	return f
}

func TestLegacyDeploymentLinksRedirect(t *testing.T) {
	t.Parallel()

	tests := []struct {
		path         string
		wantStatus   int
		wantLocation string
	}{
		{path: "/deployments/58", wantStatus: http.StatusMovedPermanently, wantLocation: "/apps/blog/deployments/2"},
		{path: "/deployments/59", wantStatus: http.StatusMovedPermanently, wantLocation: "/apps/retired/deployments/1"},
		{path: "/deployments/404", wantStatus: http.StatusNotFound},
		{path: "/deployments/x", wantStatus: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			t.Parallel()
			rec := serve(t, newMux(t, numberedFakes().options(io.Discard)), call{path: tt.path, principal: &viewer})
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d:\n%s", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if got := rec.Header().Get("Location"); got != tt.wantLocation {
				t.Errorf("Location = %q, want %q", got, tt.wantLocation)
			}
		})
	}
}

func TestDeploymentPageByNumber(t *testing.T) {
	t.Parallel()

	html := pageAs(t, numberedFakes(), "/apps/blog/deployments/3", deployer)
	for _, want := range []string{
		"<title>Deployment #3 of blog",
		"<h1>Deployment #3 of blog</h1>",
		">Deployment #3 is queued.<",
		`<dt>Kind</dt><dd>rollback, rolling back <a href="/apps/blog/deployments/2">#2</a></dd>`,
		`<summary>Cancel deployment #3</summary>`,
		`<form method="post" action="/apps/blog/deployments/3/cancel">`,
		`hx-get="/apps/blog/deployments/3"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, reject := range []string{"#61", "/deployments/61", "#58"} {
		if strings.Contains(html, reject) {
			t.Errorf("page shows the deployment id: %q", reject)
		}
	}

	if html := pageAs(t, numberedFakes(), "/apps/retired/deployments/1", viewer); !strings.Contains(html, "<h1>Deployment #1 of retired</h1>") {
		t.Errorf("a deployment of an app no longer configured is not shown by its number:\n%s", html)
	}
}

func TestAppPageShowsDeploymentNumbers(t *testing.T) {
	t.Parallel()

	html := pageAs(t, numberedFakes(), "/apps/blog?rollback_to=1", deployer)
	for _, want := range []string{
		`<a href="/apps/blog/deployments/3">#3</a> rollback of <a href="/apps/blog/deployments/2">#2</a>`,
		`<a href="/apps/blog?rollback_to=1#rollback">Roll back to this</a>`,
		`<option value="1" selected>#1 · `,
		`>Roll back blog to #1</button>`,
		"Showing #3 to #1",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("app page lacks %q", want)
		}
	}
	if strings.Contains(html, "/deployments/57") || strings.Contains(html, `value="57"`) {
		t.Error("app page shows deployment ids")
	}
}

func TestActionsByDeploymentNumber(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		path         string
		form         url.Values
		wantStatus   int
		wantLocation string
		check        func(t *testing.T, f *fakes)
	}{
		{
			name: "rollback to a number", path: "/apps/blog/rollback", form: url.Values{"to_deployment_number": {"1"}},
			wantStatus: http.StatusSeeOther, wantLocation: "/apps/blog/deployments/31?notice=rollback_queued",
			check: func(t *testing.T, f *fakes) {
				t.Helper()
				if req := f.rollbacks.requests[0]; req.ToNumber == nil || *req.ToNumber != 1 || req.ToDeployment != nil {
					t.Errorf("request = %+v, want deployment #1", req)
				}
			},
		},
		{
			name: "cancel by number", path: "/apps/blog/deployments/2/cancel", form: url.Values{},
			wantStatus: http.StatusSeeOther, wantLocation: "/apps/blog/deployments/58?notice=deploy_cancelled",
			check: func(t *testing.T, f *fakes) {
				t.Helper()
				if len(f.deploys.cancels) != 1 || f.deploys.cancels[0] != (deploys.CancelRequest{ID: 58, Actor: deployer.Actor, Role: deployer.Role}) {
					t.Errorf("cancels = %+v, want deployment 58", f.deploys.cancels)
				}
			},
		},
		{
			name: "cancel by an id from a page served before the upgrade", path: "/deployments/58/cancel", form: url.Values{},
			wantStatus: http.StatusSeeOther, wantLocation: "/apps/blog/deployments/58?notice=deploy_cancelled",
			check: func(t *testing.T, f *fakes) {
				t.Helper()
				if len(f.deploys.cancels) != 1 || f.deploys.cancels[0].ID != 58 {
					t.Errorf("cancels = %+v, want deployment 58", f.deploys.cancels)
				}
			},
		},
		{
			name: "cancel an unknown number", path: "/apps/blog/deployments/9/cancel", form: url.Values{},
			wantStatus: http.StatusNotFound,
			check: func(t *testing.T, f *fakes) {
				t.Helper()
				if len(f.deploys.cancels) != 0 {
					t.Errorf("cancels = %+v, want none", f.deploys.cancels)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := numberedFakes()
			rec := serve(t, newMux(t, f.options(io.Discard)), call{method: http.MethodPost, path: tt.path, form: tt.form, principal: &deployer})
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d:\n%s", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if got := rec.Header().Get("Location"); got != tt.wantLocation {
				t.Errorf("Location = %q, want %q", got, tt.wantLocation)
			}
			tt.check(t, f)
		})
	}
}

func TestOldRollbackLinksNameAnID(t *testing.T) {
	t.Parallel()

	html := pageAs(t, numberedFakes(), "/apps/blog?rollback=57", deployer)
	if !strings.Contains(html, `<option value="1" selected>#1 · `) || !strings.Contains(html, ">Roll back blog to #1</button>") {
		t.Errorf("a link carrying id 57 does not preselect its deployment #1:\n%s", html)
	}
	html = pageAs(t, numberedFakes(), "/apps/blog?rollback=1", deployer)
	if strings.Contains(html, " selected>#") {
		t.Errorf("a link carrying id 1 preselected deployment #1, which has id 57")
	}
	html = pageAs(t, numberedFakes(), "/apps/blog?rollback=59", deployer)
	if strings.Contains(html, " selected>#") {
		t.Errorf("a link carrying the id of another app's deployment preselected a target")
	}
}

func TestRollbackFormFromBeforeTheUpgrade(t *testing.T) {
	t.Parallel()

	f := numberedFakes()
	rec := serve(t, newMux(t, f.options(io.Discard)), call{method: http.MethodPost, path: "/apps/blog/rollback", form: url.Values{"to_deployment_id": {"57"}}, principal: &deployer})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d:\n%s", rec.Code, rec.Body.String())
	}
	if req := f.rollbacks.requests[0]; req.ToDeployment == nil || *req.ToDeployment != 57 || req.ToNumber != nil {
		t.Errorf("request = %+v, want deployment id 57", req)
	}

	f = numberedFakes()
	crossed := f.history.histories[58].Deployment
	f.rollbacks.rollbackErr = func(req rollback.Request) error {
		if req.ConfirmMigration {
			return nil
		}
		to := deployment(57, core.StateSucceeded)
		to.Number = 1
		return &core.MigrationRollbackError{To: to, Migrations: []core.Deployment{crossed}}
	}
	rec = serve(t, newMux(t, f.options(io.Discard)), call{method: http.MethodPost, path: "/apps/blog/rollback", form: url.Values{"to_deployment_id": {"57"}}, principal: &deployer})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `<input type="hidden" name="to_deployment_number" value="1">`) {
		t.Errorf("confirmation page = %d, want it to carry deployment #1:\n%s", rec.Code, rec.Body.String())
	}

	rec = serve(t, newMux(t, numberedFakes().options(io.Discard)), call{method: http.MethodPost, path: "/apps/blog/rollback", form: url.Values{"to_deployment_id": {"x"}}, principal: &deployer})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a malformed id = %d, want 400", rec.Code)
	}
}
