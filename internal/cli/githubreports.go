package cli

import (
	"context"
	"log/slog"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const reportEndedSettled = 2 * time.Minute

type unreportedDeployments interface {
	EndedUnreported(ctx context.Context, apps []string, within, settled time.Duration, limit int) ([]core.Deployment, error)
}

type endedReporter interface {
	Apps() []string
	ReportEnded(ctx context.Context, ended []core.Deployment) (posted, failed int)
}

func reportEnded(ctx context.Context, reporter endedReporter, ended unreportedDeployments, logger *slog.Logger) {
	apps := reporter.Apps()
	if len(apps) == 0 {
		return
	}
	deployments, err := ended.EndedUnreported(ctx, apps, endedSweepWithin, reportEndedSettled, endedSweepBatch)
	if err != nil {
		warnUnlessStopped(ctx, logger, "cannot find ended deployments whose GitHub deployment may not be finished", err)
		return
	}
	if len(deployments) == 0 {
		return
	}
	posted, failed := reporter.ReportEnded(ctx, deployments)
	level := slog.LevelInfo
	if failed > 0 {
		level = slog.LevelWarn
	}
	logger.Log(ctx, level, "finished GitHub deployments of ended deployments",
		slog.Int("deployments", len(deployments)),
		slog.Int("statuses", posted),
		slog.Int("failed", failed),
	)
}
