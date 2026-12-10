package engine_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
)

const stagingTimeout = 30 * time.Minute

func stagedHarness() *harness {
	h := newHarness()
	h.staged[target] = engine.StagingSettings{Enabled: true, Timeout: stagingTimeout}
	return h
}

func TestHandleStagesBeforeThePin(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	d := h.store.add(deploy())

	result, err := h.run(t, t.Context(), d.ID)
	if err != nil || result != (engine.Result{}) {
		t.Fatalf("Handle = %+v, %v", result, err)
	}
	want := []core.State{core.StateResolving, core.StateStaging, core.StatePinning, core.StateSyncing, core.StateVerifying, core.StateSucceeded}
	if got := h.store.states(); !slices.Equal(got, want) {
		t.Fatalf("transitions = %v, want %v", got, want)
	}
	toStaging := h.store.recorded()[1]
	if toStaging.Lineage.Digest != digestNew || !strings.Contains(string(toStaging.Data), core.StagingNonceEventKey) {
		t.Errorf("-> staging transition = %+v", toStaging)
	}
	run, err := h.store.StagingRun(t.Context(), d.ID)
	if err != nil {
		t.Fatalf("StagingRun: %v", err)
	}
	if run.Location != stagingLocation {
		t.Errorf("recorded location = %+v, want %+v", run.Location, stagingLocation)
	}
	staged, unstaged := h.stager.calls()
	if !slices.Equal(staged, []core.StagingRun{run}) || !slices.Equal(unstaged, []core.StagingRun{run}) {
		t.Errorf("staged %v, unstaged %v; want %v once each", staged, unstaged, run)
	}
	if got := h.gates.evaluated(); !slices.Equal(got, []core.GatePhase{core.GatePhaseBefore, core.GatePhaseStaging, core.GatePhaseAfter}) {
		t.Errorf("gate phases = %v", got)
	}
	if got := h.gates.runs; !slices.Equal(got, []core.StagingRun{run}) {
		t.Errorf("staging gates evaluated for %v, want %v", got, run)
	}
	if pins := h.pins.pinRequests(); len(pins) != 1 || pins[0].Digest != digestNew {
		t.Errorf("pin requests = %+v", pins)
	}
}

func TestHandleRollbacksNeverStage(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	bad := h.store.add(in(core.StateSucceeded, deploy()))
	r := deploy()
	r.Kind = core.KindRollback
	r.RollbackOfID = &bad.ID
	r.Digest = digestOld
	rb := h.store.add(r)

	if _, err := h.run(t, t.Context(), rb.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if slices.Contains(h.store.states(), core.StateStaging) {
		t.Fatalf("rollback staged: %v", h.store.states())
	}
	if staged, _ := h.stager.calls(); len(staged) != 0 {
		t.Fatalf("staged %v", staged)
	}
}

func TestHandleStagingWaitsForTheApplicationAndGates(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	h.stager.setReady(false)
	d := h.store.add(deploy())

	result, err := h.run(t, t.Context(), d.ID)
	if err != nil || result.RequeueAfter != engine.DefaultVerifyPollInterval {
		t.Fatalf("Handle while the Application is missing = %+v, %v", result, err)
	}
	if got := h.store.deployment(d.ID).State; got != core.StateStaging {
		t.Fatalf("state = %s, want staging", got)
	}
	if slices.Contains(h.gates.evaluated(), core.GatePhaseStaging) {
		t.Fatal("staging gates evaluated before the Application was synced")
	}

	h.stager.setReady(true)
	h.gates.set(core.GatePhaseStaging, pending(), core.GateOutcome{Status: core.GatePassed})
	result, err = h.run(t, t.Context(), d.ID)
	if err != nil || result.RequeueAfter != engine.DefaultVerifyPollInterval {
		t.Fatalf("Handle while staging gates are pending = %+v, %v", result, err)
	}
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := h.store.deployment(d.ID).State; got != core.StateSucceeded {
		t.Fatalf("state = %s, want succeeded", got)
	}
	staged, unstaged := h.stager.calls()
	if len(staged) != 1 || len(unstaged) != 1 {
		t.Errorf("staged %v, unstaged %v; want the run staged once, while its Application did not exist, and torn down once", staged, unstaged)
	}
}

func TestHandleStagingRestagesAnApplicationThatDisappeared(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	h.stager.setReady(false)
	d := h.store.add(deploy())
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	h.stager.mu.Lock()
	h.stager.missing = true
	h.stager.mu.Unlock()
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	staged, _ := h.stager.calls()
	if len(staged) != 2 || staged[0] != staged[1] {
		t.Fatalf("staged %v, want the same run staged again once its Application was gone", staged)
	}
}

func TestHandleStagingFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		setup     func(h *harness)
		wantClass core.FailureClass
		want      string
	}{
		{
			name: "staging gate fails",
			setup: func(h *harness) {
				h.gates.set(core.GatePhaseStaging, failedGate("staging-health", "Argo CD Application stayed degraded"))
			},
			wantClass: core.FailureVersion,
			want:      "staging gates failed: staging-health: Argo CD Application stayed degraded",
		},
		{
			name:      "permanent stage error",
			setup:     func(h *harness) { h.stager.stageErr = fmt.Errorf("%w: branch protected", engine.ErrPermanent) },
			wantClass: core.FailureConfiguration,
			want:      "branch protected",
		},
		{
			name:      "permanent read error",
			setup:     func(h *harness) { h.stager.readyErr = fmt.Errorf("%w: forbidden", engine.ErrPermanent) },
			wantClass: core.FailureConfiguration,
			want:      "forbidden",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := stagedHarness()
			tt.setup(h)
			d := h.store.add(deploy())

			if _, err := h.run(t, t.Context(), d.ID); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			got := h.store.deployment(d.ID)
			if got.State != core.StateFailed || !strings.Contains(got.FailureReason, tt.want) {
				t.Fatalf("deployment = %s %q, want failed with %q", got.State, got.FailureReason, tt.want)
			}
			decided := h.policy.decided()
			if len(decided) != 1 || decided[0].Stage != core.StateStaging || decided[0].Class != tt.wantClass || decided[0].Retryable() {
				t.Fatalf("failure = %+v", decided)
			}
			if len(h.pins.pinRequests()) != 0 {
				t.Error("a failed staging step pinned")
			}
			if _, unstaged := h.stager.calls(); len(unstaged) != 1 {
				t.Errorf("unstaged %v, want the run torn down once", unstaged)
			}
		})
	}
}

func TestHandleStagingTimeout(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	h.stager.setReady(false)
	d := h.store.add(deploy())
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	h.clock.Advance(stagingTimeout)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	got := h.store.deployment(d.ID)
	if got.State != core.StateFailed || !strings.Contains(got.FailureReason, "did not pass its staging gates within 30m0s") {
		t.Fatalf("deployment = %s %q", got.State, got.FailureReason)
	}
	if _, unstaged := h.stager.calls(); len(unstaged) != 1 {
		t.Errorf("unstaged %v", unstaged)
	}
}

func TestHandleStagingTimeoutNamesWhatWasPending(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	h.stager.setReady(true)
	h.gates.set(core.GatePhaseStaging, pending())
	d := h.store.add(deploy())
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	h.store.mu.Lock()
	h.store.gateResults = append(h.store.gateResults, core.GateResult{
		DeploymentID: d.ID,
		Name:         "staging-health",
		Phase:        core.GatePhaseStaging,
		Status:       core.GatePending,
		Message:      "waiting for Argo CD Application argocd/blog-stage: sync Synced, health Progressing: Cluster is recovering",
	})
	h.store.mu.Unlock()

	h.clock.Advance(stagingTimeout)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	got := h.store.deployment(d.ID)
	want := "did not pass its staging gates within 30m0s; last seen: staging-health: waiting for Argo CD Application argocd/blog-stage: sync Synced, health Progressing: Cluster is recovering"
	if got.State != core.StateFailed || !strings.Contains(got.FailureReason, want) {
		t.Fatalf("deployment = %s %q, want reason containing %q", got.State, got.FailureReason, want)
	}
}

func TestHandleStagingTimeoutNamesTheApplicationDetail(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	h.stager.setReady(false)
	h.stager.detail = "Argo CD Application argocd/blog-stage is OutOfSync"
	d := h.store.add(deploy())
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	h.clock.Advance(stagingTimeout)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	got := h.store.deployment(d.ID)
	want := "within 30m0s; last seen: Argo CD Application argocd/blog-stage is OutOfSync"
	if got.State != core.StateFailed || !strings.Contains(got.FailureReason, want) {
		t.Fatalf("deployment = %s %q, want reason containing %q", got.State, got.FailureReason, want)
	}
}

func TestHandleStagingTransientErrorsBackOff(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	h.stager.stageErr = errors.New("github is down")
	d := h.store.add(deploy())

	_, err := h.run(t, t.Context(), d.ID)
	if err == nil || !strings.Contains(err.Error(), "github is down") {
		t.Fatalf("Handle error = %v, want the transient error for the runner to back off", err)
	}
	if got := h.store.deployment(d.ID).State; got != core.StateStaging {
		t.Fatalf("state = %s, want staging", got)
	}
}

func TestHandleStagingHoldsBeforeThePinUnderAFreeze(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	h.lock = &fakeStagingLock{store: h.store}
	h.lock.freeze(true)
	d := h.store.add(deploy())

	result, err := h.run(t, t.Context(), d.ID)
	if err != nil || result.RequeueAfter != engine.DefaultBeforePollInterval {
		t.Fatalf("Handle under a freeze = %+v, %v", result, err)
	}
	if got := h.store.deployment(d.ID).State; got != core.StateStaging {
		t.Fatalf("state = %s, want staging", got)
	}
	if _, unstaged := h.stager.calls(); len(unstaged) != 1 {
		t.Fatalf("unstaged %v; want the environment torn down while held", unstaged)
	}

	h.clock.Advance(2 * stagingTimeout)
	result, err = h.run(t, t.Context(), d.ID)
	if err != nil || result.RequeueAfter != engine.DefaultBeforePollInterval {
		t.Fatalf("Handle still frozen past staging.timeout = %+v, %v", result, err)
	}
	staged, _ := h.stager.calls()
	if len(staged) != 1 {
		t.Fatalf("staged %d times; a held deployment must not stage again", len(staged))
	}
	if n := len(h.gates.runs); n != 1 {
		t.Fatalf("staging gates evaluated %d times; a held deployment must not run them again", n)
	}

	h.lock.freeze(false)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle after the freeze: %v", err)
	}
	if got := h.store.deployment(d.ID).State; got != core.StateSucceeded {
		t.Fatalf("state = %s, want succeeded", got)
	}
}

func TestHandleStagingRechecksTheSharedApplicationBeforeThePin(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		health     core.HealthStatus
		failed     []core.Deployment
		wantFailed bool
	}{
		{name: "degraded after a peer's failed pin", health: core.HealthDegraded, failed: []core.Deployment{failedPin(41, "prometheus")}, wantFailed: true},
		{name: "missing after a peer's failed pin", health: core.HealthMissing, failed: []core.Deployment{failedPin(41, "prometheus")}, wantFailed: true},
		{name: "healthy again", health: core.HealthHealthy, failed: []core.Deployment{failedPin(41, "prometheus")}},
		{name: "fix of the failed app", health: core.HealthDegraded, failed: []core.Deployment{failedPin(41, "prometheus"), failedPin(40, "blog")}},
		{name: "no failed peer", health: core.HealthDegraded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := stagedHarness()
			shared := &fakeShared{}
			h.options.Shared = shared
			h.lock = &fakeStagingLock{store: h.store}
			h.lock.freeze(true)
			d := h.store.add(deploy())

			if _, err := h.run(t, t.Context(), d.ID); err != nil {
				t.Fatalf("Handle under a freeze: %v", err)
			}
			if got := h.store.deployment(d.ID).State; got != core.StateStaging {
				t.Fatalf("state = %s, want staging", got)
			}

			shared.failed = tt.failed
			h.sync.health = []core.Health{{Status: tt.health}}
			h.lock.freeze(false)
			if _, err := h.run(t, t.Context(), d.ID); err != nil {
				t.Fatalf("Handle after the freeze: %v", err)
			}
			got := h.store.deployment(d.ID)
			if !tt.wantFailed {
				if got.State != core.StateSucceeded {
					t.Errorf("deployment = %s %q, want succeeded", got.State, got.FailureReason)
				}
				return
			}
			want := "Argo CD Application already " + string(tt.health) + " (last failure: app prometheus, deployment #1); roll back or fix prometheus, then deploy again"
			if got.State != core.StateFailed || got.FailureReason != want {
				t.Errorf("deployment = %s %q, want failed %q", got.State, got.FailureReason, want)
			}
			if pins := h.pins.pinRequests(); len(pins) != 0 {
				t.Errorf("pin requests = %+v, want none", pins)
			}
			if abandoned := h.pins.abandoned(); len(abandoned) != 0 {
				t.Errorf("abandoned pins = %+v, want none", abandoned)
			}
		})
	}
}

func TestHandleStagingRetriesTheSharedApplicationCheckBeforeWritingThePin(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"failed pins", "health"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := stagedHarness()
			shared := &fakeShared{}
			h.options.Shared = shared
			h.lock = &fakeStagingLock{store: h.store}
			h.lock.freeze(true)
			d := h.store.add(deploy())
			if _, err := h.run(t, t.Context(), d.ID); err != nil {
				t.Fatalf("Handle under a freeze: %v", err)
			}

			shared.failed = []core.Deployment{failedPin(41, "prometheus")}
			h.sync.health = []core.Health{{Status: core.HealthDegraded}}
			outage := errors.New("argo is down")
			if name == "failed pins" {
				shared.err = outage
			} else {
				h.sync.healthE = outage
			}
			h.lock.freeze(false)
			if _, err := h.run(t, t.Context(), d.ID); !errors.Is(err, outage) {
				t.Fatalf("Handle during the outage = %v, want %v", err, outage)
			}
			if got := h.store.deployment(d.ID).State; got != core.StatePinning {
				t.Fatalf("state = %s, want pinning", got)
			}
			if pins := h.pins.pinRequests(); len(pins) != 0 {
				t.Fatalf("pin requests = %+v before the check passed, want none", pins)
			}

			shared.err = nil
			h.sync.healthE = nil
			if _, err := h.run(t, t.Context(), d.ID); err != nil {
				t.Fatalf("Handle on retry: %v", err)
			}
			if got := h.store.deployment(d.ID); got.State != core.StateFailed || !strings.HasPrefix(got.FailureReason, "Argo CD Application already degraded") {
				t.Errorf("deployment = %s %q, want failed on the unhealthy Application", got.State, got.FailureReason)
			}
			if pins := h.pins.pinRequests(); len(pins) != 0 {
				t.Errorf("pin requests = %+v, want none", pins)
			}
		})
	}
}

func TestHandleStagingWithoutStagingConfigured(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	d := h.store.add(deploy())
	h.stager.setReady(false)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	delete(h.staged, target)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	got := h.store.deployment(d.ID)
	if got.State != core.StateFailed || !strings.Contains(got.FailureReason, "staging is not enabled for app blog") {
		t.Fatalf("deployment = %s %q", got.State, got.FailureReason)
	}
	if _, unstaged := h.stager.calls(); len(unstaged) != 1 {
		t.Errorf("unstaged %v", unstaged)
	}
}

func TestCancelledTearsDownAStagingRun(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	h.stager.setReady(false)
	staging := h.store.add(deploy())
	if _, err := h.run(t, t.Context(), staging.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	run, err := h.store.StagingRun(t.Context(), staging.ID)
	if err != nil {
		t.Fatalf("StagingRun: %v", err)
	}
	unstagedRun := h.store.add(in(core.StateResolving, deploy()))
	h.store.setState(staging.ID, core.StateCancelled)
	h.store.setState(unstagedRun.ID, core.StateCancelled)

	h.engine(t).Cancelled(t.Context(), staging.ID, unstagedRun.ID)
	if _, unstaged := h.stager.calls(); !slices.Equal(unstaged, []core.StagingRun{run}) {
		t.Fatalf("unstaged %v, want %v", unstaged, run)
	}
}

func TestHandleTearsDownAStagingRunCancelledMidStep(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	d := h.store.add(deploy())
	h.stager.onReady = func() { h.store.setState(d.ID, core.StateCancelled) }

	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := h.store.deployment(d.ID).State; got != core.StateCancelled {
		t.Fatalf("state = %s, want cancelled", got)
	}
	if _, unstaged := h.stager.calls(); len(unstaged) != 1 {
		t.Fatalf("unstaged %v, want the run torn down once", unstaged)
	}
	if len(h.pins.pinRequests()) != 0 {
		t.Fatal("a cancelled staging run pinned")
	}
}

func TestSweepStaging(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	h.stager.setReady(false)
	live := h.store.add(deploy())
	if _, err := h.run(t, t.Context(), live.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	liveRun, err := h.store.StagingRun(t.Context(), live.ID)
	if err != nil {
		t.Fatalf("StagingRun: %v", err)
	}
	finished := h.store.add(in(core.StateSucceeded, deploy()))
	other := deploy()
	other.Target = core.AppTarget("api")
	otherApp := h.store.add(in(core.StateStaging, other))

	file := func(run core.StagingRun, valid bool) engine.StagedFile {
		return engine.StagedFile{Repository: gitopsRepo, Branch: "doorstep-staging", Path: "staging/" + run.App + "/" + run.Environment() + ".json", Run: run, Valid: valid}
	}
	stale := liveRun
	stale.Nonce = "ffffff"
	h.stager.files = []engine.StagedFile{
		file(liveRun, true),
		file(stale, true),
		file(core.StagingRun{App: "blog", Deployment: finished.ID, Nonce: "aaaaaa"}, true),
		file(core.StagingRun{App: "blog", Deployment: otherApp.ID, Nonce: "bbbbbb"}, true),
		file(core.StagingRun{App: "blog", Deployment: 99999, Nonce: "cccccc"}, true),
		{Repository: gitopsRepo, Branch: "doorstep-staging", Path: "staging/blog/leftover.json", Run: core.StagingRun{App: "blog"}},
	}

	if err := h.engine(t).SweepStaging(t.Context()); err != nil {
		t.Fatalf("SweepStaging: %v", err)
	}
	var removed []string
	for _, f := range h.stager.removals() {
		removed = append(removed, f.Path)
	}
	var want []string
	for _, f := range h.stager.files[1:] {
		want = append(want, f.Path)
	}
	if !slices.Equal(removed, want) {
		t.Fatalf("removed %v, want %v", removed, want)
	}
	if !slices.Equal(h.stager.listed, []core.StagingLocation{stagingLocation}) {
		t.Errorf("listed with recorded locations %v, want %v", h.stager.listed, stagingLocation)
	}
}

func TestSweepStagingReportsErrorsAndContinues(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	h.stager.liveErr = errors.New("one repository unreadable")
	h.stager.files = []engine.StagedFile{{Repository: gitopsRepo, Branch: "doorstep-staging", Path: "staging/blog/leftover.json"}}
	err := h.engine(t).SweepStaging(t.Context())
	if err == nil || !strings.Contains(err.Error(), "one repository unreadable") {
		t.Fatalf("SweepStaging error = %v", err)
	}
	if len(h.stager.removals()) != 1 {
		t.Fatalf("removed %v, want the readable file removed", h.stager.removals())
	}
}

type sweepClaims struct {
	claims chan time.Duration
	grant  bool
}

func (c *sweepClaims) ClaimStagingSweep(_ context.Context, every time.Duration) (bool, error) {
	c.claims <- every
	return c.grant, nil
}

func TestRunStagingSweepClaimsOnStartAndEveryInterval(t *testing.T) {
	t.Parallel()

	h := stagedHarness()
	h.stager.files = []engine.StagedFile{{Repository: gitopsRepo, Branch: "doorstep-staging", Path: "staging/blog/leftover.json"}}
	claims := &sweepClaims{claims: make(chan time.Duration, 10), grant: true}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	e := h.engine(t)
	go func() { done <- e.RunStagingSweep(ctx, claims, 20*time.Millisecond) }()

	for range 2 {
		select {
		case every := <-claims.claims:
			if every != 20*time.Millisecond {
				t.Fatalf("claimed for %s", every)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("sweep did not claim")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunStagingSweep: %v", err)
	}
	if len(h.stager.removals()) < 1 {
		t.Fatal("claimed sweep removed nothing")
	}
}

func TestNewRequiresAStagerForStaging(t *testing.T) {
	t.Parallel()

	h := newHarness()
	_, err := engine.New(engine.Options{
		Store: h.store, Resolver: h.resolver, Pins: h.pins, Sync: h.sync, Gates: h.gates, Blocks: h.blocks,
		SyncTimeout: func(core.Target) (time.Duration, bool) { return time.Minute, true },
		Staging:     func(core.Target) engine.StagingSettings { return engine.StagingSettings{} },
	})
	want := "engine: a stager for apps that stage is required\nengine: a staging lock for apps that stage is required"
	if err == nil || err.Error() != want {
		t.Fatalf("New() error = %v, want %q", err, want)
	}
}
