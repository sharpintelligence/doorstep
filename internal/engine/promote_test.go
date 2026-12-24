package engine_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
)

type fakePromoter struct {
	mu           sync.Mutex
	checkErr     error
	err          error
	head         string
	content      core.Content
	unchanged    bool
	requests     []engine.PromoteRequest
	pins         []engine.ImagePin
	pinsErr      error
	imageTimeout time.Duration
}

func (p *fakePromoter) Pins(context.Context, core.Deployment) ([]engine.ImagePin, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pins, p.pinsErr
}

func (p *fakePromoter) ImageTimeout(core.Target) time.Duration {
	return p.imageTimeout
}

func (p *fakePromoter) Content(context.Context, core.Deployment) (core.Content, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.content == nil {
		return core.Content{"kubernetes/apps/ntfy/app.yaml": strings.Repeat("1", 40)}, p.checkErr
	}
	return p.content, p.checkErr
}

func (p *fakePromoter) Promote(_ context.Context, req engine.PromoteRequest) (engine.PinResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if p.err != nil {
		return engine.PinResult{}, p.err
	}
	return engine.PinResult{Commit: core.Commit{Repository: gitopsRepo, SHA: pinSHA}, Changed: !p.unchanged}, nil
}

func (p *fakePromoter) Head(context.Context, core.Deployment) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.head == "" {
		return pinSHA, nil
	}
	return p.head, nil
}

func promotedDeploy() core.Deployment {
	d := deploy()
	d.Commit.Repository = gitopsRepo
	d.Image = core.ImageRef{}
	return d
}

func promotedHarness() (*harness, *fakePromoter) {
	h := newHarness()
	p := &fakePromoter{}
	h.options.Promoter = p
	return h, p
}

func TestHandlePromotionSucceeds(t *testing.T) {
	t.Parallel()

	h, p := promotedHarness()
	d := h.store.add(promotedDeploy())
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	wantStates := []core.State{core.StateResolving, core.StatePinning, core.StateSyncing, core.StateVerifying, core.StateSucceeded}
	if got := h.store.states(); !slices.Equal(got, wantStates) {
		t.Errorf("transitions = %v, want %v", got, wantStates)
	}
	got := h.store.deployment(d.ID)
	if got.PinCommitSHA != pinSHA || got.GitOpsRepository != gitopsRepo || got.Digest != "" {
		t.Errorf("lineage = pin %s repo %s digest %q", got.PinCommitSHA, got.GitOpsRepository, got.Digest)
	}
	if h.resolver.calls() != 0 || len(h.pins.pinRequests()) != 0 {
		t.Errorf("resolved %d images and wrote %d pins, want none", h.resolver.calls(), len(h.pins.pinRequests()))
	}
	if h.blocks.checks() != 1 {
		t.Errorf("checked blocks %d times, want once for the commit", h.blocks.checks())
	}
	if len(p.requests) != 1 || p.requests[0].Deployment.ID != d.ID || !p.requests[0].Since.Equal(epoch) {
		t.Errorf("promote requests = %+v, want one for %d since %s", p.requests, d.ID, epoch)
	}
	if waits := h.sync.waitCalls(); len(waits) != 1 || waits[0].revision != pinSHA {
		t.Errorf("waited for %+v, want the promotion commit %s", waits, pinSHA)
	}
}

func TestHandlePromotionFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		configure func(*harness, *fakePromoter)
		mutate    func(*core.Deployment)
		wantState core.State
		want      string
		wantHeld  []core.BlockID
	}{
		{
			name:      "commit missing",
			configure: func(_ *harness, p *fakePromoter) { p.checkErr = fmt.Errorf("%w: no such commit", engine.ErrPermanent) },
			wantState: core.StateResolving,
			want:      "read example-user/homelab@" + appSHA + ": permanent",
		},
		{
			name: "foreign head",
			configure: func(_ *harness, p *fakePromoter) {
				p.err = fmt.Errorf("%w: hotfix on the branch", engine.ErrNeedsAttention)
			},
			wantState: core.StatePinning,
			want:      "hotfix on the branch",
		},
		{
			name:      "branch moved before verifying",
			configure: func(_ *harness, p *fakePromoter) { p.head = repinSHA },
			wantState: core.StateVerifying,
			want:      "the deploy branch moved from promotion commit " + pinSHA + " to " + repinSHA,
		},
		{
			name: "commit blocked after queueing",
			configure: func(h *harness, _ *fakePromoter) {
				h.blocks.blocked = &core.Block{ID: 3, Target: target, Commit: core.Commit{Repository: gitopsRepo, SHA: appSHA}, CreatedBy: "user:bob", Reason: "breaks ntfy"}
			},
			wantState: core.StateResolving,
			want:      "breaks ntfy",
			wantHeld:  []core.BlockID{3},
		},
		{
			name: "content still blocked",
			configure: func(h *harness, p *fakePromoter) {
				p.content = core.Content{"kubernetes/apps/ntfy/app.yaml": strings.Repeat("2", 40), "kubernetes/apps/ntfy/values.yaml": strings.Repeat("3", 40)}
				h.blocks.content = []core.Block{{
					ID: 4, Target: target, Commit: core.Commit{Repository: gitopsRepo, SHA: releasedSHA}, CreatedBy: "system:doorstep", Reason: "broke ntfy",
					Files: []core.BlockFile{{Path: "kubernetes/apps/ntfy/app.yaml", Blob: strings.Repeat("2", 40)}, {Path: "kubernetes/apps/ntfy/old.yaml"}},
				}}
			},
			wantState: core.StateResolving,
			want:      "broke ntfy; it still has the blocked content of kubernetes/apps/ntfy/app.yaml, kubernetes/apps/ntfy/old.yaml",
			wantHeld:  []core.BlockID{4},
		},
		{
			name:      "no promoter",
			configure: func(h *harness, _ *fakePromoter) { h.options.Promoter = nil },
			wantState: core.StateResolving,
			want:      "has no image and is not a promoted app",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h, p := promotedHarness()
			if tt.configure != nil {
				tt.configure(h, p)
			}
			d := promotedDeploy()
			if tt.mutate != nil {
				tt.mutate(&d)
			}
			d = h.store.add(d)
			if _, err := h.run(t, t.Context(), d.ID); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			got := h.store.deployment(d.ID)
			if got.State != core.StateFailed || !strings.Contains(got.FailureReason, tt.want) {
				t.Fatalf("deployment is %s with %q, want failed with %q", got.State, got.FailureReason, tt.want)
			}
			decided := h.policy.decided()
			if len(decided) != 1 || decided[0].Stage != tt.wantState {
				t.Errorf("failure stage = %+v, want %s", decided, tt.wantState)
			}
			if !slices.Equal(h.blocks.held, tt.wantHeld) {
				t.Errorf("blocks marked held = %v, want %v", h.blocks.held, tt.wantHeld)
			}
		})
	}
}

func TestHandlePromotionRetriesTransientErrors(t *testing.T) {
	t.Parallel()

	h, p := promotedHarness()
	p.err = errors.New("github is down")
	d := h.store.add(promotedDeploy())
	if _, err := h.run(t, t.Context(), d.ID); err == nil || !strings.Contains(err.Error(), "github is down") {
		t.Fatalf("Handle error = %v, want the transient error", err)
	}
	if got := h.store.deployment(d.ID); got.State != core.StatePinning {
		t.Fatalf("deployment is %s, want pinning to retry", got.State)
	}
	h.clock.Advance(time.Minute)
	p.err = nil
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("second Handle: %v", err)
	}
	if len(p.requests) != 2 || !p.requests[1].Since.Equal(epoch) {
		t.Errorf("promote requests = %+v, want the retry to keep the time pinning started", p.requests)
	}
}

type unchanged struct {
	carried core.Commit
}

func (u unchanged) NothingDeployable(context.Context, core.Deployment, *slog.Logger) (engine.Skip, bool) {
	return engine.Skip{Baseline: core.Deployment{Commit: u.carried}, Reason: "No changes to the app's paths since example-user/homelab@aaaaaaaaaaaa, which is already running."}, true
}

func TestHandlePromotionSkipsAnUnchangedVersion(t *testing.T) {
	t.Parallel()

	h, p := promotedHarness()
	h.options.Changes = unchanged{carried: core.Commit{Repository: gitopsRepo, SHA: releasedSHA}}
	d := h.store.add(promotedDeploy())
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := h.store.deployment(d.ID); got.State != core.StateSkipped {
		t.Fatalf("deployment is %s, want skipped", got.State)
	}
	if len(p.requests) != 0 {
		t.Errorf("promoted %d times, want none", len(p.requests))
	}
}

func TestFailedPromotionRollsBackAutomatically(t *testing.T) {
	t.Parallel()

	h, _ := promotedHarness()
	rollbacks := withRollbacks(h, true)
	to := promotedDeploy()
	to.ID, to.Number, to.State, to.Commit.SHA, to.PinCommitSHA = 41, 4, core.StateSucceeded, releasedSHA, repinSHA
	h.gates.set(core.GatePhaseAfter, failedGate("e2e", "ntfy is down"))
	d := in(core.StateVerifying, promotedDeploy())
	d.PinCommitSHA = pinSHA
	d = h.store.add(d)
	rollbacks.plan = engine.RollbackPlan{Outcome: engine.RollbackQueued, To: &to, Rollback: rollbackOf(d, to)}
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if requests := rollbacks.received(); len(requests) != 1 || requests[0].Deployment.ID != d.ID {
		t.Fatalf("FailAndRollBack calls = %+v, want one for deployment %d", requests, d.ID)
	}
	recorded := h.store.recorded()
	want := "rolling back automatically to example-user/homelab@aaaaaaaaaaaa (deployment #4)"
	if last := recorded[len(recorded)-1]; !strings.Contains(last.Message, want) {
		t.Errorf("event message = %q, want it to contain %q", last.Message, want)
	}
	if !lastEventData(t, h).RollbackEligible {
		t.Error("rollback_eligible = false")
	}
}

func TestHandlePromotionRecordsTheContentVersion(t *testing.T) {
	t.Parallel()

	h, p := promotedHarness()
	p.content = core.Content{"kubernetes/apps/ntfy/app.yaml": strings.Repeat("4", 40)}
	d := h.store.add(promotedDeploy())
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := h.store.deployment(d.ID); got.State != core.StateSucceeded || got.ContentVersion != p.content.Version() {
		t.Fatalf("deployment is %s with content version %q, want succeeded with %q", got.State, got.ContentVersion, p.content.Version())
	}
}

func TestHandlePromotedRollbackIgnoresContentBlocks(t *testing.T) {
	t.Parallel()

	h, p := promotedHarness()
	p.unchanged = true
	h.blocks.blocked = &core.Block{ID: 3, Target: target, Commit: core.Commit{Repository: gitopsRepo, SHA: appSHA}, CreatedBy: "user:bob"}
	h.blocks.content = []core.Block{{
		ID: 4, Target: target, Commit: core.Commit{Repository: gitopsRepo, SHA: appSHA}, CreatedBy: "user:bob",
		Files: []core.BlockFile{{Path: "kubernetes/apps/ntfy/app.yaml", Blob: strings.Repeat("1", 40)}},
	}}
	d := promotedDeploy()
	d.Kind, d.RollbackOfID, d.Source = core.KindRollback, new(core.DeploymentID(1)), core.SourceSystem
	d = h.store.add(d)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	got := h.store.deployment(d.ID)
	if got.State != core.StateSucceeded || got.PinCommitSHA != pinSHA {
		t.Fatalf("rollback is %s (%s) with pin %s, want succeeded waiting for %s", got.State, got.FailureReason, got.PinCommitSHA, pinSHA)
	}
	if h.blocks.checks() != 0 {
		t.Errorf("checked blocks %d times for a rollback, want none", h.blocks.checks())
	}
}

func TestHandlePromotionWritesPendingBlockTrailers(t *testing.T) {
	t.Parallel()

	blocked := core.Commit{Repository: gitopsRepo, SHA: releasedSHA}
	tests := []struct {
		name       string
		unchanged  bool
		wantMarked bool
	}{
		{name: "promotion commit written", wantMarked: true},
		{name: "no commit written", unchanged: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h, p := promotedHarness()
			p.unchanged = tt.unchanged
			h.blocks.trailers = core.BlockTrailers{Blocks: []core.Digest{digestBad}, BlockedCommits: []core.Commit{blocked}}
			d := h.store.add(promotedDeploy())
			if _, err := h.run(t, t.Context(), d.ID); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			want := core.BlockTrailers{BlockedCommits: []core.Commit{blocked}}
			if len(p.requests) != 1 || !slices.Equal(p.requests[0].Trailers.BlockedCommits, want.BlockedCommits) || len(p.requests[0].Trailers.Blocks) != 0 {
				t.Fatalf("promote requests = %+v, want the pending commit blocks only", p.requests)
			}
			if marked := len(h.blocks.mirrored) == 1 && h.blocks.mirrored[0].commit.SHA == pinSHA; marked != tt.wantMarked {
				t.Errorf("mirrored = %+v, want marked %v", h.blocks.mirrored, tt.wantMarked)
			}
		})
	}
}

func TestHandlePromotedRollbackWithoutItsContent(t *testing.T) {
	t.Parallel()

	h, p := promotedHarness()
	p.checkErr = fmt.Errorf("%w: too many files", engine.ErrPermanent)
	d := promotedDeploy()
	d.Kind, d.RollbackOfID, d.Source = core.KindRollback, new(core.DeploymentID(1)), core.SourceSystem
	d = h.store.add(d)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := h.store.deployment(d.ID); got.State != core.StateSucceeded || got.ContentVersion != "" || got.PinCommitSHA != pinSHA {
		t.Fatalf("rollback is %s (%s) with version %q, want succeeded without a content version", got.State, got.FailureReason, got.ContentVersion)
	}
}

func stagedPromotedHarness() (*harness, *fakePromoter) {
	h, p := promotedHarness()
	h.staged[target] = engine.StagingSettings{Enabled: true, Timeout: stagingTimeout}
	return h, p
}

func TestHandlePromotionStagesBeforePromoting(t *testing.T) {
	t.Parallel()

	h, p := stagedPromotedHarness()
	d := h.store.add(promotedDeploy())

	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	want := []core.State{core.StateResolving, core.StateStaging, core.StatePinning, core.StateSyncing, core.StateVerifying, core.StateSucceeded}
	if got := h.store.states(); !slices.Equal(got, want) {
		t.Fatalf("transitions = %v, want %v", got, want)
	}
	toStaging := h.store.recorded()[1]
	if toStaging.Lineage.ContentVersion == "" || toStaging.Lineage.Digest != "" || !strings.Contains(toStaging.Message, "content version") {
		t.Errorf("-> staging transition = %+v, want the content version and no digest", toStaging)
	}
	run, err := h.store.StagingRun(t.Context(), d.ID)
	if err != nil {
		t.Fatalf("StagingRun: %v", err)
	}
	staged, unstaged := h.stager.calls()
	if !slices.Equal(staged, []core.StagingRun{run}) || !slices.Equal(unstaged, []core.StagingRun{run}) {
		t.Errorf("staged %v, unstaged %v; want %v once each", staged, unstaged, run)
	}
	if got := h.gates.evaluated(); !slices.Equal(got, []core.GatePhase{core.GatePhaseBefore, core.GatePhaseStaging, core.GatePhaseAfter}) {
		t.Errorf("gate phases = %v", got)
	}
	if len(p.requests) != 1 || p.requests[0].Deployment.ID != d.ID {
		t.Errorf("promote requests = %+v, want one after staging", p.requests)
	}
	if got := h.store.deployment(d.ID); got.PinCommitSHA != pinSHA || got.ContentVersion != toStaging.Lineage.ContentVersion {
		t.Errorf("deployment = pin %s content %s", got.PinCommitSHA, got.ContentVersion)
	}
	if h.resolver.calls() != 0 || len(h.pins.pinRequests()) != 0 {
		t.Errorf("resolved %d images and wrote %d pins, want none", h.resolver.calls(), len(h.pins.pinRequests()))
	}
}

func TestHandlePromotionThatFailsStagingPromotesNothing(t *testing.T) {
	t.Parallel()

	h, p := stagedPromotedHarness()
	h.gates.set(core.GatePhaseStaging, failedGate("staging-health", "Argo CD Application stayed degraded"))
	d := h.store.add(promotedDeploy())

	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	got := h.store.deployment(d.ID)
	if got.State != core.StateFailed || !strings.Contains(got.FailureReason, "staging gates failed: staging-health") {
		t.Fatalf("deployment = %s %q, want failed by its staging gate", got.State, got.FailureReason)
	}
	if decided := h.policy.decided(); len(decided) != 1 || decided[0].Stage != core.StateStaging {
		t.Errorf("failure = %+v, want one at stage staging", decided)
	}
	if len(p.requests) != 0 || got.PinCommitSHA != "" {
		t.Errorf("promote requests = %+v and pin commit %q, want none", p.requests, got.PinCommitSHA)
	}
	if _, unstaged := h.stager.calls(); len(unstaged) != 1 {
		t.Errorf("unstaged %v, want the run torn down once", unstaged)
	}
}

func TestHandlePromotedRollbackNeverStages(t *testing.T) {
	t.Parallel()

	h, p := stagedPromotedHarness()
	bad := h.store.add(in(core.StateSucceeded, promotedDeploy()))
	r := promotedDeploy()
	r.Kind = core.KindRollback
	r.RollbackOfID = &bad.ID
	rb := h.store.add(r)

	if _, err := h.run(t, t.Context(), rb.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if slices.Contains(h.store.states(), core.StateStaging) {
		t.Fatalf("rollback staged: %v", h.store.states())
	}
	if staged, _ := h.stager.calls(); len(staged) != 0 || len(p.requests) != 1 {
		t.Fatalf("staged %v and promoted %d times, want no staging and one promotion", staged, len(p.requests))
	}
}

func TestHandlePromotionWaitsForItsImage(t *testing.T) {
	t.Parallel()

	h, p := promotedHarness()
	p.pinsErr = &engine.ImageNotReadyError{Image: "registry.example.com/private/worker:" + appSHA, Timeout: 2 * time.Hour, Err: errors.New("manifest unknown")}
	d := h.store.add(promotedDeploy())
	res, err := h.run(t, t.Context(), d.ID)
	if err != nil || res.RequeueAfter != engine.DefaultResolveRetryInterval {
		t.Fatalf("Handle() = %+v, %v; want a retry", res, err)
	}
	if got := h.store.deployment(d.ID); got.State != core.StateResolving {
		t.Fatalf("state = %s, want resolving", got.State)
	}
	h.clock.Advance(engine.DefaultResolveTimeout + time.Minute)
	if res, err := h.run(t, t.Context(), d.ID); err != nil || res.RequeueAfter == 0 {
		t.Fatalf("Handle() past the default timeout = %+v, %v; want the image's own timeout to apply", res, err)
	}
	h.clock.Advance(2 * time.Hour)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	got := h.store.deployment(d.ID)
	want := "image registry.example.com/private/worker:" + appSHA + " was not available within 2h0m0s"
	if got.State != core.StateFailed || !strings.Contains(got.FailureReason, want) {
		t.Fatalf("deployment is %s with %q, want failed with %q", got.State, got.FailureReason, want)
	}
	if len(p.requests) != 0 {
		t.Errorf("promoted %d times, want none", len(p.requests))
	}
}

func TestHandlePromotionNamesItsImages(t *testing.T) {
	t.Parallel()

	h, p := promotedHarness()
	p.pins = []engine.ImagePin{
		{Repository: "registry.example.com/private/worker", Tag: appSHA, Digest: digestNew},
		{Repository: "registry.example.com/private/web", Digest: digestOld},
	}
	d := h.store.add(promotedDeploy())
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	want := "; images registry.example.com/private/worker@" + string(digestNew) + " (built from " + appSHA[:12] + "), registry.example.com/private/web@" + string(digestOld) + " (unchanged)"
	if !slices.ContainsFunc(h.store.recorded(), func(tr engine.Transition) bool { return strings.HasSuffix(tr.Message, want) }) {
		t.Errorf("transitions = %+v, want a message ending in %q", h.store.recorded(), want)
	}
}

func TestHandlePromotionRetriesWithinItsImageTimeout(t *testing.T) {
	t.Parallel()

	h, p := promotedHarness()
	p.imageTimeout = 2 * time.Hour
	p.pinsErr = errors.New("connection reset")
	d := h.store.add(promotedDeploy())
	if _, err := h.run(t, t.Context(), d.ID); err == nil {
		t.Fatal("Handle() = nil, want the transient error to be retried")
	}
	h.clock.Advance(engine.DefaultResolveTimeout + time.Minute)
	if _, err := h.run(t, t.Context(), d.ID); err == nil {
		t.Fatal("Handle() past the default timeout = nil, want a retry within the image's timeout")
	}
	if got := h.store.deployment(d.ID); got.State != core.StateResolving {
		t.Fatalf("state = %s (%s), want still resolving", got.State, got.FailureReason)
	}
	h.clock.Advance(2 * time.Hour)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := h.store.deployment(d.ID); got.State != core.StateFailed {
		t.Fatalf("state = %s, want failed after the image's timeout", got.State)
	}
}
