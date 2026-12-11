package cli

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/gitops"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const (
	checkSyncedConfig = `
apps:
  - name: datastore
    source:
      repo: example-user/homelab
      required_checks: [lint]
      deployments: false
    promote:
      paths: [compose/datastore]
      sync:
        check: converge / apply
    auto_rollback: true
`
	datastoreCompose = "compose/datastore/compose.yml"
	applyCheck       = "converge / apply"
)

func convergeDeployBranch(ctx context.Context, f *engineFixture, branch string) {
	var last string
	var id int64
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			sha, ok := f.homelab.BranchSHA(branch)
			if !ok || sha == last {
				continue
			}
			last = sha
			if gitops.ParseMessage(f.homelab.Commits(sha)[0].Message).AppCommit.SHA == "" {
				continue
			}
			conclusion := "success"
			if content, _ := f.homelab.File(sha, datastoreCompose); strings.Contains(content, "broken") {
				conclusion = "failure"
			}
			started := time.Now().UTC().Format(time.RFC3339)
			id += 2
			f.github.SetCheckRuns("example-user", "homelab", sha,
				githubtest.CheckRun{ID: id - 1, Name: applyCheck, Status: "completed", Conclusion: "cancelled", StartedAt: started, AppSlug: "github-actions"},
				githubtest.CheckRun{ID: id, Name: applyCheck, Status: "completed", Conclusion: conclusion, StartedAt: started, AppSlug: "github-actions"},
				githubtest.CheckRun{ID: id + 1000, Name: applyCheck, Status: "completed", Conclusion: "success", StartedAt: started, AppSlug: "another-ci"},
			)
		}
	}()
}

func TestEnginePromotesACheckSyncedAppWithoutAnApplication(t *testing.T) {
	t.Parallel()

	f := newEngineFixture(t)
	onboarded := f.homelab.Commit("main", "add datastore", map[string]string{
		".github/workflows/converge.yaml": "on: push\n",
		datastoreCompose:                  "image: datastore:1\n",
	})
	s := startEngineServeWith(t, f, checkSyncedConfig)

	branch := "deploy/datastore"
	deadline := time.Now().Add(engineWaitLimit)
	for {
		if sha, ok := f.homelab.BranchSHA(branch); ok {
			if sha != onboarded {
				t.Fatalf("%s created at %s, want the head of main %s", branch, sha, onboarded)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was not created\n%s", branch, s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	convergeDeployBranch(ctx, f, branch)

	good := f.homelab.Commit("main", "bump datastore", map[string]string{datastoreCompose: "image: datastore:2\n"})
	s.pushHomelab(good)
	first := s.awaitState(*s.awaitTracked(good).DeploymentID, core.StateSucceeded, core.StateFailed)
	head, _ := f.homelab.BranchSHA(branch)
	if first.State != core.StateSucceeded || first.PinCommitSHA != head || first.ArgoCDRevision != "" {
		t.Fatalf("first deployment = %s %q pin %s revision %q, want succeeded at the promotion commit %s\n%s",
			first.State, first.FailureReason, first.PinCommitSHA, first.ArgoCDRevision, head, s.stderr.String())
	}

	bad := f.homelab.Commit("main", "bump datastore again", map[string]string{datastoreCompose: "image: datastore:3 broken\n"})
	s.pushHomelab(bad)
	second := s.awaitState(*s.awaitTracked(bad).DeploymentID, core.StateSucceeded, core.StateFailed)
	if second.State != core.StateFailed || !strings.Contains(second.FailureReason, "the apply check run failed (check_run_failed)") {
		t.Fatalf("second deployment = %s %q, want failed by its apply check run", second.State, second.FailureReason)
	}
	events := s.events(second.ID)
	var data struct {
		SyncReason       core.SyncFailureReason `json:"sync_reason"`
		Decision         string                 `json:"decision"`
		RollbackEligible bool                   `json:"rollback_eligible"`
		Attempts         int                    `json:"attempts"`
	}
	if err := json.Unmarshal(events[len(events)-1].Data, &data); err != nil || data.SyncReason != core.SyncReasonCheckRunFailed ||
		data.Decision != "version_caused" || !data.RollbackEligible || data.Attempts != 1 {
		t.Errorf("failed event = %s (%v), want a version-caused, eligible failure after one attempt", events[len(events)-1].Data, err)
	}

	var rollback core.Deployment
	for rollback.ID == 0 {
		page, err := s.store.ListDeployments(t.Context(), store.DeploymentFilter{App: "datastore", Kinds: []core.Kind{core.KindRollback}})
		if err != nil {
			t.Fatalf("ListDeployments: %v", err)
		}
		for _, d := range page.Items {
			if d.RollbackOfID != nil && *d.RollbackOfID == second.ID {
				rollback = d
			}
		}
		if time.Now().After(deadline.Add(engineWaitLimit)) {
			t.Fatalf("no rollback of deployment %d\n%s", second.ID, s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	rollback = s.awaitState(rollback.ID, core.StateSucceeded, core.StateFailed)
	head, _ = f.homelab.BranchSHA(branch)
	if rollback.State != core.StateSucceeded || rollback.PinCommitSHA != head || rollback.Commit.SHA != good {
		t.Fatalf("rollback = %s %q pin %s commit %s, want succeeded at %s carrying %s", rollback.State, rollback.FailureReason, rollback.PinCommitSHA, rollback.Commit.SHA, head, good)
	}
	if content, _ := f.homelab.File(branch, datastoreCompose); content != "image: datastore:2\n" {
		t.Errorf("%s after the rollback holds %q, want the good version", branch, content)
	}
	if got := s.transitions(rollback.ID); !slices.Equal(got, []core.State{core.StateQueued, core.StateResolving, core.StatePinning, core.StateSyncing, core.StateVerifying, core.StateSucceeded}) {
		t.Errorf("rollback transitions = %v", got)
	}
	s.stop()
}
