package cli

import (
	"context"
	"log/slog"

	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/checksync"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
)

type argoSync struct {
	watcher *argocd.Watcher
}

func (a argoSync) WaitSynced(ctx context.Context, req engine.SyncRequest, observe func(core.SyncStatus)) (core.SyncStatus, error) {
	return a.watcher.WaitSynced(ctx, req.Target, req.Revision, req.Digests, observe)
}

func (a argoSync) Check(ctx context.Context, req engine.SyncRequest) (core.SyncStatus, error) {
	return a.watcher.Check(ctx, req.Target, req.Revision)
}

func (a argoSync) Health(ctx context.Context, t core.Target) (core.Health, error) {
	return a.watcher.Health(ctx, t)
}

type syncWatchers struct {
	argocd engine.SyncWatcher
	checks *checksync.Watcher
}

func (s syncWatchers) watcher(t core.Target) engine.SyncWatcher {
	if s.checks.Watches(t) {
		return s.checks
	}
	return s.argocd
}

func (s syncWatchers) WaitSynced(ctx context.Context, req engine.SyncRequest, observe func(core.SyncStatus)) (core.SyncStatus, error) {
	return s.watcher(req.Target).WaitSynced(ctx, req, observe)
}

func (s syncWatchers) Check(ctx context.Context, req engine.SyncRequest) (core.SyncStatus, error) {
	return s.watcher(req.Target).Check(ctx, req)
}

func (s syncWatchers) Health(ctx context.Context, t core.Target) (core.Health, error) {
	return s.watcher(t).Health(ctx, t)
}

func newSyncWatchers(catalog config.Catalog, watcher *argocd.Watcher, runs checksync.Runs, logger *slog.Logger) (syncWatchers, error) {
	checks, err := checksync.New(checksync.Options{Runs: runs, Apps: checkSyncApps(catalog), Logger: logger})
	if err != nil {
		return syncWatchers{}, err
	}
	return syncWatchers{argocd: argoSync{watcher: watcher}, checks: checks}, nil
}

func checkSyncApps(catalog config.Catalog) map[core.Target]checksync.App {
	apps := map[core.Target]checksync.App{}
	for _, a := range catalog.Apps {
		if a.CheckSynced() {
			apps[core.AppTarget(a.Name)] = checksync.App{Repository: string(a.Source.Repo), Check: a.Promote.Sync.Check}
		}
	}
	return apps
}
