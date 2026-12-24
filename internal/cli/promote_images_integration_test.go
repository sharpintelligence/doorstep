package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

const promotedImagesConfig = `
apps:
  - name: ntfy
    source:
      repo: example-user/homelab
      required_checks: [lint]
      deployments: false
    promote:
      paths: [kubernetes/apps/ntfy]
      images:
        - repository: ghcr.io/example-user/ntfy
          paths: [images/ntfy]
          pin:
            path: kubernetes/apps/ntfy
          resolve_timeout: 5m
    gates:
      after:
        - type: external
          name: e2e
    auto_rollback: true
`

func ntfyKustomization(image, digest string) string {
	return "resources:\n  - deployment.yaml\nimages:\n  - name: " + image + "\n    digest: " + digest + "\n"
}

func TestEnginePinsImagesBuiltInTheGitOpsRepository(t *testing.T) {
	t.Parallel()

	f := newEngineFixture(t)
	image := f.registry.Repo("example-user/ntfy")
	initial := f.registry.Push("example-user/ntfy", "initial")
	onboarded := f.homelab.Commit("main", "add ntfy", map[string]string{
		"images/ntfy/Dockerfile":                  "FROM scratch\n",
		"kubernetes/apps/ntfy/kustomization.yaml": ntfyKustomization(image, initial),
		"kubernetes/apps/ntfy/deployment.yaml":    "kind: Deployment\n",
	})
	f.argo.Set(ntfyApplication("main", onboarded))
	s := startEngineServeWith(t, f, promotedImagesConfig)
	awaitNtfyDeployBranch(t, f.homelab)
	f.argo.Set(ntfyApplication("deploy/ntfy", onboarded))
	followCtx, stopFollowing := context.WithCancel(t.Context())
	defer stopFollowing()
	followNtfyDeployBranch(followCtx, f)

	good := f.homelab.Commit("main", "bump ntfy's base image", map[string]string{"images/ntfy/Dockerfile": "FROM busybox:1.37\n"})
	built := f.registry.Push("example-user/ntfy", good)
	first := s.promoteThroughGate(good, "passed")
	if first.State != core.StateSucceeded {
		t.Fatalf("first promotion = %s (%s)\n%s", first.State, first.FailureReason, s.stderr.String())
	}
	if tree, _ := f.homelab.Tree("deploy/ntfy"); tree["kubernetes/apps/ntfy/kustomization.yaml"] != ntfyKustomization(image, built) {
		t.Fatalf("deploy/ntfy pins %q, want %s", tree["kubernetes/apps/ntfy/kustomization.yaml"], built)
	}
	mirror := awaitMainPin(t, f, image, built)
	s.pushHomelab(mirror)
	time.Sleep(200 * time.Millisecond)
	if commits, _ := s.store.TrackedCommits(t.Context(), "example-user/homelab", mirror); len(commits) != 0 {
		t.Errorf("tracked doorstep's own pin on main: %+v", commits)
	}
	trailers := gitops.ParseMessage(f.homelab.Commits("main")[0].Message)
	if trailers.App != "ntfy" || trailers.Deployment != first.ID || string(trailers.Digest) != built {
		t.Errorf("pin commit on main has trailers %+v", trailers)
	}

	scale := f.homelab.Commit("main", "scale ntfy", map[string]string{"kubernetes/apps/ntfy/deployment.yaml": "kind: Deployment\nreplicas: 2\n"})
	requests := f.registry.Requests()
	second := s.promoteThroughGate(scale, "passed")
	if second.State != core.StateSucceeded {
		t.Fatalf("manifest promotion = %s (%s)", second.State, second.FailureReason)
	}
	if got := f.registry.Requests(); got != requests {
		t.Errorf("a manifest-only promotion made %d registry requests, want none", got-requests)
	}
	tree, _ := f.homelab.Tree("deploy/ntfy")
	if tree["kubernetes/apps/ntfy/kustomization.yaml"] != ntfyKustomization(image, built) || !strings.Contains(tree["kubernetes/apps/ntfy/deployment.yaml"], "replicas: 2") {
		t.Errorf("deploy/ntfy after the manifest change = %v", tree)
	}

	bad := f.homelab.Commit("main", "bump ntfy's base image again", map[string]string{"images/ntfy/Dockerfile": "FROM busybox:1.38\n"})
	broken := f.registry.Push("example-user/ntfy", bad)
	third := s.promoteThroughGate(bad, "failed")
	if third.State != core.StateFailed {
		t.Fatalf("third promotion = %s, want failed by its after gate", third.State)
	}
	if mainPin, _ := f.homelab.File("main", "kubernetes/apps/ntfy/kustomization.yaml"); !strings.Contains(mainPin, broken) {
		t.Errorf("main pins %q after the failed promotion, want %s", mainPin, broken)
	}
	rb := s.awaitState(s.rollbackOfApp("ntfy", third.ID).ID, core.StateSucceeded, core.StateFailed)
	if rb.State != core.StateSucceeded || rb.Commit.SHA != scale {
		t.Fatalf("rollback = %s (%s) to %s, want succeeded back to %s\n%s", rb.State, rb.FailureReason, rb.Commit.SHA, scale, s.stderr.String())
	}
	if tree, _ := f.homelab.Tree("deploy/ntfy"); tree["kubernetes/apps/ntfy/kustomization.yaml"] != ntfyKustomization(image, built) || tree["images/ntfy/Dockerfile"] != "FROM busybox:1.37\n" {
		t.Errorf("deploy/ntfy after the rollback = %v, want the image built from %s", tree, good)
	}
	awaitMainPin(t, f, image, built)

	unrelated := f.homelab.Commit("main", "scale ntfy again", map[string]string{"kubernetes/apps/ntfy/deployment.yaml": "kind: Deployment\nreplicas: 3\n"})
	s.pushHomelab(unrelated)
	time.Sleep(200 * time.Millisecond)
	if commits, _ := s.store.TrackedCommits(t.Context(), "example-user/homelab", unrelated); len(commits) != 1 || commits[0].DeploymentID != nil {
		t.Errorf("a merge beside the blocked image change = %+v, want it tracked and held", commits)
	}
	s.stop()
}

func awaitMainPin(t *testing.T, f *engineFixture, image, digest string) string {
	t.Helper()
	deadline := time.Now().Add(engineWaitLimit)
	for {
		if content, _ := f.homelab.File("main", "kubernetes/apps/ntfy/kustomization.yaml"); strings.Contains(content, digest) {
			sha, _ := f.homelab.BranchSHA("main")
			return sha
		}
		if time.Now().After(deadline) {
			content, _ := f.homelab.File("main", "kubernetes/apps/ntfy/kustomization.yaml")
			t.Fatalf("main pins %q, want %s@%s", content, image, digest)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
