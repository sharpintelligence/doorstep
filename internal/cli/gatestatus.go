package cli

import (
	"context"
	"log/slog"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/metrics"
	"github.com/sharpintelligence/doorstep/internal/notify"
)

func newGateStatusMirror(catalog config.Catalog, cfg config.Config, githubApp *github.App, results notify.GateResults, logger *slog.Logger, recorder *metrics.Recorder) (*notify.GateStatuses, error) {
	if githubApp == nil {
		return nil, nil
	}
	links, err := notificationLinks(cfg)
	if err != nil {
		return nil, err
	}
	apps := make(map[string]notify.GateStatusApp, len(catalog.Apps))
	for _, a := range catalog.Apps {
		if a.Source.StatusesEnabled() {
			apps[a.Name] = notify.GateStatusApp{Messages: a.Source.StatusMessages}
		}
	}
	opts := notify.GateStatusOptions{Repos: githubApp, Results: results, Apps: apps, Links: links, Logger: logger}
	if recorder != nil {
		opts.Observer = metricsObserver{recorder: recorder}
	}
	return notify.NewGateStatuses(opts)
}

const (
	settleEndedWithin      = 7 * 24 * time.Hour
	settleEndedDeployments = 50
	settleEndedStatuses    = 200
)

type endedDeployments interface {
	EndedWithPendingGates(ctx context.Context, within time.Duration, limit int) ([]core.Deployment, error)
}

func settleEndedAtStart(mirror *notify.GateStatuses, ended endedDeployments, logger *slog.Logger) func(context.Context) error {
	return func(ctx context.Context) error {
		settleEnded(ctx, mirror, ended, logger)
		<-ctx.Done()
		return nil
	}
}

func settleEnded(ctx context.Context, mirror *notify.GateStatuses, ended endedDeployments, logger *slog.Logger) {
	deployments, err := ended.EndedWithPendingGates(ctx, settleEndedWithin, settleEndedDeployments)
	if err != nil {
		if ctx.Err() == nil {
			logger.WarnContext(ctx, "cannot find ended deployments with pending gate commit statuses", slog.Any("error", err))
		}
		return
	}
	settled := mirror.SettleEnded(ctx, deployments, settleEndedStatuses)
	logger.InfoContext(ctx, "settled pending gate commit statuses of ended deployments",
		slog.Int("deployments", len(deployments)),
		slog.Int("statuses", settled),
	)
}

func engineNotifier(notifier notify.Notifier, mirror *notify.GateStatuses) engine.Notifier {
	var all notifiers
	if notifier != nil {
		all = append(all, notifier)
	}
	if mirror != nil {
		all = append(all, mirror)
	}
	return all
}

type notifiers []notify.Notifier

func (ns notifiers) Notify(ctx context.Context, n core.Notification) {
	for _, notifier := range ns {
		notifier.Notify(ctx, n)
	}
}
