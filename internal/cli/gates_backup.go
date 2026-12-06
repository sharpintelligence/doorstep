package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"time"

	"github.com/sharpintelligence/doorstep/internal/backups"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/gates"
	"github.com/sharpintelligence/doorstep/internal/notify"
)

func registerBackupGate(r *gates.Registry, lookupEnv LookupEnv, userAgent string, now func() time.Time, runner gates.BackupRunner, logger *slog.Logger) error {
	client := notify.NewHTTPClient()
	client.Timeout = gates.BackupRequestTimeout
	secrets := secretSource{lookupEnv: lookupEnv, readFile: config.ReadSecretFile}
	return gates.RegisterBackup(r, gates.BackupDeps{
		Client:     client,
		ReadSecret: func(ref config.SecretRef) (string, error) { return secrets.reader(ref)() },
		Sign:       notify.Sign,
		Now:        now,
		UserAgent:  userAgent,
		Runner:     runner,
		Logger:     logger,
	})
}

func catalogRunsBackups(catalog config.Catalog) bool {
	for _, app := range catalog.Apps {
		for _, gate := range slices.Concat(app.Gates.Before, app.Gates.After) {
			if _, ok := gate.BackupSource(); ok && gate.Type == config.GateBackup {
				return true
			}
		}
	}
	return false
}

func newBackupRunner(cfg config.Kubernetes, lookupEnv LookupEnv) (gates.BackupRunner, error) {
	client, err := newKubeClient(cfg, lookupEnv, os.ReadFile)
	if err != nil {
		return nil, err
	}
	runner, err := backups.New(client)
	if err != nil {
		return nil, err
	}
	return backupRunner{runner: runner}, nil
}

type backupRunner struct {
	runner *backups.Runner
}

func (b backupRunner) StartBackup(ctx context.Context, run gates.BackupRun) (gates.BackupRunStatus, error) {
	status, err := b.runner.Start(ctx, backupsRun(run))
	return gatesBackupStatus(status), gatesBackupError(err)
}

func (b backupRunner) BackupRunStatus(ctx context.Context, run gates.BackupRun) (gates.BackupRunStatus, error) {
	status, err := b.runner.Status(ctx, backupsRun(run))
	return gatesBackupStatus(status), gatesBackupError(err)
}

func (b backupRunner) PruneBackups(ctx context.Context, prune gates.BackupPrune) (gates.BackupPruneResult, error) {
	if prune.Source.Kind != config.BackupCNPG {
		return gates.BackupPruneResult{}, fmt.Errorf("pruning %s backups is not supported", prune.Source.Kind)
	}
	result, err := b.runner.Prune(ctx, backups.Prune{
		Namespace: prune.Source.Namespace,
		Cluster:   prune.Source.Name,
		Current:   prune.Current,
		Selector:  prune.Selector,
		Keep:      prune.Keep,
	})
	return gates.BackupPruneResult{Deleted: result.Deleted, Skipped: result.Skipped}, err
}

func backupsRun(run gates.BackupRun) backups.Run {
	return backups.Run{
		Kind:      backups.Kind(run.Source.Kind),
		Namespace: run.Source.Namespace,
		Source:    run.Source.Name,
		Name:      run.Name,
		Labels:    run.Labels,
	}
}

func gatesBackupStatus(status backups.Status) gates.BackupRunStatus {
	state := gates.BackupRunning
	switch status.State {
	case backups.StateSucceeded:
		state = gates.BackupSucceeded
	case backups.StateFailed:
		state = gates.BackupFailed
	case backups.StateRunning:
	}
	return gates.BackupRunStatus{State: state, Detail: status.Detail}
}

func gatesBackupError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, backups.ErrNotFound):
		return fmt.Errorf("%w: %w", gates.ErrBackupRunNotFound, err)
	case errors.Is(err, backups.ErrSourceNotFound):
		return fmt.Errorf("%w: %w", gates.ErrBackupSourceNotFound, err)
	case errors.Is(err, backups.ErrNoMethod):
		return fmt.Errorf("%w: %w", gates.ErrBackupNotConfigured, err)
	case errors.Is(err, backups.ErrRejected):
		return fmt.Errorf("%w: %w", gates.ErrBackupRejected, err)
	case errors.Is(err, backups.ErrForeign):
		return fmt.Errorf("%w: %w", gates.ErrBackupRunForeign, err)
	default:
		return err
	}
}
