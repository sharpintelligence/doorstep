package web

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

func testWaits() map[string]*core.QueueWait {
	expires := testNow.Add(2 * time.Hour)
	retry := testNow.Add(10 * time.Minute)
	return map[string]*core.QueueWait{
		"shared": {Reason: core.WaitSharedApplication, App: "grafana", DeploymentID: 141, DeploymentNumber: 41, ArgoCDApplication: "argocd/<monitoring>"},
		"app lock": {Reason: core.WaitAppLocked, App: "blog", Lock: core.Lock{
			Target: core.Target{App: "blog", Environment: "prod"}, Owner: "alice", Reason: "<release>", CreatedAt: testNow.Add(-time.Hour), ExpiresAt: &expires,
		}},
		"global freeze":          {Reason: core.WaitGlobalFreeze, Lock: core.Lock{Global: true, Owner: "bob", CreatedAt: testNow.Add(-time.Hour)}},
		"gate":                   {Reason: core.WaitGatePending, Gate: "window", GateMessage: "outside <window>", RetryAt: &retry},
		"promote after":          {Reason: core.WaitPromoteAfter, App: "controller", DeploymentID: 141, DeploymentNumber: 41, CommitSHA: "0123456789abcdef0123456789abcdef01234567"},
		"promote after unqueued": {Reason: core.WaitPromoteAfter, App: "controller", CommitSHA: "0123456789abcdef0123456789abcdef01234567", TimeoutAt: &expires},
	}
}

var wantWaitHTML = map[string]string{
	"shared":                 `waiting for grafana deployment <a href="/apps/grafana/deployments/41">#41</a>, which shares Argo CD Application <code>argocd/&lt;monitoring&gt;</code>`,
	"app lock":               `waiting for the <a href="/locks">lock</a> on blog held by alice: &lt;release&gt;, since <time datetime="2026-11-24T11:00:00Z">1 hour ago <span class="abs">2026-11-24 11:00 UTC</span></time>, expires <time datetime="2026-11-24T14:00:00Z">in 2 hours <span class="abs">2026-11-24 14:00 UTC</span></time>`,
	"global freeze":          `waiting for the <a href="/locks">global freeze</a> held by bob, since <time datetime="2026-11-24T11:00:00Z">1 hour ago <span class="abs">2026-11-24 11:00 UTC</span></time>`,
	"gate":                   `waiting for before gate <code>window</code>: outside &lt;window&gt;, retried <time datetime="2026-11-24T12:10:00Z">in 10 minutes <span class="abs">2026-11-24 12:10 UTC</span></time>`,
	"promote after":          `waiting for controller deployment <a href="/apps/controller/deployments/41">#41</a> to finish first`,
	"promote after unqueued": `waiting for controller to queue its promotion of <code>0123456</code>, until <time datetime="2026-11-24T14:00:00Z">in 2 hours <span class="abs">2026-11-24 14:00 UTC</span></time>`,
}

func TestAppQueueShowsWhatTheNextDeployWaitsFor(t *testing.T) {
	t.Parallel()

	for name, wait := range testWaits() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakes()
			d := deployment(12, core.StateQueued)
			f.queue.entries = []core.QueueEntry{{Position: 1, Deployment: d, EnqueuedAt: d.CreatedAt, AvailableAt: d.CreatedAt, WaitingFor: wait}}
			mux := newMux(t, f.options(io.Discard))

			rec := serve(t, mux, call{path: "/apps/blog", principal: &deployer})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d", rec.Code)
			}
			want := `<div class="app-note">` + wantWaitHTML[name] + `</div>`
			if body := rec.Body.String(); !strings.Contains(body, want) {
				t.Errorf("app page lacks %q:\n%s", want, body)
			}
			if len(f.queue.apps) != 0 || len(f.queue.appApps) != 1 {
				t.Errorf("queue reads = %q, with waits %q; want one read with waits", f.queue.apps, f.queue.appApps)
			}
		})
	}
}

func TestDeploymentPageShowsWhatAQueuedDeployWaitsFor(t *testing.T) {
	t.Parallel()

	for name, wait := range testWaits() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFakes()
			d := deployment(12, core.StateQueued)
			f.history.histories[d.ID] = store.DeploymentHistory{Deployment: d}
			f.queue.waits = map[core.DeploymentID]*core.QueueWait{d.ID: wait}
			mux := newMux(t, f.options(io.Discard))

			rec := serve(t, mux, call{path: "/apps/blog/deployments/12", principal: &deployer})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d", rec.Code)
			}
			want := `<dt>Waiting</dt><dd>` + wantWaitHTML[name] + `</dd>`
			if body := rec.Body.String(); !strings.Contains(body, want) {
				t.Errorf("deployment page lacks %q:\n%s", want, body)
			}
		})
	}
}

func TestDeploymentPageWithoutAWait(t *testing.T) {
	t.Parallel()

	f := newFakes()
	d := deployment(12, core.StateQueued)
	f.history.histories[d.ID] = store.DeploymentHistory{Deployment: d}
	mux := newMux(t, f.options(io.Discard))

	rec := serve(t, mux, call{path: "/apps/blog/deployments/12", principal: &deployer})
	if body := rec.Body.String(); rec.Code != http.StatusOK || strings.Contains(body, "<dt>Waiting</dt>") {
		t.Errorf("status = %d, body has a wait:\n%s", rec.Code, body)
	}
}
