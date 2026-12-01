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
	if !ok || skip.Baseline.ID == d.ID || skip.Baseline.ID == 0 {
		return d, nil
	}
	baseline := skip.Baseline.ID
	reason := skip.Reason
	superseded, err := e.store.Transition(ctx, Transition{
		ID:             d.ID,
		From:           core.StateQueued,
		To:             core.StateSuperseded,
		Actor:          Actor,
		Message:        reason,
		SupersededByID: &baseline,
	})
	if err != nil {
		return d, err
	}
	log.InfoContext(ctx, "commit changes nothing deployable; not deployed",
		slog.String("baseline", skip.Baseline.Commit.SHA),
		slog.Int64("baseline_deployment_id", int64(baseline)),
		slog.Int("files", skip.Files),
	)
	e.metrics.CommitSkipped(superseded.Target.App)
	e.metrics.DeploymentFinished(superseded.Target.App, OutcomeSuperseded, runDuration(superseded))
	e.notify(ctx, core.NotificationDeploySuperseded, superseded, reason)
	return superseded, nil
}
