package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type promotedStep func(context.Context, core.Deployment) (core.Deployment, Result, error)

func (e *Engine) withPromoter(ctx context.Context, d core.Deployment, step promotedStep) (core.Deployment, Result, error) {
	if e.promoter == nil {
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "app " + d.Target.App + " has no image and is not a promoted app"})
	}
	return step(ctx, d)
}

func (e *Engine) resolvePromotion(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	limit := max(e.resolveTimeout, e.promoter.ImageTimeout(d.Target))
	pins, err := e.promoter.Pins(ctx, d)
	switch {
	case err == nil:
	case errors.Is(err, ErrImageNotReady):
		return e.awaitImage(ctx, d, err)
	case errors.Is(err, ErrPermanent):
		return e.fail(ctx, d, Failure{Class: core.FailureConfiguration, Reason: "resolve the images of " + commitName(d.Commit) + ": " + err.Error()})
	default:
		return e.retryUntilDeadline(ctx, d, limit, err, "resolve the images of "+commitName(d.Commit))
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
		return e.retryUntilDeadline(ctx, d, limit, err, "read "+commitName(d.Commit))
	}
	if d.Kind == core.KindDeploy {
		block, found, err := e.contentBlock(ctx, d, content)
		if err != nil {
			return e.retryUntilDeadline(ctx, d, limit, err, "check blocks")
		}
		if found {
			return e.refuseBlocked(ctx, d, block)
		}
	}
	version := content.Version()
	resolved, lineage := "resolved "+commitName(d.Commit)+" to content version "+version[:shortDigestLength]+pinsNote(pins), core.Lineage{ContentVersion: version}
	if d.Kind == core.KindDeploy && e.stagingFor(d.Target).Enabled {
		return e.startStaging(ctx, d, resolved, lineage)
	}
	return e.startPinning(ctx, d, resolved, lineage)
}

func pinsNote(pins []ImagePin) string {
	if len(pins) == 0 {
		return ""
	}
	names := make([]string, 0, len(pins))
	for _, p := range pins {
		names = append(names, p.String())
	}
	return "; images " + strings.Join(names, ", ")
}

func (e *Engine) promoteRollbackUnversioned(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
	return e.startPinning(ctx, d, "resolved "+commitName(d.Commit)+" without a content version", core.Lineage{})
}

func (e *Engine) startPinning(ctx context.Context, d core.Deployment, reason string, lineage core.Lineage) (core.Deployment, Result, error) {
	pinning, err := e.transition(ctx, d, core.StatePinning, reason, lineage)
	if err != nil {
		return d, Result{}, err
	}
	return pinning, Result{}, nil
}

// refuseBlocked fails a deploy a block refuses. The block is marked held first,
// so a retired block that refuses a deploy is listed as holding again; that
// mark only affects listings, so a failure to write it is logged, not retried.
func (e *Engine) refuseBlocked(ctx context.Context, d core.Deployment, block core.Block) (core.Deployment, Result, error) {
	if err := e.blocks.MarkHeld(ctx, block.ID); err != nil {
		e.logFor(d).WarnContext(ctx, "mark block held", slog.Int64("block_id", int64(block.ID)), slog.String("error", err.Error()))
	}
	return e.fail(ctx, d, Failure{Class: core.FailureVersion, Reason: (&core.BlockedError{Block: block}).Error()})
}

func (e *Engine) contentBlock(ctx context.Context, d core.Deployment, content core.Content) (core.Block, bool, error) {
	block, found, err := e.blocks.Blocked(ctx, d.Target, d.Commit, "")
	if err != nil || found {
		return block, found, err
	}
	return e.blocks.Holding(ctx, d.Target, content)
}

func (e *Engine) promote(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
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
	if err := e.markMirrored(ctx, d, trailers, res); err != nil {
		return PinResult{}, err
	}
	return res, nil
}

func (e *Engine) confirmStillPromoted(ctx context.Context, d core.Deployment) (core.Deployment, Result, error) {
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
