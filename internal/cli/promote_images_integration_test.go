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

const promotedSharedFilesConfig = `
apps:
  - name: ntfy
    source:
      repo: example-user/homelab
      required_checks: [lint]
      deployments: false
    promote:
      paths: [kubernetes/apps/ntfy]
      images:
        - repository: ghcr.io/example-user/api
          paths: [images/api]
          pin:
            path: kubernetes/apps/ntfy
        - repository: ghcr.io/example-user/web
          paths: [images/web]
          pin:
            path: kubernetes/apps/ntfy
        - repository: ghcr.io/example-user/runner
          paths: [images/runner]
          pins:
            - path: kubernetes/apps/ntfy
              yaml: {file: runner.yaml, path: template.spec.containers.0.image, format: reference}
            - path: kubernetes/apps/ntfy
              yaml: {file: docker.yaml, path: template.spec.initContainers.0.image, format: reference}
            - path: kubernetes/apps/ntfy
              yaml: {file: docker.yaml, path: template.spec.containers.0.image, format: reference}
`

func sharedKustomization(api, apiDigest, web, webDigest string) string {
	return "resources:\n  - deployment.yaml\nimages:\n  - name: " + api + "\n    digest: " + apiDigest + "\n  - name: " + web + "\n    digest: " + webDigest + "\n"
}

func runnerValues(ref string) string {
	return "template:\n  spec:\n    containers:\n      - name: runner\n        image: " + ref + "\n"
}

func dockerValues(ref string) string {
	return "template:\n  spec:\n    initContainers:\n      - name: init\n        image: " + ref + "\n    containers:\n      - name: runner\n        image: " + ref + "\n"
}

func TestEnginePinsSeveralImagesAndFilesInOnePromotion(t *testing.T) {
	t.Parallel()

	f := newEngineFixture(t)
	api, web, runner := f.registry.Repo("example-user/api"), f.registry.Repo("example-user/web"), f.registry.Repo("example-user/runner")
	apiOld, webOld, runnerOld := f.registry.Push("example-user/api", "old"), f.registry.Push("example-user/web", "old"), f.registry.Push("example-user/runner", "old")
	onboarded := f.homelab.Commit("main", "add ntfy", map[string]string{
		"images/api/Dockerfile":                   "FROM scratch\n",
		"images/web/Dockerfile":                   "FROM scratch\n",
		"images/runner/Dockerfile":                "FROM scratch\n",
		"kubernetes/apps/ntfy/kustomization.yaml": sharedKustomization(api, apiOld, web, webOld),
		"kubernetes/apps/ntfy/deployment.yaml":    "kind: Deployment\n",
		"kubernetes/apps/ntfy/runner.yaml":        runnerValues(runner + "@" + runnerOld),
		"kubernetes/apps/ntfy/docker.yaml":        dockerValues(runner + "@" + runnerOld),
	})
	f.argo.Set(ntfyApplication("main", onboarded))
	s := startEngineServeWith(t, f, promotedSharedFilesConfig)
	awaitNtfyDeployBranch(t, f.homelab)
	f.argo.Set(ntfyApplication("deploy/ntfy", onboarded))
	followCtx, stopFollowing := context.WithCancel(t.Context())
	defer stopFollowing()
	followNtfyDeployBranch(followCtx, f)

	bump := f.homelab.Commit("main", "bump every image", map[string]string{
		"images/api/Dockerfile":    "FROM busybox\n",
		"images/web/Dockerfile":    "FROM busybox\n",
		"images/runner/Dockerfile": "FROM busybox\n",
	})
	apiNew, webNew, runnerNew := f.registry.Push("example-user/api", bump), f.registry.Push("example-user/web", bump), f.registry.Push("example-user/runner", bump)
	s.pushHomelab(bump)
	d := s.awaitState(*s.awaitTracked(bump).DeploymentID, core.StateSucceeded, core.StateFailed)
	if d.State != core.StateSucceeded {
		t.Fatalf("promotion = %s (%s)\n%s", d.State, d.FailureReason, s.stderr.String())
	}
	want := map[string]string{
		"kubernetes/apps/ntfy/kustomization.yaml": sharedKustomization(api, apiNew, web, webNew),
		"kubernetes/apps/ntfy/runner.yaml":        runnerValues(runner + "@" + runnerNew),
		"kubernetes/apps/ntfy/docker.yaml":        dockerValues(runner + "@" + runnerNew),
	}
	tree, _ := f.homelab.Tree("deploy/ntfy")
	for path, content := range want {
		if tree[path] != content {
			t.Errorf("deploy/ntfy %s = %q, want %q", path, tree[path], content)
		}
	}
	deadline := time.Now().Add(engineWaitLimit)
	for {
		mismatched := ""
		for path, content := range want {
			if got, _ := f.homelab.File("main", path); got != content {
				mismatched = path
			}
		}
		if mismatched == "" {
			break
		}
		if time.Now().After(deadline) {
			got, _ := f.homelab.File("main", mismatched)
			t.Fatalf("main %s = %q, want %q", mismatched, got, want[mismatched])
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.stop()
}
