package web

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

func TestAppQueueShowsAWaitForAnAppSharingTheApplication(t *testing.T) {
	t.Parallel()

	f := newFakes()
	d := deployment(12, core.StateQueued)
	f.queue.entries = []core.QueueEntry{{
		Position: 1, Deployment: d, EnqueuedAt: d.CreatedAt, AvailableAt: d.CreatedAt,
		WaitingFor: &core.QueueWait{App: "grafana", DeploymentID: 41, ArgoCDApplication: "argocd/<monitoring>"},
	}}
	mux := newMux(t, f.options(io.Discard))

	rec := serve(t, mux, call{path: "/apps/blog", principal: &deployer})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	want := `<span class="badge active">queued</span> <span class="muted">waiting for grafana deployment <a href="/deployments/41">#41</a>, which shares Argo CD Application <code>argocd/&lt;monitoring&gt;</code></span>`
	if body := rec.Body.String(); !strings.Contains(body, want) {
		t.Errorf("app page lacks %q:\n%s", want, body)
	}
	if len(f.queue.apps) != 0 || len(f.queue.appApps) != 1 {
		t.Errorf("queue reads = %q, with waits %q; want one read with waits", f.queue.apps, f.queue.appApps)
	}
}
