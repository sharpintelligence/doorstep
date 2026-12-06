package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	DefaultStagingSweepInterval = 5 * time.Minute
	StagingSweepLookback        = 24 * time.Hour
)

type StagingSettings struct {
	Enabled bool
	Timeout time.Duration
}

type StagingStatus struct {
	Exists bool
	Ready  bool
	Detail string
}

type StagedFile struct {
	Repository string
	Branch     string
	Path       string
	Run        core.StagingRun
	Valid      bool
}

type Stager interface {
	Location(d core.Deployment) (core.StagingLocation, error)
	Stage(ctx context.Context, d core.Deployment, run core.StagingRun) error
	Unstage(ctx context.Context, d core.Deployment, run core.StagingRun) error
	Ready(ctx context.Context, d core.Deployment, run core.StagingRun) (StagingStatus, error)
	Live(ctx context.Context, recorded []core.StagingLocation) ([]StagedFile, error)
	Remove(ctx context.Context, f StagedFile) error
}

type StagingLock interface {
	Held(ctx context.Context, id core.DeploymentID) (bool, error)
	Release(ctx context.Context, d core.Deployment, t Transition) (core.Deployment, bool, error)
}

type StagingSweepClaims interface {
	ClaimStagingSweep(ctx context.Context, every time.Duration) (bool, error)
}

func (e *Engine) stagingFor(t core.Target) StagingSettings {
	if e.staging == nil {
		return StagingSettings{}
	}
	return e.staging(t)
}

func (e *Engine) startStaging(ctx context.Context, d core.Deployment, digest core.Digest) (core.Deployment, Result, error) {
	location, err := e.stager.Location(d)
	if errors.Is(err, ErrPermanent) {
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "find the staging branch: " + err.Error()})
	}
	if err != nil {
		return d, Result{}, err
	}
	run, err := core.NewStagingRun(d.Target.App, d.ID)
	if err != nil {
		return d, Result{}, err
	}
	run.Location = location
	data, err := json.Marshal(map[string]string{
		core.StagingNonceEventKey:      run.Nonce,
		core.StagingRepositoryEventKey: location.Repository,
		core.StagingBranchEventKey:     location.Branch,
	})
	if err != nil {
		return d, Result{}, err
	}
	staging, err := e.store.Transition(ctx, Transition{
		ID:      d.ID,
		From:    d.State,
		To:      core.StateStaging,
		Actor:   Actor,
		Message: "resolved " + d.Image.String() + " to " + string(digest) + "; staging it as " + run.Environment(),
		Data:    data,
		Lineage: core.Lineage{Digest: digest},
	})
	if err != nil {
		return d, Result{}, err
	}
	e.logFor(staging).InfoContext(ctx, "deployment staging; waiting for its staging environment",
		slog.String("digest", string(digest)), slog.String("environment", run.Environment()))
	return staging, Result{}, nil
}

func (e *Engine) stage(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	run, err := e.store.StagingRun(ctx, d.ID)
	switch {
	case errors.Is(err, core.ErrNotFound), errors.Is(err, core.ErrInvalidStagingRun):
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "no staging run is recorded for this deployment: " + err.Error()})
	case err != nil:
		return d, Result{}, err
	}
	settings := e.stagingFor(d.Target)
	if !settings.Enabled || e.stager == nil {
		return e.failStaging(ctx, d, run, Failure{Class: core.FailureConfiguration, Reason: "staging is not enabled for app " + d.Target.App})
	}
	held, err := e.stagingLock.Held(ctx, d.ID)
	if err != nil {
		return d, Result{}, fmt.Errorf("read the staging hold: %w", err)
	}
	if !held {
		next, result, passed, err := e.runStaging(ctx, d, run, settings)
		if !passed {
			return next, result, err
		}
	}
	return e.releaseStaging(ctx, d, run)
}

func (e *Engine) runStaging(ctx context.Context, d core.Deployment, run core.StagingRun, settings StagingSettings) (core.Deployment, Result, bool, error) {
	elapsed, err := e.elapsed(ctx, d)
	if err != nil {
		return d, Result{}, false, err
	}
	if elapsed >= settings.Timeout {
		next, result, err := e.failStaging(ctx, d, run, Failure{
			Class:  core.FailureUnknown,
			Reason: e.stagingTimeoutReason(ctx, d, run, settings.Timeout),
		})
		return next, result, false, err
	}
	status, err := e.stager.Ready(ctx, d, run)
	if err == nil && !status.Exists {
		if err := e.stager.Stage(ctx, d, run); err != nil {
			next, result, err := e.stagingError(ctx, d, run, err, "stage "+run.Environment())
			return next, result, false, err
		}
		status, err = e.stager.Ready(ctx, d, run)
	}
	if err != nil {
		next, result, err := e.stagingError(ctx, d, run, err, "read the staging Application "+run.Environment())
		return next, result, false, err
	}
	if !status.Ready {
		e.logFor(d).DebugContext(ctx, "waiting for the staging Application",
			slog.String("environment", run.Environment()), slog.String("detail", status.Detail), slog.Duration("retry_in", e.verifyPoll))
		return d, Result{RequeueAfter: e.verifyPoll}, false, nil
	}
	outcome, err := e.gates.EvaluateStaging(ctx, d, run)
	if err != nil {
		return d, Result{}, false, fmt.Errorf("evaluate staging gates: %w", err)
	}
	switch outcome.Status {
	case core.GatePassed, core.GateSkipped:
		return d, Result{}, true, nil
	case core.GateFailed:
		next, result, err := e.failStaging(ctx, d, run, Failure{Class: core.FailureVersion, Reason: "staging gates failed: " + gateSummary(outcome), Gates: &outcome})
		return next, result, false, err
	case core.GatePending:
		e.logFor(d).DebugContext(ctx, "staging gates pending", slog.Duration("retry_in", e.verifyPoll))
		return d, Result{RequeueAfter: e.verifyPoll}, false, nil
	default:
		return d, Result{}, false, fmt.Errorf("staging gates returned unknown status %q", outcome.Status)
	}
}

func (e *Engine) stagingTimeoutReason(ctx context.Context, d core.Deployment, run core.StagingRun, timeout time.Duration) string {
	reason := fmt.Sprintf("staging %s did not pass its staging gates within %s", run.Environment(), timeout)
	var waiting []string
	status, err := e.stager.Ready(ctx, d, run)
	if err != nil {
		e.logFor(d).WarnContext(ctx, "read the staging Application for the timeout reason", slog.Any("error", err))
	} else if !status.Ready && status.Detail != "" {
		waiting = append(waiting, status.Detail)
	}
	results, err := e.store.ListGateResults(ctx, d.ID)
	if err != nil {
		e.logFor(d).WarnContext(ctx, "read the staging gate results for the timeout reason", slog.Any("error", err))
	} else {
		for _, r := range results {
			if r.Phase == core.GatePhaseStaging && r.Status == core.GatePending && r.Message != "" {
				waiting = append(waiting, r.Name+": "+r.Message)
			}
		}
	}
	if len(waiting) == 0 {
		return reason
	}
	return reason + "; last seen: " + strings.Join(waiting, "; ")
}

func (e *Engine) stagingError(ctx context.Context, d core.Deployment, run core.StagingRun, err error, action string) (core.Deployment, Result, error) {
	if errors.Is(err, ErrPermanent) {
		return e.failStaging(ctx, d, run, Failure{Class: core.FailureConfiguration, Reason: action + ": " + err.Error()})
	}
	return d, Result{}, fmt.Errorf("%s: %w", action, err)
}

func (e *Engine) releaseStaging(ctx context.Context, d core.Deployment, run core.StagingRun) (core.Deployment, Result, error) {
	pinning, released, err := e.stagingLock.Release(ctx, d, Transition{
		ID:      d.ID,
		From:    core.StateStaging,
		To:      core.StatePinning,
		Actor:   Actor,
		Message: "staging gates passed",
	})
	if err != nil {
		return d, Result{}, err
	}
	e.unstage(ctx, d, run)
	if !released {
		e.logFor(d).InfoContext(ctx, "staging passed; holding before the pin until its staging-lock gate passes", slog.Duration("retry_in", e.beforePoll))
		return d, Result{RequeueAfter: e.beforePoll}, nil
	}
	unhealthy, err := e.unhealthyAfterPeerFailure(ctx, pinning)
	if err != nil {
		return pinning, Result{}, err
	}
	if unhealthy != "" {
		return e.fail(ctx, pinning, Failure{Class: core.FailureTransient, Reason: unhealthy, KeepPin: true})
	}
	e.logFor(pinning).InfoContext(ctx, "staging passed; pinning", slog.String("environment", run.Environment()))
	return pinning, Result{}, nil
}

func (e *Engine) failStaging(ctx context.Context, d core.Deployment, run core.StagingRun, f Failure) (core.Deployment, Result, error) {
	next, result, err := e.fail(ctx, d, f)
	if err == nil && next.State.Terminal() {
		e.unstage(ctx, next, run)
	}
	return next, result, err
}

func (e *Engine) unstage(ctx context.Context, d core.Deployment, run core.StagingRun) {
	if e.stager == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.cleanupTimeout)
	defer cancel()
	if err := e.stager.Unstage(ctx, d, run); err != nil {
		e.logFor(d).WarnContext(ctx, "tear down the staging environment; the sweep will retry",
			slog.String("environment", run.Environment()), slog.String("error", err.Error()))
	}
}

func (e *Engine) unstageStopped(ctx context.Context, d core.Deployment) {
	if e.stager == nil {
		return
	}
	run, err := e.store.StagingRun(ctx, d.ID)
	switch {
	case errors.Is(err, core.ErrNotFound):
		return
	case err != nil:
		e.logFor(d).WarnContext(ctx, "read the staging run of a stopped deployment; the sweep will tear it down", slog.String("error", err.Error()))
		return
	}
	e.unstage(ctx, d, run)
}

func (e *Engine) SweepStaging(ctx context.Context) error {
	if e.stager == nil {
		return nil
	}
	recorded, err := e.store.StagingLocations(ctx, StagingSweepLookback)
	if err != nil {
		return fmt.Errorf("list the staging branches of recent runs: %w", err)
	}
	files, listErr := e.stager.Live(ctx, recorded)
	errs := []error{listErr}
	for _, f := range files {
		live, err := e.stagingLive(ctx, f)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if live {
			continue
		}
		if err := e.stager.Remove(ctx, f); err != nil {
			errs = append(errs, fmt.Errorf("remove %s from %s@%s: %w", f.Path, f.Repository, f.Branch, err))
			continue
		}
		e.logger.InfoContext(ctx, "removed a staging environment no deployment is staging",
			slog.String("repository", f.Repository), slog.String("branch", f.Branch), slog.String("path", f.Path))
	}
	return errors.Join(errs...)
}

func (e *Engine) stagingLive(ctx context.Context, f StagedFile) (bool, error) {
	if !f.Valid {
		return false, nil
	}
	d, err := e.store.Get(ctx, f.Run.Deployment)
	switch {
	case errors.Is(err, core.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	case d.State != core.StateStaging || d.Target.App != f.Run.App:
		return false, nil
	}
	run, err := e.store.StagingRun(ctx, d.ID)
	switch {
	case errors.Is(err, core.ErrNotFound), errors.Is(err, core.ErrInvalidStagingRun):
		return false, nil
	case err != nil:
		return false, err
	}
	return run.Nonce == f.Run.Nonce, nil
}

func (e *Engine) RunStagingSweep(ctx context.Context, claims StagingSweepClaims, every time.Duration) error {
	if every <= 0 {
		every = DefaultStagingSweepInterval
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		e.sweepOnce(ctx, claims, every)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (e *Engine) sweepOnce(ctx context.Context, claims StagingSweepClaims, every time.Duration) {
	claimed, err := claims.ClaimStagingSweep(ctx, every)
	if err != nil {
		if ctx.Err() == nil {
			e.logger.WarnContext(ctx, "claim the staging sweep", slog.String("error", err.Error()))
		}
		return
	}
	if !claimed {
		return
	}
	sweepCtx, cancel := context.WithTimeout(ctx, every)
	defer cancel()
	if err := e.SweepStaging(sweepCtx); err != nil && ctx.Err() == nil {
		e.logger.WarnContext(ctx, "staging sweep", slog.String("error", err.Error()))
	}
}
