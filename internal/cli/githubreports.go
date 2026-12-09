package cli

import (
	"context"
	"log/slog"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	reportEndedInterval = 5 * time.Minute
	reportEndedWithin   = 7 * 24 * time.Hour
	reportEndedSettled  = 2 * time.Minute
	reportEndedBatch    = 50
)

type unreportedDeployments interface {
	EndedUnreported(ctx context.Context, apps []string, within, settled time.Duration, limit int) ([]core.Deployment, error)
}

type endedReporter interface {
	Apps() []string
	ReportEnded(ctx context.Context, ended []core.Deployment) (posted, failed int)
}

func reportEndedDeployments(reporter endedReporter, ended unreportedDeployments, logger *slog.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		ticker := time.NewTicker(reportEndedInterval)
		defer ticker.Stop()
		for {
			reportEnded(ctx, reporter, ended, logger)
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
		}
	}
}

func reportEnded(ctx context.Context, reporter endedReporter, ended unreportedDeployments, logger *slog.Logger) {
	apps := reporter.Apps()
	if len(apps) == 0 {
		return
	}
	deployments, err := ended.EndedUnreported(ctx, apps, reportEndedWithin, reportEndedSettled, reportEndedBatch)
	if err != nil {
		if ctx.Err() == nil {
			logger.WarnContext(ctx, "cannot find ended deployments whose GitHub deployment may not be finished", slog.Any("error", err))
		}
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
