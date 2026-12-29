package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const noPinCommitMessage = "pin already current; no pin commit to wait for"

func (e *Engine) admit(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	if _, ok := e.syncTimeout(d.Target); !ok {
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "app " + d.Target.App + " is not configured"})
	}
	if e.order != nil && d.Kind == core.KindDeploy {
		order, err := e.order.PromotionOrder(ctx, d)
		switch {
		case err != nil:
			return d, Result{}, fmt.Errorf("check promote.after: %w", err)
		case order.Refusal != "":
			return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: order.Refusal})
		case order.Wait != nil:
			e.logFor(d).DebugContext(ctx, "waiting for another app's promotion", slog.String("wait", order.Wait.String()))
			return d, Result{RequeueAfter: DefaultOrderPollInterval}, nil
		}
	}
	outcome, err := e.gates.Evaluate(ctx, d, core.GatePhaseBefore, e.leaseHolder)
	if err != nil {
		return d, Result{}, fmt.Errorf("evaluate before gates: %w", err)
	}
	switch outcome.Status {
	case core.GatePassed, core.GateSkipped:
	case core.GateFailed:
		return e.fail(ctx, d, Failure{Class: core.FailureUnknown, Reason: "before gates failed: " + gateSummary(outcome), Gates: &outcome})
	case core.GatePending, core.GateNotEvaluated:
		e.logFor(d).DebugContext(ctx, "before gates pending", slog.Duration("retry_in", e.beforePoll))
		return d, Result{RequeueAfter: e.beforePoll}, nil
	default:
		return d, Result{}, fmt.Errorf("before gates returned unknown status %q", outcome.Status)
	}
	unhealthy, err := e.unhealthyAfterPeerFailure(ctx, d)
	if err != nil {
		return d, Result{}, err
	}
	if unhealthy != "" {
		return e.fail(ctx, d, Failure{Class: core.FailureTransient, Reason: unhealthy})
	}
	started, err := e.transition(ctx, d, core.StateResolving, "before gates passed", core.Lineage{})
	if err != nil {
		return d, Result{}, err
	}
	e.logFor(started).InfoContext(ctx, "deployment started")
	e.metrics.DeploymentStarted(started.Target.App)
	e.notify(ctx, core.NotificationDeployStarted, started, "")
	return started, Result{}, nil
}

func (e *Engine) unhealthyAfterPeerFailure(ctx context.Context, d core.Deployment) (string, error) {
	if e.shared == nil || d.Kind != core.KindDeploy {
		return "", nil
	}
	failed, err := e.shared.FailedPins(ctx, d.Target)
	if err != nil {
		return "", fmt.Errorf("read failed deploys of apps sharing the Argo CD Application: %w", err)
	}
	if len(failed) == 0 || slices.ContainsFunc(failed, func(f core.Deployment) bool { return f.Target == d.Target }) {
		return "", nil
	}
	health, err := e.sync.Health(ctx, d.Target)
	if err != nil {
		return "", fmt.Errorf("read the health of the Argo CD Application: %w", err)
	}
	if !slices.Contains([]core.HealthStatus{core.HealthDegraded, core.HealthMissing, core.HealthSuspended}, health.Status) {
		return "", nil
	}
	last := failed[0]
	return fmt.Sprintf("Argo CD Application already %s (last failure: app %s, deployment %s); roll back or fix %s, then deploy again",
		health.Status, last.Target.App, last.Number.Ref(), last.Target.App), nil
}

func (e *Engine) resolve(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	if d.Promoted() {
		return e.withPromoter(ctx, d, e.resolvePromotion)
	}
	if d.Kind == core.KindRollback {
		if d.Digest == "" {
			return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "rollback has no digest to pin"})
		}
		return e.startPinning(ctx, d, resolvedMessage(d), core.Lineage{Digest: d.Digest, Images: d.Images})
	}
	candidate, limit, name := d, e.resolveTimeout, d.Image.String()
	var err error
	if e.images != nil && e.images.Several(d.Target) {
		limit, name = max(limit, e.images.Timeout(d.Target)), "the images of "+commitName(d.Commit)
		candidate.Images, err = e.images.Resolve(ctx, d)
		candidate.Digest = candidate.Images.Digest()
	} else {
		candidate.Digest, err = e.resolver.Resolve(ctx, d.Image)
	}
	switch {
	case err == nil:
	case errors.Is(err, ErrPermanent):
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "resolve " + name + ": " + err.Error()})
	case errors.Is(err, ErrImageNotReady):
		return e.awaitImage(ctx, d, err)
	default:
		return e.retryUntilDeadline(ctx, d, limit, err, "resolve "+name)
	}
	block, found, err := e.versionBlock(ctx, candidate)
	if err != nil {
		return e.retryUntilDeadline(ctx, d, limit, err, "check blocks")
	}
	if found {
		return e.refuseBlocked(ctx, d, block)
	}
	resolved, lineage := resolvedMessage(candidate), core.Lineage{Digest: candidate.Digest, Images: candidate.Images}
	if e.stagingFor(d.Target).Enabled {
		return e.startStaging(ctx, d, resolved, lineage)
	}
	return e.startPinning(ctx, d, resolved, lineage)
}

func (e *Engine) versionBlock(ctx context.Context, d core.Deployment) (core.Block, bool, error) {
	commit := d.Commit
	for _, digest := range d.Digests() {
		block, found, err := e.blocks.Blocked(ctx, d.Target, commit, digest)
		if err != nil || found {
			return block, found, err
		}
		commit = core.Commit{}
	}
	return core.Block{}, false, nil
}

func resolvedMessage(d core.Deployment) string {
	if len(d.Images) == 0 {
		return "resolved " + d.Image.String() + " to " + string(d.Digest)
	}
	pins := make([]ImagePin, 0, len(d.Images))
	for _, i := range d.Images {
		pin := ImagePin{Repository: i.Repository, Tag: i.Tag, Digest: i.Digest}
		if d.Kind == core.KindDeploy && i.Tag != d.Commit.SHA {
			pin.Tag = ""
		}
		pins = append(pins, pin)
	}
	return "resolved " + commitName(d.Commit) + pinsNote(pins)
}

func (e *Engine) awaitImage(ctx context.Context, d core.Deployment, cause error) (core.Deployment, Result, error) {
	elapsed, err := e.elapsed(ctx, d)
	if err != nil {
		return d, Result{}, errors.Join(cause, err)
	}
	limit, image := e.resolveTimeout, d.Image.String()
	if notReady := (*ImageNotReadyError)(nil); errors.As(cause, &notReady) {
		image = notReady.Image
		if notReady.Timeout > 0 {
			limit = notReady.Timeout
		}
	}
	if elapsed >= limit {
		return e.fail(ctx, d, Failure{
			Class:  core.FailureTransient,
			Reason: fmt.Sprintf("image %s was not available within %s: %v", image, limit, cause),
		})
	}
	e.logFor(d).InfoContext(ctx, "image not ready; waiting",
		slog.String("image", image),
		slog.String("reason", cause.Error()),
		slog.Duration("retry_in", e.resolveRetry),
	)
	return d, Result{RequeueAfter: e.resolveRetry}, nil
}

func (e *Engine) pin(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	if d.Promoted() {
		return e.withPromoter(ctx, d, e.promote)
	}
	if d.Digest == "" {
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "no digest to pin"})
	}
	if e.stagingFor(d.Target).Enabled {
		unhealthy, err := e.unhealthyAfterPeerFailure(ctx, d)
		if err != nil {
			return d, Result{}, err
		}
		if unhealthy != "" {
			return e.fail(ctx, d, Failure{Class: core.FailureTransient, Reason: unhealthy, KeepPin: true})
		}
	}
	elapsed, err := e.elapsed(ctx, d)
	if err != nil {
		return d, Result{}, err
	}
	pinCtx, cancel := context.WithTimeoutCause(ctx, max(e.pinTimeout-elapsed, e.syncGrace), errPinDeadline)
	res, err := e.writePin(pinCtx, d, false)
	cancel()
	if err != nil {
		return e.pinFailed(ctx, d, err, "pin "+string(d.Digest), e.pinTimeout)
	}
	message := "pinned in " + res.Commit.Repository + "@" + res.Commit.SHA
	if res.Commit.SHA == "" {
		message = noPinCommitMessage
	}
	syncing, err := e.transition(ctx, d, core.StateSyncing, message, core.Lineage{
		PreviousDigest:   res.Previous,
		GitOpsRepository: res.Commit.Repository,
		PinCommitSHA:     res.Commit.SHA,
	}.WithImages(res.Images))
	if err != nil {
		return d, Result{}, err
	}
	e.logFor(syncing).InfoContext(ctx, "deployment pinned; waiting for Argo CD",
		slog.String("digest", string(syncing.Digest)),
		slog.String("pin_commit", res.Commit.SHA),
	)
	return syncing, Result{}, nil
}

func (e *Engine) pinFailed(ctx context.Context, d core.Deployment, err error, action string, limit time.Duration) (core.Deployment, Result, error) {
	attention := errors.Is(err, ErrNeedsAttention)
	if attention || errors.Is(err, ErrPermanent) {
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: action + ": " + err.Error(), KeepPin: attention})
	}
	return e.retryUntilDeadline(ctx, d, limit, err, action)
}

func (e *Engine) writePin(ctx context.Context, d core.Deployment, repin bool) (PinResult, error) {
	trailers, err := e.blocks.PendingTrailers(ctx, d.Target)
	if err != nil {
		return PinResult{}, fmt.Errorf("read pending block trailers: %w", err)
	}
	trailers = core.BlockTrailers{Blocks: trailers.Blocks, Unblocks: trailers.Unblocks}
	requested, err := e.store.PinPullRequest(ctx, d.ID)
	if err != nil {
		return PinResult{}, err
	}
	res, err := e.pins.Pin(ctx, PinRequest{
		Deployment: d, Digest: d.Digest, Blocks: trailers.Blocks, Unblocks: trailers.Unblocks, Repin: repin, PullRequest: requested,
		MergeRequested: func(ctx context.Context, number int) error {
			if number == requested {
				return nil
			}
			requested = number
			data := fmt.Appendf(nil, `{"step":%q,"pull_request":%d}`, core.NotePinMerge, number)
			return e.store.RecordNote(ctx, d.ID, e.leaseHolder, fmt.Sprintf("merging pin pull request #%d", number), data)
		},
	})
	if err != nil {
		return PinResult{}, err
	}
	if err := e.markMirrored(ctx, d, trailers, res); err != nil {
		return PinResult{}, err
	}
	return res, nil
}

func (e *Engine) markMirrored(ctx context.Context, d core.Deployment, pending core.BlockTrailers, res PinResult) error {
	trailers, commit := pending, res.Commit
	if !res.Changed {
		trailers = pending.Within(res.Carried)
	}
	if trailers.IsZero() || commit.SHA == "" {
		return nil
	}
	err := e.blocks.MarkMirrored(ctx, d.Target, trailers, commit, d.ID, e.leaseHolder)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, core.ErrLeaseLost):
		return err
	default:
		e.logFor(d).WarnContext(ctx, "mark block trailers mirrored", slog.String("commit", commit.SHA), slog.String("error", err.Error()))
		return nil
	}
}

func (e *Engine) syncStep(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	timeout, ok := e.syncTimeout(d.Target)
	if !ok {
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "app " + d.Target.App + " is not configured"})
	}
	elapsed, err := e.syncElapsed(ctx, d)
	if err != nil {
		return d, Result{}, err
	}
	if elapsed < 0 {
		e.logFor(d).DebugContext(ctx, "retry pause not over yet", slog.Duration("retry_in", -elapsed))
		return d, Result{RequeueAfter: -elapsed}, nil
	}
	if d.PinCommitSHA == "" {
		return e.awaitHealthy(ctx, d, elapsed, timeout)
	}
	status, err := e.awaitSync(ctx, d, d.PinCommitSHA, max(timeout-elapsed, e.syncGrace))
	switch {
	case err == nil:
		return e.startVerifying(ctx, d, "synced and healthy", core.Lineage{ArgoCDRevision: status.Revision})
	case ctx.Err() != nil:
		return d, Result{}, ctx.Err()
	case isSyncFailure(err):
		return e.failSync(ctx, d, status, err, timeout)
	default:
		return d, Result{}, fmt.Errorf("wait for sync: %w", err)
	}
}

func (e *Engine) startVerifying(ctx context.Context, d core.Deployment, message string, lineage core.Lineage) (core.Deployment, Result, error) {
	verifying, err := e.transition(ctx, d, core.StateVerifying, message, lineage)
	if err != nil {
		return d, Result{}, err
	}
	e.logFor(verifying).InfoContext(ctx, "deployment synced and healthy; running after gates")
	return verifying, Result{}, nil
}

func (e *Engine) syncElapsed(ctx context.Context, d core.Deployment) (time.Duration, error) {
	elapsed, err := e.elapsed(ctx, d)
	if err != nil {
		return 0, err
	}
	state, err := e.store.RetryState(ctx, d.ID)
	if err != nil {
		return 0, fmt.Errorf("read the retry state of deployment %d: %w", d.ID, err)
	}
	return elapsed - state.Delay, nil
}

func (e *Engine) awaitSync(ctx context.Context, d core.Deployment, revision string, wait time.Duration) (core.SyncStatus, error) {
	req, err := e.syncRequest(ctx, d, revision)
	if err != nil {
		return core.SyncStatus{}, err
	}
	waitCtx, cancel := context.WithTimeoutCause(ctx, wait, errSyncDeadline)
	status, err := e.sync.WaitSynced(waitCtx, req, e.argoCDNotes(ctx, d, revision).observe)
	ownDeadline := errors.Is(context.Cause(waitCtx), errSyncDeadline)
	cancel()
	if err == nil || ctx.Err() != nil || !ownDeadline {
		return status, err
	}
	return e.finalCheck(ctx, req, status)
}

func (e *Engine) syncRequest(ctx context.Context, d core.Deployment, revision string) (SyncRequest, error) {
	req := SyncRequest{Target: d.Target, Revision: revision}
	if d.Kind == core.KindDeploy {
		req.Digests = d.NewDigests()
	}
	pinning, err := e.store.TimeInState(ctx, d.ID, core.StatePinning)
	if err != nil {
		return req, fmt.Errorf("read when deployment %d started pinning: %w", d.ID, err)
	}
	req.Since = e.now().Add(-pinning)
	return req, nil
}

func (e *Engine) finalCheck(ctx context.Context, req SyncRequest, last core.SyncStatus) (core.SyncStatus, error) {
	checkCtx, cancel := context.WithTimeout(ctx, e.cleanupTimeout)
	defer cancel()
	status, err := e.sync.Check(checkCtx, req)
	switch {
	case ctx.Err() != nil:
		return last, ctx.Err()
	case err == nil && status.Ready():
		return status, nil
	case err == nil:
		return status, fmt.Errorf("%w: %w", core.ErrSyncTimeout, errSyncDeadline)
	case errors.Is(err, core.ErrSyncTargetNotFound), errors.Is(err, core.ErrSyncForbidden), errors.Is(err, core.ErrSyncFailed):
		return status, err
	}
	if last.Failure == nil {
		last.Failure = &core.SyncFailure{Reason: core.SyncReasonUnavailable, Class: core.SyncReasonUnavailable.Class(true), Message: err.Error()}
	}
	return last, fmt.Errorf("%w: %w: %w", core.ErrSyncTimeout, errSyncDeadline, err)
}

func (e *Engine) awaitHealthy(ctx context.Context, d core.Deployment, elapsed, timeout time.Duration) (core.Deployment, Result, error) {
	health, err := e.sync.Health(ctx, d.Target)
	switch {
	case ctx.Err() != nil:
		return d, Result{}, ctx.Err()
	case err == nil && health.Status == core.HealthHealthy:
		return e.startVerifying(ctx, d, noPinCommitMessage, core.Lineage{})
	case errors.Is(err, core.ErrSyncTargetNotFound), errors.Is(err, core.ErrSyncForbidden):
		return e.failSync(ctx, d, core.SyncStatus{}, err, timeout)
	}
	if elapsed >= timeout {
		failure := healthFailure(health, err)
		return e.failSync(ctx, d, core.SyncStatus{Health: health, Failure: &failure}, core.ErrSyncTimeout, timeout)
	}
	attrs := []any{slog.String("health", string(health.Status)), slog.Duration("retry_in", e.verifyPoll)}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}
	e.logFor(d).DebugContext(ctx, "waiting for a healthy application", attrs...)
	return d, Result{RequeueAfter: e.verifyPoll}, nil
}

func healthFailure(health core.Health, err error) core.SyncFailure {
	if err != nil {
		return core.SyncFailure{Reason: core.SyncReasonUnavailable, Class: core.SyncReasonUnavailable.Class(true), Message: err.Error()}
	}
	reason := core.SyncReasonProgressing
	switch health.Status {
	case core.HealthDegraded:
		reason = core.SyncReasonDegraded
	case core.HealthSuspended:
		reason = core.SyncReasonSuspended
	case core.HealthMissing:
		reason = core.SyncReasonMissing
	case core.HealthHealthy, core.HealthProgressing, core.HealthUnknown:
	}
	message := health.Message
	if message == "" {
		message = "application is " + string(health.Status)
	}
	return core.SyncFailure{Reason: reason, Class: reason.Class(true), Message: message}
}

func isSyncFailure(err error) bool {
	for _, target := range []error{core.ErrSyncFailed, core.ErrSyncDegraded, core.ErrSyncCrashLooping, core.ErrSyncTimeout, core.ErrSyncTargetNotFound, core.ErrSyncForbidden} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (e *Engine) failSync(ctx context.Context, d core.Deployment, status core.SyncStatus, err error, timeout time.Duration) (core.Deployment, Result, error) {
	failure := core.SyncFailure{Reason: core.SyncReasonProgressing, Class: core.FailureUnknown, Message: "application did not settle"}
	if status.Failure != nil {
		failure = *status.Failure
	}
	var summary string
	switch {
	case failure.Reason == core.SyncReasonCheckRunFailed:
		summary = "the apply check run failed"
	case failure.Reason == core.SyncReasonNoCheckRun:
		summary = fmt.Sprintf("no apply check run completed within %s", timeout)
	case errors.Is(err, core.ErrSyncFailed):
		summary = "Argo CD sync failed"
	case errors.Is(err, core.ErrSyncDegraded):
		summary = "Argo CD Application stayed degraded after the sync"
	case errors.Is(err, core.ErrSyncCrashLooping):
		summary = "the new version's pods kept crashing during the sync"
	case errors.Is(err, core.ErrSyncTargetNotFound):
		summary = "Argo CD Application not found"
		failure = configurationFailure(failure, core.SyncReasonNotFound, err)
	case errors.Is(err, core.ErrSyncForbidden):
		summary = "reading the Argo CD Application is forbidden"
		failure = configurationFailure(failure, core.SyncReasonForbidden, err)
	default:
		summary = fmt.Sprintf("Argo CD did not sync and become healthy within %s", timeout)
	}
	return e.fail(ctx, d, Failure{
		Class:  failure.Class,
		Reason: fmt.Sprintf("%s (%s): %s", summary, failure.Reason, failure.Message),
		Sync:   &failure,
	})
}

func configurationFailure(f core.SyncFailure, reason core.SyncFailureReason, err error) core.SyncFailure {
	if f.Reason == reason {
		return f
	}
	return core.SyncFailure{Reason: reason, Class: reason.Class(true), Message: err.Error()}
}

func (e *Engine) verify(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	outcome, err := e.gates.Evaluate(ctx, d, core.GatePhaseAfter, e.leaseHolder)
	if err != nil {
		return d, Result{}, fmt.Errorf("evaluate after gates: %w", err)
	}
	switch outcome.Status {
	case core.GatePassed, core.GateSkipped:
	case core.GateFailed:
		return e.fail(ctx, d, Failure{Class: outcome.FailureClass(), Reason: "after gates failed: " + gateSummary(outcome), Gates: &outcome})
	case core.GatePending, core.GateNotEvaluated:
		e.logFor(d).DebugContext(ctx, "after gates pending", slog.Duration("retry_in", e.verifyPoll))
		return d, Result{RequeueAfter: e.verifyPoll}, nil
	default:
		return d, Result{}, fmt.Errorf("after gates returned unknown status %q", outcome.Status)
	}
	switch {
	case d.Promoted():
		return e.withPromoter(ctx, d, e.confirmStillPromoted)
	case d.Kind == core.KindRollback:
		return e.confirmRollbackPin(ctx, d)
	}
	return e.confirmStillPinned(ctx, d)
}

func (e *Engine) confirmStillPinned(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	current, err := e.pins.Current(ctx, d)
	if err != nil {
		return e.readPinFailed(ctx, d, err, "read the current pin")
	}
	if want, got := replacedPins(d, current); want != "" {
		return e.pinReplaced(ctx, d, want, got, "no digest")
	}
	ref, pinsRef, err := e.pins.SourceRef(ctx, d, "")
	if err != nil {
		return e.readPinFailed(ctx, d, err, "read the current source ref")
	}
	if !pinsRef || ref == d.Commit.SHA || d.PinCommitSHA == "" {
		return e.succeed(ctx, d)
	}
	written, _, err := e.pins.SourceRef(ctx, d, d.PinCommitSHA)
	if err != nil {
		return e.readPinFailed(ctx, d, err, "read the source ref of pin commit "+d.PinCommitSHA)
	}
	if written != d.Commit.SHA {
		return e.succeed(ctx, d)
	}
	return e.pinReplaced(ctx, d, "source ref "+d.Commit.SHA, ref, "no single source ref")
}

func replacedPins(d core.Deployment, current core.ImageSet) (string, string) {
	var want, got []string
	for _, i := range d.Deployed() {
		now, found := current.Of(i.Repository)
		if !found && len(current) == 1 {
			now = current[0]
		}
		if now.Digest == i.Digest {
			continue
		}
		if len(d.Images) == 0 {
			return string(i.Digest), string(now.Digest)
		}
		want = append(want, i.Reference())
		if now.Digest == "" {
			got = append(got, "no digest of "+i.Repository)
		} else {
			got = append(got, now.Reference())
		}
	}
	return strings.Join(want, ", "), strings.Join(got, ", ")
}

func (e *Engine) readPinFailed(ctx context.Context, d core.Deployment, err error, action string) (core.Deployment, Result, error) {
	if ctx.Err() == nil && errors.Is(err, ErrPermanent) {
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: action + ": " + err.Error()})
	}
	return e.retryUntilDeadline(ctx, d, e.verifyTimeout, err, action)
}

func (e *Engine) pinReplaced(ctx context.Context, d core.Deployment, want, got, none string) (core.Deployment, Result, error) {
	if got == "" {
		got = none
	}
	return e.fail(ctx, d, Failure{
		Class:  core.FailureUnknown,
		Reason: fmt.Sprintf("the GitOps repository no longer pins %s (it pins %s); the pin was reverted or replaced outside doorstep, so the release is not recorded as succeeded", want, got),
	})
}

func (e *Engine) confirmRollbackPin(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	elapsed, err := e.elapsed(ctx, d)
	if err != nil {
		return d, Result{}, err
	}
	pinCtx, cancel := context.WithTimeoutCause(ctx, max(e.verifyTimeout-elapsed, e.syncGrace), errPinDeadline)
	res, err := e.writePin(pinCtx, d, true)
	cancel()
	if err != nil {
		return e.pinFailed(ctx, d, err, "confirm the rollback pin "+string(d.Digest), e.verifyTimeout)
	}
	if res.Commit.SHA == "" || res.Commit.SHA == d.PinCommitSHA {
		return e.succeed(ctx, d)
	}
	if elapsed >= e.verifyTimeout {
		return e.fail(ctx, d, Failure{
			Class:  core.FailureTransient,
			Reason: fmt.Sprintf("the rollback pin was replaced and pin commit %s was not confirmed within %s", res.Commit.SHA, e.verifyTimeout),
		})
	}
	e.logFor(d).WarnContext(ctx, "rollback pin was replaced; waiting for the new pin commit",
		slog.String("commit", res.Commit.SHA),
		slog.Bool("written", res.Changed),
	)
	timeout, ok := e.syncTimeout(d.Target)
	if !ok {
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "app " + d.Target.App + " is not configured"})
	}
	status, err := e.awaitSync(ctx, d, res.Commit.SHA, max(min(timeout, e.verifyTimeout-elapsed), e.syncGrace))
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return d, Result{}, ctx.Err()
	case isSyncFailure(err):
		return e.failSync(ctx, d, status, err, timeout)
	default:
		return e.retryUntilDeadline(ctx, d, e.verifyTimeout, err, "wait for sync of pin commit "+res.Commit.SHA)
	}
	repinned := d
	repinned.PinCommitSHA = res.Commit.SHA
	repinned.GitOpsRepository = res.Commit.Repository
	if _, err := e.gates.Reevaluate(ctx, repinned, core.GatePhaseAfter, e.leaseHolder); err != nil {
		return e.retryUntilDeadline(ctx, d, e.verifyTimeout, err, "evaluate the after gates again")
	}
	updated, err := e.store.SetLineage(ctx, d.ID, core.Lineage{
		PinCommitSHA:     res.Commit.SHA,
		GitOpsRepository: res.Commit.Repository,
		ArgoCDRevision:   status.Revision,
	}, Actor, e.leaseHolder)
	if err != nil {
		return d, Result{}, err
	}
	return updated, Result{}, nil
}

func (e *Engine) succeed(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	succeeded, err := e.transition(ctx, d, core.StateSucceeded, "after gates passed", core.Lineage{})
	if err != nil {
		return d, Result{}, err
	}
	e.logFor(succeeded).InfoContext(ctx, "deployment succeeded", slog.String("digest", string(succeeded.Digest)))
	message := e.attemptsNote(ctx, succeeded)
	if succeeded.Kind == core.KindRollback {
		e.metrics.DeploymentFinished(succeeded.Target.App, OutcomeRolledBack, runDuration(succeeded))
		e.notify(ctx, core.NotificationDeployRolledBack, succeeded, message)
	} else {
		e.metrics.DeploymentFinished(succeeded.Target.App, OutcomeSucceeded, runDuration(succeeded))
		e.notify(ctx, core.NotificationDeploySucceeded, succeeded, message)
	}
	return succeeded, Result{}, nil
}

func (e *Engine) attemptsNote(ctx context.Context, d core.Deployment) string {
	state, err := e.store.RetryState(ctx, d.ID)
	if err != nil {
		e.logFor(d).WarnContext(ctx, "read the retry state of a succeeded deployment", slog.String("error", err.Error()))
		return ""
	}
	if state.Retries == 0 {
		return ""
	}
	attempt := state.Retries + 1
	return fmt.Sprintf("succeeded on attempt %d of %d", attempt, max(state.MaxAttempts, attempt))
}

func (e *Engine) retryUntilDeadline(ctx context.Context, d core.Deployment, limit time.Duration, cause error, action string) (core.Deployment, Result, error) {
	if ctx.Err() != nil || errors.Is(cause, core.ErrStateConflict) || errors.Is(cause, core.ErrLeaseLost) {
		return d, Result{}, cause
	}
	elapsed, err := e.elapsed(ctx, d)
	if err != nil {
		return d, Result{}, errors.Join(cause, err)
	}
	if elapsed < limit {
		return d, Result{}, fmt.Errorf("%s: %w", action, cause)
	}
	return e.fail(ctx, d, Failure{
		Class:   core.FailureTransient,
		Reason:  fmt.Sprintf("%s: gave up after %s: %v", action, limit, cause),
		KeepPin: errors.Is(cause, ErrPinUnverified),
	})
}

func gateSummary(outcome core.GateOutcome) string {
	var parts []string
	for _, r := range outcome.Results {
		if r.Status != core.GateFailed {
			continue
		}
		part := r.Name
		if r.Message != "" {
			part += ": " + r.Message
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "no gate reported why"
	}
	return strings.Join(parts, "; ")
}
