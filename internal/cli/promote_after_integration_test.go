package cli

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd/argocdtest"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const promoteAfterConfig = `
apps:
  - name: workers
    source:
      repo: example-user/homelab
      required_checks: [lint]
      deployments: false
    promote:
      paths: [kubernetes/apps/workers]
      after: [controller]
  - name: controller
    source:
      repo: example-user/homelab
      required_checks: [lint]
      deployments: false
    promote:
      paths: [kubernetes/apps/controller]
`

func promotedApplication(name, revision, synced string) argocdtest.Application {
	app := argocdtest.Synced("argocd", name, engineHomelabURL, synced)
	app.SourceSpecs = []argocdtest.Source{{RepoURL: engineHomelabURL, Path: "kubernetes/apps/" + name, TargetRevision: revision}}
	app.Revisions = []string{synced}
	app.Operation.Revisions = []string{synced}
	return app
}

func (f *engineFixture) followDeployBranch(ctx context.Context, app string) {
	branch, last := "deploy/"+app, ""
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if sha, ok := f.homelab.BranchSHA(branch); ok && sha != last {
				last = sha
				f.argo.Set(promotedApplication(app, branch, sha))
			}
		}
	}()
}

func (s *engineServe) awaitPromotions(sha string, apps ...string) map[string]core.DeploymentID {
	s.t.Helper()
	deadline := time.Now().Add(engineWaitLimit)
	for {
		commits, err := s.store.TrackedCommits(s.t.Context(), "example-user/homelab", sha)
		if err != nil {
			s.t.Fatalf("TrackedCommits: %v", err)
		}
		ids := map[string]core.DeploymentID{}
		for _, c := range commits {
			if c.DeploymentID != nil {
				ids[c.Target.App] = *c.DeploymentID
			}
		}
		if len(ids) == len(apps) {
			return ids
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("commit %s was not enqueued for %v: %+v\n%s", sha, apps, commits, s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *engineServe) awaitQueueWait(app, want string) {
	s.t.Helper()
	deadline := time.Now().Add(engineWaitLimit)
	for {
		code, body := s.getAuthorized("/api/v1/apps/" + app + "/queue")
		if code == http.StatusOK && strings.Contains(body, want) {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("queue of %s = %d %s, want %s", app, code, body, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (s *engineServe) cancelDeployment(id core.DeploymentID) {
	s.t.Helper()
	url := "http://" + s.addr + "/api/v1/deployments/" + strconv.FormatInt(int64(id), 10) + "/cancel"
	req, err := http.NewRequestWithContext(s.t.Context(), http.MethodPost, url, strings.NewReader(`{"reason":"bad chart"}`))
	if err != nil {
		s.t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token(core.RoleDeployer))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("POST %s: %v", url, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("POST %s = %d %s", url, resp.StatusCode, body)
	}
}

func TestEnginePromotesADependentAfterTheAppItNames(t *testing.T) {
	t.Parallel()

	f := newEngineFixture(t)
	onboarded := f.homelab.Commit("main", "add controller and workers", map[string]string{
		"kubernetes/apps/controller/app.yaml": "version: 1.4.0\n",
		"kubernetes/apps/workers/app.yaml":    "apiVersion: example.com/v1.4\n",
	})
	for _, app := range []string{"controller", "workers"} {
		f.argo.Set(promotedApplication(app, "main", onboarded))
	}
	s := startEngineServeWith(t, f, promoteAfterConfig)
	for _, app := range []string{"controller", "workers"} {
		deadline := time.Now().Add(engineWaitLimit)
		for {
			if _, ok := f.homelab.BranchSHA("deploy/" + app); ok {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("deploy/%s was not created\n%s", app, s.stderr.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
		f.argo.Set(promotedApplication(app, "deploy/"+app, onboarded))
	}
	workersCtx, stopWorkers := context.WithCancel(t.Context())
	defer stopWorkers()
	f.followDeployBranch(workersCtx, "workers")

	bump := f.homelab.Commit("main", "upgrade controller and workers to 1.5", map[string]string{
		"kubernetes/apps/controller/app.yaml": "version: 1.5.0\n",
		"kubernetes/apps/workers/app.yaml":    "apiVersion: example.com/v1.5\n",
	})
	s.pushHomelab(bump)
	ids := s.awaitPromotions(bump, "controller", "workers")
	s.awaitState(ids["controller"], core.StateSyncing)
	s.awaitQueueWait("workers", `"reason":"promote_after"`)

	s.stop()
	restarted := s.startReplica(nil)
	restarted.tokens = s.tokens
	restarted.awaitQueueWait("workers", `"deployment_id":`+strconv.FormatInt(int64(ids["controller"]), 10))
	if d := restarted.awaitState(ids["workers"], core.StateQueued); d.StartedAt != nil {
		t.Fatalf("workers started before controller finished: %+v", d)
	}

	controllerCtx, stopController := context.WithCancel(t.Context())
	f.followDeployBranch(controllerCtx, "controller")
	controller := restarted.awaitState(ids["controller"], core.StateSucceeded, core.StateFailed)
	workers := restarted.awaitState(ids["workers"], core.StateSucceeded, core.StateFailed)
	if controller.State != core.StateSucceeded || workers.State != core.StateSucceeded {
		t.Fatalf("controller %s %q, workers %s %q; want both succeeded\n%s", controller.State, controller.FailureReason, workers.State, workers.FailureReason, restarted.stderr.String())
	}
	if workers.StartedAt == nil || controller.FinishedAt == nil || workers.StartedAt.Before(*controller.FinishedAt) {
		t.Errorf("workers started at %v, controller finished at %v; want workers after controller", workers.StartedAt, controller.FinishedAt)
	}
	stopController()

	broken := f.homelab.Commit("main", "upgrade controller and workers to 1.6", map[string]string{
		"kubernetes/apps/controller/app.yaml": "version: 1.6.0\n",
		"kubernetes/apps/workers/app.yaml":    "apiVersion: example.com/v1.6\n",
	})
	restarted.pushHomelab(broken)
	ids = restarted.awaitPromotions(broken, "controller", "workers")
	restarted.awaitState(ids["controller"], core.StateSyncing)
	restarted.awaitQueueWait("workers", `"reason":"promote_after"`)
	workersHead, _ := f.homelab.BranchSHA("deploy/workers")
	restarted.cancelDeployment(ids["controller"])
	cancelled := restarted.awaitState(ids["controller"], core.StateCancelled)

	workers = restarted.awaitState(ids["workers"], core.StateFailed, core.StateSucceeded)
	if workers.State != core.StateFailed || !strings.Contains(workers.FailureReason, "controller deployment "+cancelled.Number.Ref()) ||
		!strings.Contains(workers.FailureReason, "cancelled") || !strings.Contains(workers.FailureReason, "promote.after") {
		t.Fatalf("workers = %s %q, want failed naming the cancelled controller deployment", workers.State, workers.FailureReason)
	}
	if head, _ := f.homelab.BranchSHA("deploy/workers"); head != workersHead {
		t.Errorf("deploy/workers moved to %s after the refusal, want it left at %s", head, workersHead)
	}
	if rollbacks, err := restarted.store.ListDeployments(t.Context(), store.DeploymentFilter{App: "workers", Kinds: []core.Kind{core.KindRollback}}); err != nil || len(rollbacks.Items) != 0 {
		t.Errorf("rollbacks of workers = %+v, %v; want none", rollbacks.Items, err)
	}
	restarted.stop()
}
