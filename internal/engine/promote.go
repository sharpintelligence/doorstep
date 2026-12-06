package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/sharpintelligence/doorstep/internal/core"
)

func (e *Engine) resolvePromotion(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	switch {
	case e.promoter == nil:
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "app " + d.Target.App + " has no image and is not a promoted app"})
	case d.Kind == core.KindRollback:
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "rolling back a promoted app is not supported yet"})
	}
	err := e.promoter.CheckCandidate(ctx, d)
	switch {
	case err == nil:
	case errors.Is(err, ErrPermanent):
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "read " + commitName(d.Commit) + ": " + err.Error()})
	default:
		return e.retryUntilDeadline(ctx, d, e.resolveTimeout, err, "read "+commitName(d.Commit))
	}
	block, found, err := e.blocks.Blocked(ctx, d.Target, d.Commit, "")
	if err != nil {
		return e.retryUntilDeadline(ctx, d, e.resolveTimeout, err, "check blocks")
	}
	if found {
		return e.fail(ctx, d, Failure{Class: core.FailureVersion, Reason: (&core.BlockedError{Block: block}).Error()})
	}
	pinning, err := e.transition(ctx, d, core.StatePinning, "resolved "+commitName(d.Commit), core.Lineage{})
	if err != nil {
		return d, Result{}, err
	}
	return pinning, Result{}, nil
}

func (e *Engine) promote(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	if e.promoter == nil {
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "app " + d.Target.App + " has no image and is not a promoted app"})
	}
	elapsed, err := e.elapsed(ctx, d)
	if err != nil {
		return d, Result{}, err
	}
	pinCtx, cancel := context.WithTimeoutCause(ctx, max(e.pinTimeout-elapsed, e.syncGrace), errPinDeadline)
	res, err := e.promoter.Promote(pinCtx, PromoteRequest{Deployment: d, Since: e.now().Add(-elapsed)})
	cancel()
	if err != nil {
		return e.pinFailed(ctx, d, err, "promote "+commitName(d.Commit), e.pinTimeout)
	}
	syncing, err := e.transition(ctx, d, core.StateSyncing, "promoted in "+res.Commit.Repository+"@"+res.Commit.SHA, core.Lineage{
		GitOpsRepository: res.Commit.Repository,
		PinCommitSHA:     res.Commit.SHA,
	})
	if err != nil {
		return d, Result{}, err
	}
	return syncing, Result{}, nil
}

func (e *Engine) confirmStillPromoted(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	if e.promoter == nil {
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "app " + d.Target.App + " has no image and is not a promoted app"})
	}
	head, err := e.promoter.Head(ctx, d)
	switch {
	case err == nil:
	case ctx.Err() == nil && errors.Is(err, ErrPermanent):
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "read the deploy branch: " + err.Error()})
	default:
		return e.retryUntilDeadline(ctx, d, e.verifyTimeout, err, "read the deploy branch")
	}
	if head == d.PinCommitSHA {
		return e.succeed(ctx, d)
	}
	return e.fail(ctx, d, Failure{
		Class:  core.FailureUnknown,
		Reason: fmt.Sprintf("the deploy branch moved from promotion commit %s to %s outside this deployment, so the release is not recorded as succeeded", d.PinCommitSHA, head),
	})
}

func commitName(c core.Commit) string {
	return c.Repository + "@" + c.SHA
}
