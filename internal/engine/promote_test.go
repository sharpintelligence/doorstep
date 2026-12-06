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
	mu       sync.Mutex
	checkErr error
	err      error
	head     string
	requests []engine.PromoteRequest
}

func (p *fakePromoter) CheckCandidate(context.Context, core.Deployment) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.checkErr
}

func (p *fakePromoter) Promote(_ context.Context, req engine.PromoteRequest) (engine.PinResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	if p.err != nil {
		return engine.PinResult{}, p.err
	}
	return engine.PinResult{Commit: core.Commit{Repository: gitopsRepo, SHA: pinSHA}, Changed: true}, nil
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
		},
		{
			name:      "rollback",
			mutate:    func(d *core.Deployment) { d.Kind, d.RollbackOfID = core.KindRollback, new(core.DeploymentID(1)) },
			wantState: core.StateResolving,
			want:      "rolling back a promoted app is not supported yet",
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

func TestFailedPromotionIsNotRollbackEligible(t *testing.T) {
	t.Parallel()

	h, _ := promotedHarness()
	h.sync.waitFn = degradedSync
	d := h.store.add(promotedDeploy())
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := h.store.deployment(d.ID); got.State != core.StateFailed {
		t.Fatalf("deployment is %s, want failed", got.State)
	}
	if data := lastEventData(t, h); data.RollbackEligible {
		t.Error("a failed promotion is marked rollback eligible, but promoted apps cannot be rolled back yet")
	}
}
