package cli

import (
	"context"
	"log/slog"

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
