package cli

import (
	"context"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd/argocdtest"
	"github.com/sharpintelligence/doorstep/internal/core"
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

const stagingContentsPrefix = "/repos/example-user/homelab/contents/staging/blog/"

func (f *engineFixture) renderStagingRuns() {
	f.homelab.OnRequest(func(method, p string) {
		name, ok := strings.CutPrefix(p, stagingContentsPrefix)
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
