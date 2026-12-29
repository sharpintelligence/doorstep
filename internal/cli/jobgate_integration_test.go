package cli

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd/argocdtest"
	"github.com/sharpintelligence/doorstep/internal/core"
)

const jobGateEngineConfig = `
notifications:
  - name: hooks
    type: webhook
    url_env: TEST_HOOK_URL
apps:
  - name: blog
    source:
      repo: example-user/blog
      required_checks: [test]
      deployments: false
    image:
      repository: ghcr.io/example-user/blog
    gitops:
      repo: example-user/homelab
      path: apps/blog
    gates:
      after:
        - type: job
          name: smoke
          job: {namespace: blog, name: smoke}
    notify: [hooks]
`

type hookRun struct {
	f       *engineFixture
	started time.Time
}

func (r hookRun) sync(operation, revision, phase string) argocdtest.Application {
	app := syncedTo(revision)
	app.ReconciledAt = r.started.Add(2 * time.Minute)
	app.Operation = &argocdtest.Operation{Phase: phase, Revision: operation, StartedAt: r.started, FinishedAt: r.started.Add(time.Minute)}
	return app
}

func (r hookRun) job(condition string) {
	status := map[string]any{"active": 1}
	if condition != "" {
		status = map[string]any{"conditions": []map[string]any{{"type": condition, "status": "True", "reason": "SmokeTest"}}}
	}
	r.f.argo.SetHookJob("blog", "smoke", r.started.Add(30*time.Second), status)
}

func (f *engineFixture) unrelated(message string) string {
	return f.homelab.Commit("main", message, map[string]string{"apps/wiki/notes.md": message + "\n"})
}

func startJobGateDeploy(t *testing.T) (*engineFixture, *engineServe, core.Deployment, hookRun) {
	t.Helper()
	f := newEngineFixture(t)
	s := startEngineServeWith(t, f, jobGateEngineConfig)
	id, _ := s.push(strings.Repeat("a", 40))
	return f, s, s.awaitState(id, core.StateSyncing), hookRun{f: f, started: time.Now().Add(-10 * time.Minute).Truncate(time.Second)}
}

func TestEngineJudgesTheHookAfterTheBranchMoved(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		apply      func(f *engineFixture, run hookRun, pin string)
		want       core.State
		wantReason string
	}{
		{
			name: "one unrelated commit after the sync",
			apply: func(f *engineFixture, run hookRun, pin string) {
				run.job("Complete")
				f.argo.Set(run.sync(pin, f.unrelated("one"), core.OperationSucceeded))
			},
			want: core.StateSucceeded,
		},
		{
			name: "several unrelated commits around the sync",
			apply: func(f *engineFixture, run hookRun, _ string) {
				f.unrelated("one")
				synced := f.unrelated("two")
				f.unrelated("three")
				run.job("Complete")
				f.argo.Set(run.sync(synced, f.unrelated("four"), core.OperationSucceeded))
			},
			want: core.StateSucceeded,
		},
		{
			name: "a failed hook",
			apply: func(f *engineFixture, run hookRun, pin string) {
				run.job("Failed")
				f.argo.Set(run.sync(pin, f.unrelated("one"), core.OperationFailed))
			},
			want: core.StateFailed, wantReason: "Job blog/smoke failed: SmokeTest",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f, s, d, run := startJobGateDeploy(t)
			tt.apply(f, run, d.PinCommitSHA)
			d = s.awaitState(d.ID, core.StateSucceeded, core.StateFailed)
			if d.State != tt.want || !strings.Contains(d.FailureReason, tt.wantReason) {
				t.Fatalf("deployment = %s %q, want %s %q", d.State, d.FailureReason, tt.want, tt.wantReason)
			}
			s.stop()
		})
	}
}

func TestEngineKeepsWaitingWhenTheHookRanForAnotherVersion(t *testing.T) {
	t.Parallel()

	f, s, d, run := startJobGateDeploy(t)
	pinned, _ := f.homelab.File("main", enginePinFile)
	reverted := f.homelab.Commit("main", "roll back by hand", map[string]string{enginePinFile: "images: []\n"})
	f.homelab.Commit("main", "pin again", map[string]string{enginePinFile: pinned})
	run.job("Complete")
	f.argo.Set(run.sync(reverted, f.unrelated("one"), core.OperationSucceeded))

	s.awaitState(d.ID, core.StateVerifying, core.StateSucceeded, core.StateFailed)
	deadline := time.Now().Add(engineWaitLimit)
	for {
		h, err := s.store.GetDeploymentHistory(t.Context(), d.ID)
		if err != nil {
			t.Fatalf("GetDeploymentHistory: %v", err)
		}
		if i := slices.IndexFunc(h.Gates, func(r core.GateResult) bool { return r.Name == "smoke" && r.Message != "" }); i >= 0 {
			if got := h.Gates[i]; got.Status != core.GatePending || !strings.Contains(got.Message, "cannot be tied to this deploy") {
				t.Fatalf("job gate = %s %q, want pending", got.Status, got.Message)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the job gate was never evaluated: %s", s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.stop()
}

func TestEngineJudgesTheHookAfterARestartMidGate(t *testing.T) {
	t.Parallel()

	f, old, d, run := startJobGateDeploy(t)
	run.job("")
	f.argo.Set(run.sync(d.PinCommitSHA, d.PinCommitSHA, core.OperationSucceeded))
	old.awaitState(d.ID, core.StateVerifying)

	replacement := old.startReplica(nil)
	old.stop()
	f.argo.Set(run.sync(d.PinCommitSHA, f.unrelated("one"), core.OperationSucceeded))
	run.job("Complete")
	if d = replacement.awaitState(d.ID, core.StateSucceeded, core.StateFailed); d.State != core.StateSucceeded {
		t.Fatalf("deployment = %s %q, want succeeded", d.State, d.FailureReason)
	}
	replacement.stop()
}
