package engine_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type fakeShared struct {
	failed []core.Deployment
	err    error
	asked  []core.Target
}

func (f *fakeShared) FailedPins(_ context.Context, t core.Target) ([]core.Deployment, error) {
	f.asked = append(f.asked, t)
	return f.failed, f.err
}

func failedPin(id core.DeploymentID, app string) core.Deployment {
	d := in(core.StateFailed, deploy())
	d.ID = id
	d.Number = core.DeploymentNumber(id % 10)
	d.Target = core.AppTarget(app)
	return d
}

func TestHandleRefusesToDeployIntoAnApplicationAnotherAppLeftUnhealthy(t *testing.T) {
	t.Parallel()

	h := newHarness()
	h.sync.health = []core.Health{{Status: core.HealthDegraded}}
	shared := &fakeShared{failed: []core.Deployment{failedPin(41, "prometheus"), failedPin(7, "grafana")}}
	h.options.Shared = shared
	rollbacks := &fakeRollbacks{store: h.store, enabled: true}
	h.options.Rollbacks = rollbacks
	d := h.store.add(deploy())

	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	got := h.store.deployment(d.ID)
	want := "Argo CD Application already degraded (last failure: app prometheus, deployment #1); roll back or fix prometheus, then deploy again"
	if got.State != core.StateFailed || got.FailureReason != want {
		t.Errorf("deployment = %s %q, want failed %q", got.State, got.FailureReason, want)
	}
	if states := h.store.states(); !slices.Equal(states, []core.State{core.StateFailed}) {
		t.Errorf("transitions = %v, want only failed", states)
	}
	if h.resolver.calls() != 0 || len(h.pins.pinRequests()) != 0 {
		t.Errorf("resolved %d times and pinned %d times, want neither", h.resolver.calls(), len(h.pins.pinRequests()))
	}
	if len(rollbacks.requests) != 0 {
		t.Errorf("automatic rollbacks = %d, want none", len(rollbacks.requests))
	}
	if !slices.Equal(shared.asked, []core.Target{target}) {
		t.Errorf("FailedPins asked for %v, want %v", shared.asked, target)
	}
	if kinds := h.notifier.kinds(); !slices.Equal(kinds, []core.NotificationKind{core.NotificationDeployFailed}) {
		t.Errorf("notifications = %v", kinds)
	}
}

func TestHandleRefusesOnEveryLastingUnhealthyStatus(t *testing.T) {
	t.Parallel()

	for _, status := range []core.HealthStatus{core.HealthMissing, core.HealthSuspended} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()

			h := newHarness()
			h.sync.health = []core.Health{{Status: status}}
			h.options.Shared = &fakeShared{failed: []core.Deployment{failedPin(41, "prometheus")}}
			d := h.store.add(deploy())

			if _, err := h.run(t, t.Context(), d.ID); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			got := h.store.deployment(d.ID)
			if want := "Argo CD Application already " + string(status) + " "; got.State != core.StateFailed || !strings.HasPrefix(got.FailureReason, want) {
				t.Errorf("deployment = %s %q, want failed starting %q", got.State, got.FailureReason, want)
			}
		})
	}
}

func TestHandleDeploysIntoASharedApplication(t *testing.T) {
	t.Parallel()

	rollback := deploy()
	rollback.Kind = core.KindRollback
	rollback.Digest = digestOld
	tests := []struct {
		name        string
		deployment  core.Deployment
		failed      []core.Deployment
		health      core.HealthStatus
		wantAsked   bool
		wantChecked bool
	}{
		{name: "no failed peer", deployment: deploy(), health: core.HealthDegraded, wantAsked: true},
		{name: "healthy again", deployment: deploy(), failed: []core.Deployment{failedPin(41, "prometheus")}, health: core.HealthHealthy, wantAsked: true, wantChecked: true},
		{name: "progressing", deployment: deploy(), failed: []core.Deployment{failedPin(41, "prometheus")}, health: core.HealthProgressing, wantAsked: true, wantChecked: true},
		{name: "unknown", deployment: deploy(), failed: []core.Deployment{failedPin(41, "prometheus")}, health: core.HealthUnknown, wantAsked: true, wantChecked: true},
		{name: "fix of the failed app", deployment: deploy(), failed: []core.Deployment{failedPin(41, "prometheus"), failedPin(40, "blog")}, health: core.HealthDegraded, wantAsked: true},
		{name: "rollback", deployment: rollback, failed: []core.Deployment{failedPin(41, "prometheus")}, health: core.HealthDegraded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness()
			h.sync.health = []core.Health{{Status: tt.health}}
			shared := &fakeShared{failed: tt.failed}
			h.options.Shared = shared
			d := h.store.add(tt.deployment)

			if _, err := h.run(t, t.Context(), d.ID); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if got := h.store.deployment(d.ID); got.State != core.StateSucceeded {
				t.Errorf("deployment = %s %q, want succeeded", got.State, got.FailureReason)
			}
			if asked := len(shared.asked) > 0; asked != tt.wantAsked {
				t.Errorf("asked for failed peers = %v, want %v", asked, tt.wantAsked)
			}
			if checked := h.sync.checks > 0; checked != tt.wantChecked {
				t.Errorf("read health = %v, want %v", checked, tt.wantChecked)
			}
		})
	}
}

func TestHandleKeepsTheDeployQueuedWhenSharedApplicationChecksFail(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		shared   error
		health   error
		wantText string
	}{
		{name: "failed peers", shared: errors.New("database down"), wantText: "database down"},
		{name: "health", health: errors.New("argocd down"), wantText: "argocd down"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := newHarness()
			h.sync.healthE = tt.health
			h.options.Shared = &fakeShared{failed: []core.Deployment{failedPin(41, "prometheus")}, err: tt.shared}
			d := h.store.add(deploy())

			_, err := h.run(t, t.Context(), d.ID)
			if err == nil || !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("Handle error = %v, want one mentioning %q", err, tt.wantText)
			}
			if got := h.store.deployment(d.ID); got.State != core.StateQueued {
				t.Errorf("deployment = %s, want queued", got.State)
			}
			if len(h.store.recorded()) != 0 {
				t.Errorf("transitions = %v, want none", h.store.states())
			}
		})
	}
}
