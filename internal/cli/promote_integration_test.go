package cli

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd/argocdtest"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

const promotedConfig = `
apps:
  - name: ntfy
    source:
      repo: example-user/homelab
      required_checks: [lint]
      deployments: false
    promote:
      paths: [kubernetes/apps/ntfy]
`

func ntfyApplication(revision, synced string) argocdtest.Application {
	app := argocdtest.Synced("argocd", "ntfy", engineHomelabURL, synced)
	app.SourceSpecs = []argocdtest.Source{{RepoURL: engineHomelabURL, Path: "kubernetes/apps/ntfy", TargetRevision: revision}}
	app.Revisions = []string{synced}
	app.Operation.Revisions = []string{synced}
	return app
}

func (s *engineServe) pushHomelab(sha string) {
	s.t.Helper()
	s.fixture.github.SetCheckRuns("example-user", "homelab", sha, githubtest.CheckRun{ID: 1, Name: "lint", Status: "completed", Conclusion: "success"})
	body := `{"ref":"refs/heads/main","after":"` + sha + `","repository":{"full_name":"example-user/homelab"},"sender":{"login":"renovate"}}`
	if code, resp := postPush(s.t, "http://"+s.addr+"/webhooks/github", "delivery-"+sha, intakeTestSecret, body); code != http.StatusOK {
		s.t.Fatalf("push %s = %d %s", sha, code, resp)
	}
}

func (s *engineServe) awaitTracked(sha string) core.TrackedCommit {
	s.t.Helper()
	deadline := time.Now().Add(engineWaitLimit)
	for {
		commits, err := s.store.TrackedCommits(s.t.Context(), "example-user/homelab", sha)
		if err != nil {
			s.t.Fatalf("TrackedCommits: %v", err)
		}
		if len(commits) == 1 && commits[0].DeploymentID != nil {
			return commits[0]
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("commit %s was not enqueued: %+v\n%s", sha, commits, s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

const ntfyDeployBranch = "deploy/ntfy"

func awaitNtfyDeployBranch(t *testing.T, repo *githubtest.Repo) string {
	t.Helper()
	branch := ntfyDeployBranch
	deadline := time.Now().Add(engineWaitLimit)
	for {
		if sha, ok := repo.BranchSHA(branch); ok {
			return sha
		}
		if time.Now().After(deadline) {
			t.Fatalf("branch %s was not created", branch)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func followNtfyDeployBranch(ctx context.Context, f *engineFixture) {
	branch := ntfyDeployBranch
	last, _ := f.homelab.BranchSHA(branch)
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
				f.argo.Set(ntfyApplication(branch, sha))
			}
		}
	}()
}

func TestEnginePromotesMergesThroughTheDeployBranch(t *testing.T) {
	t.Parallel()

	f := newEngineFixture(t)
	onboarded := f.homelab.Commit("main", "add ntfy", map[string]string{
		".github/workflows/ci.yaml":     "on: push\n",
		"kubernetes/apps/ntfy/app.yaml": "image: binwiederhier/ntfy:v2.33.0\n",
	})
	f.argo.Set(ntfyApplication("main", onboarded))
	s := startEngineServeWith(t, f, promotedConfig)

	if got := awaitNtfyDeployBranch(t, f.homelab); got != onboarded {
		t.Fatalf("deploy/ntfy created at %s, want the synced main commit %s", got, onboarded)
	}
	f.argo.Set(ntfyApplication("deploy/ntfy", onboarded))
	followCtx, stopFollowing := context.WithCancel(t.Context())
	defer stopFollowing()
	followNtfyDeployBranch(followCtx, f)

	unrelated := f.homelab.Commit("main", "bump grafana", map[string]string{"kubernetes/apps/grafana/values.yaml": "tag: 13\n"})
	s.pushHomelab(unrelated)

	bump := f.homelab.Commit("main", "bump ntfy", map[string]string{
		".github/workflows/ci.yaml":     "on: pull_request\n",
		"kubernetes/apps/ntfy/app.yaml": "image: binwiederhier/ntfy:v2.34.0\n",
	})
	f.homelab.AddPull(githubtest.PullRequest{Title: "bump ntfy", Head: "renovate/ntfy", Base: "main", Merged: true, MergeCommitSHA: bump})
	s.pushHomelab(bump)
	tracked := s.awaitTracked(bump)
	d := s.awaitState(*tracked.DeploymentID, core.StateSucceeded, core.StateFailed)
	if d.State != core.StateSucceeded {
		t.Fatalf("deployment %d is %s: %s\n%s", d.ID, d.State, d.FailureReason, s.stderr.String())
	}
	if commits, _ := s.store.TrackedCommits(t.Context(), "example-user/homelab", unrelated); len(commits) != 0 {
		t.Errorf("tracked the unrelated merge: %+v", commits)
	}

	head, _ := f.homelab.BranchSHA("deploy/ntfy")
	if !d.Promoted() || d.PinCommitSHA != head || d.GitOpsRepository != "example-user/homelab" || d.ArgoCDRevision != head {
		t.Errorf("deployment = image %+v pin %s repo %s revision %s, want the promotion commit %s", d.Image, d.PinCommitSHA, d.GitOpsRepository, d.ArgoCDRevision, head)
	}
	tree, _ := f.homelab.Tree("deploy/ntfy")
	want, _ := f.homelab.Tree(bump)
	want[".github/workflows/ci.yaml"] = "on: push\n"
	if !maps.Equal(tree, want) {
		t.Errorf("deploy/ntfy tree = %v, want the tree of %s with the onboarded workflows %v", tree, bump, want)
	}
	commits := f.homelab.Commits("deploy/ntfy")
	if len(commits) < 2 || commits[0].Parents[0] != onboarded {
		t.Fatalf("deploy/ntfy history = %+v, want one promotion on top of %s", commits, onboarded)
	}
	trailers := gitops.ParseMessage(commits[0].Message)
	if !strings.HasPrefix(commits[0].Message, "promote(ntfy): example-user/homelab@"+bump[:12]) ||
		trailers.App != "ntfy" || trailers.Deployment != d.ID || trailers.AppCommit != (core.Commit{Repository: "example-user/homelab", SHA: bump}) {
		t.Errorf("promotion commit message = %q", commits[0].Message)
	}
	if got := s.transitions(d.ID); !slices.Equal(got, []core.State{core.StateQueued, core.StateResolving, core.StatePinning, core.StateSyncing, core.StateVerifying, core.StateSucceeded}) {
		t.Errorf("transitions = %v", got)
	}

	docs := f.homelab.Commit("main", "document ntfy", map[string]string{"kubernetes/apps/ntfy/README.md": "# ntfy\n"})
	s.pushHomelab(docs)
	time.Sleep(200 * time.Millisecond)
	if commits, _ := s.store.TrackedCommits(t.Context(), "example-user/homelab", docs); len(commits) != 0 {
		t.Errorf("tracked a documentation-only merge: %+v", commits)
	}

	if code, body := s.getAuthorized("/api/v1/deployments/" + strconv.FormatInt(int64(d.ID), 10)); code != http.StatusOK ||
		!strings.Contains(body, `"pull_request":{"number":1,"url":"https://github.test/example-user/homelab/pull/1"}`) {
		t.Errorf("GET deployment %d = %d %s, want the merged pull request", d.ID, code, body)
	}
	pending := f.homelab.Commit("main", "bump ntfy again", map[string]string{
		"kubernetes/apps/ntfy/app.yaml":       "image: binwiederhier/ntfy:v2.35.0\n",
		"kubernetes/apps/ntfy/CHANGELOG.md":   "v2.35.0\n",
		"kubernetes/apps/grafana/values.yaml": "tag: 14\n",
	})
	code, body := s.getAuthorized("/api/v1/apps/ntfy/pending")
	var got struct {
		DeployBranch string `json:"deploy_branch"`
		Carries      struct {
			SHA string `json:"sha"`
		} `json:"carries"`
		MainHead  string   `json:"main_head"`
		Files     []string `json:"files"`
		Truncated bool     `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || code != http.StatusOK {
		t.Fatalf("GET pending = %d %s (%v)", code, body, err)
	}
	if got.DeployBranch != "deploy/ntfy" || got.Carries.SHA != bump || got.MainHead != pending ||
		!slices.Equal(got.Files, []string{"kubernetes/apps/ntfy/app.yaml"}) || got.Truncated {
		t.Errorf("pending = %+v, want app.yaml between %s and %s", got, bump, pending)
	}
	s.stop()
}
