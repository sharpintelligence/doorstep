package checksync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const (
	ActionsApp          = "github-actions"
	ClockSkew           = time.Minute
	DefaultPollInterval = 15 * time.Second
	firstPoll           = time.Second
)

type Runs interface {
	CheckRuns(ctx context.Context, repository, sha, name string) ([]github.CheckRun, error)
}

type App struct {
	Repository string
	Check      string
}

type Options struct {
	Runs         Runs
	Apps         map[core.Target]App
	PollInterval time.Duration
	Wait         func(ctx context.Context, d time.Duration) error
	Logger       *slog.Logger
}

type Watcher struct {
	runs   Runs
	apps   map[core.Target]App
	poll   time.Duration
	wait   func(ctx context.Context, d time.Duration) error
	logger *slog.Logger
}

var _ engine.SyncWatcher = (*Watcher)(nil)

func New(opts Options) (*Watcher, error) {
	if opts.Runs == nil {
		return nil, errors.New("checksync: a check run reader is required")
	}
	apps := make(map[core.Target]App, len(opts.Apps))
	for target, app := range opts.Apps {
		if err := target.Validate(); err != nil {
			return nil, fmt.Errorf("checksync: %w", err)
		}
		if app.Repository == "" || app.Check == "" {
			return nil, fmt.Errorf("checksync: %s needs a repository and a check name", target)
		}
		apps[target] = app
	}
	w := &Watcher{runs: opts.Runs, apps: apps, poll: opts.PollInterval, wait: opts.Wait, logger: opts.Logger}
	if w.poll <= 0 {
		w.poll = DefaultPollInterval
	}
	if w.wait == nil {
		w.wait = sleep
	}
	if w.logger == nil {
		w.logger = slog.New(slog.DiscardHandler)
	}
	return w, nil
}

func (w *Watcher) Watches(t core.Target) bool {
	_, ok := w.apps[t]
	return ok
}

func (w *Watcher) Health(_ context.Context, t core.Target) (core.Health, error) {
	return core.Health{Status: core.HealthUnknown}, fmt.Errorf("checksync: %w: %s is synced by a check run and has no Argo CD Application", core.ErrSyncTargetNotFound, t)
}

func (w *Watcher) Check(ctx context.Context, req engine.SyncRequest) (core.SyncStatus, error) {
	app, err := w.app(req)
	if err != nil {
		return core.SyncStatus{}, err
	}
	runs, err := w.runs.CheckRuns(ctx, app.Repository, req.Revision, app.Check)
	if err != nil {
		return core.SyncStatus{}, fmt.Errorf("checksync: read check runs %q on %s@%s: %w", app.Check, app.Repository, req.Revision, err)
	}
	return assess(app, req, runs)
}

func (w *Watcher) WaitSynced(ctx context.Context, req engine.SyncRequest, _ func(core.SyncStatus)) (core.SyncStatus, error) {
	app, err := w.app(req)
	if err != nil {
		return core.SyncStatus{}, err
	}
	log := w.logger.With(slog.String("app", req.Target.App), slog.String("commit", req.Revision), slog.String("check", app.Check))
	last := waiting(fmt.Sprintf("check run %q on %s@%s not read yet", app.Check, app.Repository, req.Revision))
	for delay := min(firstPoll, w.poll); ; delay = min(2*delay, w.poll) {
		status, err := w.Check(ctx, req)
		switch {
		case errors.Is(err, core.ErrSyncFailed):
			log.WarnContext(ctx, "apply check run failed", slog.String("message", status.Failure.Message))
			return status, err
		case err == nil && status.Ready():
			log.InfoContext(ctx, "apply check run succeeded", slog.String("message", status.Health.Message))
			return status, nil
		case ctx.Err() != nil:
			return last, ctx.Err()
		case err != nil:
			log.WarnContext(ctx, "reading check runs failed", slog.String("error", err.Error()))
		default:
			if status.Failure.Message != last.Failure.Message {
				log.InfoContext(ctx, "waiting for the apply check run", slog.String("message", status.Failure.Message))
			}
			last = status
		}
		if err := w.wait(ctx, delay); err != nil {
			return last, err
		}
	}
}

func (w *Watcher) app(req engine.SyncRequest) (App, error) {
	if err := core.ValidateCommitSHA(req.Revision); err != nil {
		return App{}, fmt.Errorf("checksync: %w", err)
	}
	app, ok := w.apps[req.Target]
	if !ok {
		return App{}, fmt.Errorf("checksync: %w: %s is not synced by a check run", core.ErrSyncTargetNotFound, req.Target)
	}
	return app, nil
}

type startedRun struct {
	github.CheckRun
	started time.Time
}

func assess(app App, req engine.SyncRequest, runs []github.CheckRun) (core.SyncStatus, error) {
	var counted []startedRun
	for _, run := range runs {
		started, err := time.Parse(time.RFC3339, run.StartedAt)
		if err != nil || run.Name != app.Check || run.App.Slug != ActionsApp || started.Before(req.Since.Add(-ClockSkew)) {
			continue
		}
		counted = append(counted, startedRun{CheckRun: run, started: started})
	}
	if len(counted) == 0 {
		return waiting(fmt.Sprintf("no check run %q by GitHub Actions on %s@%s since the promotion", app.Check, app.Repository, req.Revision)), nil
	}
	newest := slices.MaxFunc(counted, func(a, b startedRun) int {
		return cmp.Or(a.started.Compare(b.started), cmp.Compare(a.ID, b.ID))
	})
	run := describe(newest.CheckRun)
	switch {
	case newest.Status != "completed":
		return waiting(run + " is " + newest.Status), nil
	case newest.Conclusion == "success":
		return core.SyncStatus{
			State:   core.SyncSynced,
			Reached: true,
			Health:  core.Health{Status: core.HealthHealthy, Message: run + " succeeded"},
		}, nil
	case newest.Conclusion == "failure" || newest.Conclusion == "timed_out":
		message := run + " concluded " + newest.Conclusion
		return core.SyncStatus{
			State:   core.SyncSynced,
			Reached: true,
			Health:  core.Health{Status: core.HealthDegraded, Message: message},
			Failure: &core.SyncFailure{Reason: core.SyncReasonCheckRunFailed, Class: core.SyncReasonCheckRunFailed.Class(true), Message: message},
		}, fmt.Errorf("checksync: %w: %s", core.ErrSyncFailed, message)
	default:
		return waiting(run + " concluded " + newest.Conclusion + ", which is not a result; waiting for a newer run"), nil
	}
}

func describe(run github.CheckRun) string {
	text := fmt.Sprintf("check run %q", run.Name)
	if run.HTMLURL != "" {
		text += " (" + run.HTMLURL + ")"
	}
	return text
}

func waiting(message string) core.SyncStatus {
	return core.SyncStatus{
		State:   core.SyncOutOfSync,
		Health:  core.Health{Status: core.HealthProgressing, Message: message},
		Failure: &core.SyncFailure{Reason: core.SyncReasonNoCheckRun, Class: core.SyncReasonNoCheckRun.Class(true), Message: message},
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
