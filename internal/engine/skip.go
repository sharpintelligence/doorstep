package engine

import (
	"context"
	"log/slog"

	"github.com/sharpintelligence/doorstep/internal/core"
)

func (e *Engine) mayNotDeploy(c Claim) bool {
	d := c.Deployment
	automatic := d.Source == core.SourceWebhook || d.Source == core.SourcePoll
	return e.changes != nil && d.State == core.StateQueued && d.Kind == core.KindDeploy && automatic && c.Priority < core.PriorityUrgent
}

func (e *Engine) skipIfNothingDeployable(ctx context.Context, d core.Deployment) (core.Deployment, error) {
	log := e.logFor(d)
	skip, ok := e.changes.NothingDeployable(ctx, d, log)
	if !ok || skip.Baseline.ID == d.ID || (skip.Baseline.ID == 0 && !d.Promoted()) {
		return d, nil
	}
	reason := skip.Reason
	skipped, err := e.store.Transition(ctx, Transition{
		ID:      d.ID,
		From:    core.StateQueued,
		To:      core.StateSkipped,
		Actor:   Actor,
		Message: reason,
	})
	if err != nil {
		return d, err
	}
	log.InfoContext(ctx, "commit changes nothing deployable; not deployed",
		slog.String("baseline", skip.Baseline.Commit.SHA),
		slog.Int64("baseline_deployment_id", int64(skip.Baseline.ID)),
		slog.Int("files", skip.Files),
	)
	e.metrics.CommitSkipped(skipped.Target.App)
	e.metrics.DeploymentFinished(skipped.Target.App, OutcomeSkipped, runDuration(skipped))
	e.notify(ctx, core.NotificationDeploySkipped, skipped, reason)
	return skipped, nil
}
