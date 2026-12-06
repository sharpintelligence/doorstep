package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

func (e *Engine) resolvePromotion(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	if e.promoter == nil {
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "app " + d.Target.App + " has no image and is not a promoted app"})
	}
	content, err := e.promoter.Content(ctx, d)
	switch {
	case err == nil:
	case d.Kind == core.KindRollback && ctx.Err() == nil:
		e.logFor(d).WarnContext(ctx, "reading the rollback target's content failed; promoting it without a content version", slog.String("error", err.Error()))
		return e.promoteRollbackUnversioned(ctx, d)
	case errors.Is(err, ErrPermanent):
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "read " + commitName(d.Commit) + ": " + err.Error()})
	default:
		return e.retryUntilDeadline(ctx, d, e.resolveTimeout, err, "read "+commitName(d.Commit))
	}
	if d.Kind == core.KindDeploy {
		block, found, err := e.contentBlock(ctx, d, content)
		if err != nil {
			return e.retryUntilDeadline(ctx, d, e.resolveTimeout, err, "check blocks")
		}
		if found {
			return e.fail(ctx, d, Failure{Class: core.FailureVersion, Reason: (&core.BlockedError{Block: block}).Error()})
		}
	}
	version := content.Version()
	resolved, lineage := "resolved "+commitName(d.Commit)+" to content version "+version[:shortDigestLength], core.Lineage{ContentVersion: version}
	if d.Kind == core.KindDeploy && e.stagingFor(d.Target).Enabled {
		return e.startStaging(ctx, d, resolved, lineage)
	}
	pinning, err := e.transition(ctx, d, core.StatePinning, resolved, lineage)
	if err != nil {
		return d, Result{}, err
	}
	return pinning, Result{}, nil
}

func (e *Engine) promoteRollbackUnversioned(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	pinning, err := e.transition(ctx, d, core.StatePinning, "resolved "+commitName(d.Commit)+" without a content version", core.Lineage{})
	if err != nil {
		return d, Result{}, err
	}
	return pinning, Result{}, nil
}

func (e *Engine) contentBlock(ctx context.Context, d core.Deployment, content core.Content) (core.Block, bool, error) {
	block, found, err := e.blocks.Blocked(ctx, d.Target, d.Commit, "")
	if err != nil || found {
		return block, found, err
	}
	return e.blocks.Holding(ctx, d.Target, content)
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
	res, err := e.writePromotion(pinCtx, d, e.now().Add(-elapsed))
	cancel()
	if err != nil {
		return e.pinFailed(ctx, d, err, "promote "+commitName(d.Commit), e.pinTimeout)
	}
	message := "promoted in " + res.Commit.Repository + "@" + res.Commit.SHA
	if !res.Changed {
		message = "deploy branch already carries this content at " + res.Commit.Repository + "@" + res.Commit.SHA + "; no promotion commit written"
	}
	syncing, err := e.transition(ctx, d, core.StateSyncing, message, core.Lineage{
		GitOpsRepository: res.Commit.Repository,
		PinCommitSHA:     res.Commit.SHA,
	})
	if err != nil {
		return d, Result{}, err
	}
	return syncing, Result{}, nil
}

func (e *Engine) writePromotion(ctx context.Context, d core.Deployment, since time.Time) (PinResult, error) {
	trailers, err := e.blocks.PendingTrailers(ctx, d.Target)
	if err != nil {
		return PinResult{}, fmt.Errorf("read pending block trailers: %w", err)
	}
	trailers = core.BlockTrailers{BlockedCommits: trailers.BlockedCommits, UnblockedCommits: trailers.UnblockedCommits}
	res, err := e.promoter.Promote(ctx, PromoteRequest{Deployment: d, Since: since, Trailers: trailers})
	if err != nil {
		return PinResult{}, err
	}
	if res.Changed && !trailers.IsZero() {
		if err := e.blocks.MarkMirrored(ctx, d.Target, trailers, res.Commit); err != nil {
			e.logFor(d).WarnContext(ctx, "mark block trailers mirrored", slog.String("commit", res.Commit.SHA), slog.String("error", err.Error()))
		}
	}
	return res, nil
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
