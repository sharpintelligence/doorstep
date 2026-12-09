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

type endedDeployments interface {
	SettleEndedGates(ctx context.Context, within time.Duration) (int64, error)
	EndedWithUnpostedGates(ctx context.Context, apps []string, within time.Duration, limit int) ([]core.PendingGates, error)
}

func settleEnded(ctx context.Context, mirror *notify.GateStatuses, ended endedDeployments, logger *slog.Logger) {
	gates, err := ended.SettleEndedGates(ctx, endedSweepWithin)
	if err != nil {
		warnUnlessStopped(ctx, logger, "cannot settle pending gates of ended deployments", err)
		return
	}
	var (
		unposted []core.PendingGates
		statuses int
	)
	if mirror != nil {
		unposted, err = ended.EndedWithUnpostedGates(ctx, mirror.Apps(), endedSweepWithin, endedSweepBatch)
		if err != nil {
			warnUnlessStopped(ctx, logger, "cannot find unposted gate commit statuses of ended deployments", err)
			return
		}
		statuses = mirror.SettleEnded(ctx, unposted)
	}
	level := slog.LevelDebug
	if gates > 0 || len(unposted) > 0 || statuses > 0 {
		level = slog.LevelInfo
	}
	logger.Log(ctx, level, "settled gates of ended deployments",
		slog.Int64("gates", gates),
		slog.Int("deployments", len(unposted)),
		slog.Int("statuses", statuses),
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
