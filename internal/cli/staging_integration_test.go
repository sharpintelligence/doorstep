package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd/argocdtest"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

const stagingEngineConfig = engineConfig + `
    staging:
      enabled: true
      path: apps/blog-staging
`

const stagingGateEngineConfig = stagingEngineConfig + `
    gates:
      staging:
        - type: health
          name: staging-health
        - type: external
          name: staging-e2e
`

func (f *engineFixture) renderStagingRuns() {
	f.renderStagingRunsOf("blog")
}

func (f *engineFixture) renderStagingRunsOf(app string) {
	f.homelab.OnRequest(func(method, p string) {
		name, ok := strings.CutPrefix(p, "/repos/example-user/homelab/contents/staging/"+app+"/")
		if !ok {
			return
		}
		environment := strings.TrimSuffix(path.Base(name), ".json")
		switch method {
		case http.MethodPut:
			app := argocdtest.Synced("argocd", environment, engineHomelabURL, strings.Repeat("0", 40))
			app.Operation.StartedAt = time.Now()
			f.argo.Set(app)
		case http.MethodDelete:
			f.argo.Delete("argocd", environment)
		}
	})
}

func (s *engineServe) gateResults(id core.DeploymentID) map[string]core.GateResult {
	s.t.Helper()
	results, err := s.store.ListGateResults(s.t.Context(), id)
	if err != nil {
		s.t.Fatalf("ListGateResults: %v", err)
	}
	out := map[string]core.GateResult{}
	for _, r := range results {
		out[r.Name] = r
	}
	return out
}

func TestEngineStagesBeforeThePin(t *testing.T) {
	t.Parallel()

	f := newEngineFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.followGitOps(ctx, syncedTo)
	f.renderStagingRuns()
	leftover := "staging/blog/blog-stage-999-abcdef.json"
	f.homelab.Commit("doorstep-staging", "leftover from a restored database", map[string]string{leftover: "{}"})
	s := startEngineServeWith(t, f, stagingEngineConfig)

	sha := strings.Repeat("a", 40)
	id, digest := s.push(sha)
	d := s.awaitState(id, core.StateSucceeded, core.StateFailed)
	if d.State != core.StateSucceeded || d.Digest != digest {
		t.Fatalf("deployment = %+v, want succeeded with %s\n%s", d, digest, s.stderr.String())
	}
	want := []core.State{core.StateQueued, core.StateResolving, core.StateStaging, core.StatePinning, core.StateSyncing, core.StateVerifying, core.StateSucceeded}
	if got := s.transitions(id); !slices.Equal(got, want) {
		t.Fatalf("transitions = %v, want %v", got, want)
	}

	run, err := s.store.StagingRun(t.Context(), id)
	if err != nil {
		t.Fatalf("StagingRun: %v", err)
	}
	if _, ok := f.homelab.File("doorstep-staging", gitops.StagingPath(run)); ok {
		t.Errorf("staging file %s is still on the staging branch", gitops.StagingPath(run))
	}
	var subjects []string
	for _, c := range f.homelab.Commits("doorstep-staging") {
		subject, _, _ := strings.Cut(c.Message, "\n")
		subjects = append(subjects, subject)
	}
	short := f.registry.Host() + "/example-user/blog@" + string(digest)[:len("sha256:")+12]
	for _, wantSubject := range []string{"unstage(blog): " + short, "stage(blog): " + short} {
		if !slices.Contains(subjects, wantSubject) {
			t.Errorf("staging branch subjects %q lack %q", subjects, wantSubject)
		}
	}

	results := s.gateResults(id)
	for _, name := range []string{"staging-health", "staging-lock"} {
		if r, ok := results[name]; !ok || r.Phase != core.GatePhaseStaging || r.Status != core.GatePassed {
			t.Errorf("gate %s = %+v, want a passed staging gate", name, r)
		}
	}
	if content, _ := f.homelab.File("main", enginePinFile); !strings.Contains(content, "digest: "+string(digest)) {
		t.Errorf("pin file does not hold %s:\n%s", digest, content)
	}

	deadline := time.Now().Add(engineWaitLimit)
	for {
		if _, ok := f.homelab.File("doorstep-staging", leftover); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sweep did not remove %s\n%s", leftover, s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.stop()
}

func TestEngineFailsAStagingRunBeforeThePin(t *testing.T) {
	t.Parallel()

	f := newEngineFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.followGitOps(ctx, syncedTo)
	f.renderStagingRuns()
	s := startEngineServeWith(t, f, stagingGateEngineConfig)
	reporter := s.token(core.RoleReporter)
	pinBefore, _ := f.homelab.File("main", enginePinFile)

	id, _ := s.push(strings.Repeat("b", 40))
	s.awaitState(id, core.StateStaging)
	deadline := time.Now().Add(engineWaitLimit)
	for s.gateResults(id)["staging-e2e"].Status != core.GatePending {
		if time.Now().After(deadline) {
			t.Fatalf("staging-e2e was never evaluated\n%s", s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.reportGate(id, "staging-e2e", "failed", reporter)

	d := s.awaitState(id, core.StateSucceeded, core.StateFailed)
	if d.State != core.StateFailed || !strings.Contains(d.FailureReason, "staging gates failed: staging-e2e") || d.PinCommitSHA != "" {
		t.Fatalf("deployment = %+v, want failed in staging without a pin", d)
	}
	if pinAfter, _ := f.homelab.File("main", enginePinFile); pinAfter != pinBefore {
		t.Errorf("a failed staging run changed the pin:\n%s", pinAfter)
	}
	run, err := s.store.StagingRun(t.Context(), id)
	if err != nil {
		t.Fatalf("StagingRun: %v", err)
	}
	// The engine records the failed state before it unstages, so the removal
	// can land after awaitState returns; wait for it instead of racing it.
	unstageDeadline := time.Now().Add(engineWaitLimit)
	for {
		if _, ok := f.homelab.File("doorstep-staging", gitops.StagingPath(run)); !ok {
			break
		}
		if time.Now().After(unstageDeadline) {
			t.Fatalf("staging file %s is still on the staging branch\n%s", gitops.StagingPath(run), s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	blocks, err := s.store.ListBlocks(t.Context(), core.AppTarget("blog"), true)
	if err != nil || len(blocks) != 0 {
		t.Errorf("blocks = %+v, %v; a failed staging run creates none", blocks, err)
	}
	s.stop()
}

const stagedPromotedConfig = promotedConfig + `
    staging:
      enabled: true
      path: kubernetes/staging/ntfy
`

const stagedPromotedGateConfig = stagedPromotedConfig + `
    gates:
      staging:
        - type: health
          name: staging-health
        - type: external
          name: staging-e2e
`

func startStagedNtfy(t *testing.T, cfg string) (*engineFixture, *engineServe, string) {
	t.Helper()
	f := newEngineFixture(t)
	onboarded := f.homelab.Commit("main", "add ntfy", map[string]string{
		"kubernetes/apps/ntfy/app.yaml":              "image: binwiederhier/ntfy:v2.33.0\n",
		"kubernetes/staging/ntfy/kustomization.yaml": "resources: [../../apps/ntfy]\n",
	})
	f.argo.Set(ntfyApplication("main", onboarded))
	f.renderStagingRunsOf("ntfy")
	s := startEngineServeWith(t, f, cfg)
	if got := awaitBranch(t, f.homelab, "deploy/ntfy"); got != onboarded {
		t.Fatalf("deploy/ntfy created at %s, want %s", got, onboarded)
	}
	f.argo.Set(ntfyApplication("deploy/ntfy", onboarded))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	followDeployBranch(ctx, f, "deploy/ntfy")
	return f, s, onboarded
}

func (s *engineServe) awaitUnstaged(id core.DeploymentID) core.StagingRun {
	s.t.Helper()
	run, err := s.store.StagingRun(s.t.Context(), id)
	if err != nil {
		s.t.Fatalf("StagingRun: %v", err)
	}
	deadline := time.Now().Add(engineWaitLimit)
	for {
		if _, ok := s.fixture.homelab.File(config.PromotedStagingBranch, gitops.StagingPath(run)); !ok {
			return run
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("staging file %s is still on the staging branch\n%s", gitops.StagingPath(run), s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEngineStagesAPromotedAppBeforePromoting(t *testing.T) {
	t.Parallel()

	f, s, onboarded := startStagedNtfy(t, stagedPromotedConfig)
	bump := f.homelab.Commit("main", "bump ntfy", map[string]string{"kubernetes/apps/ntfy/app.yaml": "image: binwiederhier/ntfy:v2.34.0\n"})
	s.pushHomelab(bump)
	tracked := s.awaitTracked(bump)
	d := s.awaitState(*tracked.DeploymentID, core.StateSucceeded, core.StateFailed)
	if d.State != core.StateSucceeded {
		t.Fatalf("deployment %d is %s: %s\n%s", d.ID, d.State, d.FailureReason, s.stderr.String())
	}
	want := []core.State{core.StateQueued, core.StateResolving, core.StateStaging, core.StatePinning, core.StateSyncing, core.StateVerifying, core.StateSucceeded}
	if got := s.transitions(d.ID); !slices.Equal(got, want) {
		t.Fatalf("transitions = %v, want %v", got, want)
	}

	run := s.awaitUnstaged(d.ID)
	var stage githubtest.Commit
	for _, c := range f.homelab.Commits(config.PromotedStagingBranch) {
		if strings.HasPrefix(c.Message, "stage(") {
			stage = c
		}
	}
	if subject, _, _ := strings.Cut(stage.Message, "\n"); subject != "stage(ntfy): example-user/homelab@"+bump[:12] {
		t.Fatalf("stage commit subject = %q", subject)
	}
	tree, _ := f.homelab.Tree(stage.SHA)
	var file gitops.StagingFile
	if err := json.Unmarshal([]byte(tree[gitops.StagingPath(run)]), &file); err != nil {
		t.Fatalf("staging file at %s: %v", stage.SHA, err)
	}
	wantSource := gitops.StagingSource{Repository: "example-user/homelab", Commit: bump, Paths: []string{"kubernetes/apps/ntfy"}}
	wantOverlay := gitops.StagingOverlay{Repository: "example-user/homelab", Path: "kubernetes/staging/ntfy", Revision: bump}
	if !reflect.DeepEqual(file.Source, wantSource) || file.Overlay != wantOverlay || file.Image != (gitops.StagingImage{}) || file.Namespace != run.Environment() {
		t.Errorf("staging file = %+v, want source %+v and overlay %+v without an image", file, wantSource, wantOverlay)
	}

	results := s.gateResults(d.ID)
	for _, name := range []string{"staging-health", "staging-lock"} {
		if r, ok := results[name]; !ok || r.Phase != core.GatePhaseStaging || r.Status != core.GatePassed {
			t.Errorf("gate %s = %+v, want a passed staging gate", name, r)
		}
	}
	commits := f.homelab.Commits("deploy/ntfy")
	if !strings.HasPrefix(commits[0].Message, "promote(ntfy): example-user/homelab@"+bump[:12]) || commits[0].Parents[0] != onboarded || d.PinCommitSHA != commits[0].SHA {
		t.Errorf("deploy/ntfy head = %+v, want the promotion of %s on %s", commits[0], bump, onboarded)
	}
	s.stop()
}

func TestEngineFailsAPromotedAppInStagingWithoutPromoting(t *testing.T) {
	t.Parallel()

	f, s, onboarded := startStagedNtfy(t, stagedPromotedGateConfig)
	reporter := s.token(core.RoleReporter)
	bump := f.homelab.Commit("main", "bump ntfy", map[string]string{"kubernetes/apps/ntfy/app.yaml": "image: binwiederhier/ntfy:v2.34.0\n"})
	s.pushHomelab(bump)
	id := *s.awaitTracked(bump).DeploymentID
	s.awaitState(id, core.StateStaging)
	deadline := time.Now().Add(engineWaitLimit)
	for s.gateResults(id)["staging-e2e"].Status != core.GatePending {
		if time.Now().After(deadline) {
			t.Fatalf("staging-e2e was never evaluated\n%s", s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.reportGate(id, "staging-e2e", "failed", reporter)

	d := s.awaitState(id, core.StateSucceeded, core.StateFailed)
	if d.State != core.StateFailed || !strings.Contains(d.FailureReason, "staging gates failed: staging-e2e") || d.PinCommitSHA != "" {
		t.Fatalf("deployment = %+v, want failed in staging without a promotion", d)
	}
	if head, _ := f.homelab.BranchSHA("deploy/ntfy"); head != onboarded {
		t.Errorf("deploy/ntfy moved to %s after a failed staging run, want %s", head, onboarded)
	}
	s.awaitUnstaged(id)
	s.stop()
}
