package cli

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/gitops"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const promotedAutoRollbackConfig = promotedConfig + `    gates:
      after:
        - type: external
          name: e2e
    auto_rollback: true
`

func (s *engineServe) rollbackOfApp(app string, id core.DeploymentID) core.Deployment {
	s.t.Helper()
	deadline := time.Now().Add(engineWaitLimit)
	for {
		page, err := s.store.ListDeployments(s.t.Context(), store.DeploymentFilter{App: app, Kinds: []core.Kind{core.KindRollback}})
		if err != nil {
			s.t.Fatalf("ListDeployments: %v", err)
		}
		for _, d := range page.Items {
			if d.RollbackOfID != nil && *d.RollbackOfID == id {
				return d
			}
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("no rollback of deployment %d\n%s", id, s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *engineServe) awaitHeld(sha string) {
	s.t.Helper()
	deadline := time.Now().Add(engineWaitLimit)
	for {
		commits, err := s.store.TrackedCommits(s.t.Context(), "example-user/homelab", sha)
		if err != nil {
			s.t.Fatalf("TrackedCommits: %v", err)
		}
		if len(commits) == 1 && commits[0].ChecksState == core.ChecksSuccess {
			if !commits[0].Open() || commits[0].DeploymentID != nil {
				s.t.Fatalf("commit %s = %+v, want it held open without a deployment", sha, commits[0])
			}
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("commit %s was not evaluated: %+v\n%s", sha, commits, s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *engineServe) awaitContentBlocks(app string, n int) []core.Block {
	s.t.Helper()
	deadline := time.Now().Add(engineWaitLimit)
	for {
		blocks, err := s.store.ActiveContentBlocks(s.t.Context(), core.AppTarget(app))
		if err != nil {
			s.t.Fatalf("ActiveContentBlocks: %v", err)
		}
		if len(blocks) == n {
			return blocks
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("content blocks of %s = %+v, want %d\n%s", app, blocks, n, s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *engineServe) promoteThroughGate(sha, status string) core.Deployment {
	s.t.Helper()
	s.pushHomelab(sha)
	id := *s.awaitTracked("example-user/homelab", sha).DeploymentID
	if d := s.awaitState(id, core.StateVerifying, core.StateFailed); d.State != core.StateVerifying {
		s.t.Fatalf("deployment %d of %s is %s: %s\n%s", id, sha, d.State, d.FailureReason, s.stderr.String())
	}
	s.reportGate(id, "e2e", status, s.token(core.RoleReporter))
	return s.awaitState(id, core.StateSucceeded, core.StateFailed)
}

func TestEngineRollsBackAPromotedAppAndBlocksTheChange(t *testing.T) {
	t.Parallel()

	f := newEngineFixture(t)
	onboarded := f.homelab.Commit("main", "add ntfy", map[string]string{
		"kubernetes/apps/ntfy/Chart.yaml":  "version: 1.0.0\n",
		"kubernetes/apps/ntfy/values.yaml": "replicas: 1\n",
	})
	f.argo.Set(ntfyApplication("main", onboarded))
	s := startEngineServeWith(t, f, promotedAutoRollbackConfig)
	awaitBranch(t, f.homelab, "deploy/ntfy")
	f.argo.Set(ntfyApplication("deploy/ntfy", onboarded))
	followCtx, stopFollowing := context.WithCancel(t.Context())
	defer stopFollowing()
	followDeployBranch(followCtx, f, "deploy/ntfy")

	good := f.homelab.Commit("main", "bump ntfy to 1.1.0", map[string]string{"kubernetes/apps/ntfy/Chart.yaml": "version: 1.1.0\n"})
	first := s.promoteThroughGate(good, "passed")
	if first.State != core.StateSucceeded || first.ContentVersion == "" {
		t.Fatalf("first promotion = %s (%s) with content version %q, want succeeded with a version", first.State, first.FailureReason, first.ContentVersion)
	}
	goodTree, _ := f.homelab.Tree("deploy/ntfy")

	bad := f.homelab.Commit("main", "bump ntfy to 2.0.0", map[string]string{"kubernetes/apps/ntfy/Chart.yaml": "version: 2.0.0\n"})
	second := s.promoteThroughGate(bad, "failed")
	if second.State != core.StateFailed {
		t.Fatalf("second promotion = %s, want failed by its after gate", second.State)
	}
	rb := s.awaitState(s.rollbackOfApp("ntfy", second.ID).ID, core.StateSucceeded, core.StateFailed)
	if rb.State != core.StateSucceeded || !rb.Promoted() || rb.Commit.SHA != good || rb.Source != core.SourceSystem || rb.ContentVersion != first.ContentVersion {
		t.Fatalf("rollback = %+v, want succeeded back to %s\n%s", rb, good, s.stderr.String())
	}
	head, _ := f.homelab.BranchSHA("deploy/ntfy")
	if rb.PinCommitSHA != head || rb.ArgoCDRevision != head {
		t.Errorf("rollback waited for %s (revision %s), want the rollback commit %s", rb.PinCommitSHA, rb.ArgoCDRevision, head)
	}
	if tree, _ := f.homelab.Tree("deploy/ntfy"); !maps.Equal(tree, goodTree) {
		t.Errorf("deploy/ntfy tree after the rollback = %v, want %v", tree, goodTree)
	}
	commits := f.homelab.Commits("deploy/ntfy")
	trailers := gitops.ParseMessage(commits[0].Message)
	badCommit := core.Commit{Repository: "example-user/homelab", SHA: bad}
	if !strings.HasPrefix(commits[0].Message, "rollback(ntfy): example-user/homelab@"+good[:12]) || trailers.Kind != core.KindRollback ||
		trailers.RollbackOf != second.ID || len(trailers.BlockCommits) != 1 || trailers.BlockCommits[0] != badCommit {
		t.Errorf("rollback commit message = %q", commits[0].Message)
	}
	blocks, err := s.store.ActiveContentBlocks(t.Context(), core.AppTarget("ntfy"))
	if err != nil || len(blocks) != 1 || blocks[0].Commit.SHA != bad || len(blocks[0].Files) != 1 || blocks[0].Files[0].Path != "kubernetes/apps/ntfy/Chart.yaml" ||
		blocks[0].BlockCommitSHA != head {
		t.Fatalf("content blocks = %+v, %v; want the chart bump of %s mirrored in %s", blocks, err, bad, head)
	}

	unrelated := f.homelab.Commit("main", "scale ntfy", map[string]string{"kubernetes/apps/ntfy/values.yaml": "replicas: 2\n"})
	s.pushHomelab(unrelated)
	s.awaitHeld(unrelated)
	s.stop()

	s = startEngineServeWith(t, f, promotedAutoRollbackConfig)
	restored := s.awaitContentBlocks("ntfy", 1)
	if restored[0].Commit.SHA != bad || restored[0].CreatedBy != "system:doorstep" || restored[0].BlockCommitSHA != head ||
		len(restored[0].Files) != 1 || restored[0].Files[0] != blocks[0].Files[0] {
		t.Fatalf("restored blocks = %+v, want the block of %s rebuilt from %s", restored, bad, head)
	}
	again := f.homelab.Commit("main", "scale ntfy again", map[string]string{"kubernetes/apps/ntfy/values.yaml": "replicas: 3\n"})
	s.pushHomelab(again)
	s.awaitHeld(again)

	fixed := f.homelab.Commit("main", "bump ntfy to 2.0.1", map[string]string{"kubernetes/apps/ntfy/Chart.yaml": "version: 2.0.1\n"})
	third := s.promoteThroughGate(fixed, "passed")
	if third.State != core.StateSucceeded {
		t.Fatalf("fix = %s (%s), want promoted", third.State, third.FailureReason)
	}
	tree, _ := f.homelab.Tree("deploy/ntfy")
	if tree["kubernetes/apps/ntfy/Chart.yaml"] != "version: 2.0.1\n" || tree["kubernetes/apps/ntfy/values.yaml"] != "replicas: 3\n" {
		t.Errorf("deploy/ntfy tree after the fix = %v", tree)
	}
	s.stop()
}
