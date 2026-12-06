package gates

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	labelManagedBy  = "app.kubernetes.io/managed-by"
	labelApp        = "doorstep/app"
	labelDeployment = "doorstep/deployment"
	labelGate       = "doorstep/gate"
	labelRun        = "doorstep/run"

	maxRunName = 63

	backupPruneBudget = 10 * time.Second
	backupPruneMargin = 5 * time.Second

	maxBackupPruneErrorLength = 1000
)

type runBackupGate struct {
	backupPolicy
	app    string
	source config.BackupSource
	runner BackupRunner
	now    func() time.Time
	newID  func() string
	keep   int
	logger *slog.Logger
}

type runBackupEvidence struct {
	Source      string   `json:"source"`
	Run         string   `json:"run"`
	RunID       string   `json:"run_id"`
	RequestedAt string   `json:"requested_at"`
	Created     bool     `json:"created"`
	State       string   `json:"state,omitempty"`
	Detail      string   `json:"detail,omitempty"`
	Pruned      []string `json:"pruned,omitempty"`
	PruneError  string   `json:"prune_error,omitempty"`
}

func (g runBackupGate) Evaluate(ctx context.Context, req Request) (Evaluation, error) {
	if err := ctx.Err(); err != nil {
		return Evaluation{}, err
	}
	d := req.Deployment
	if ev, skip := g.skip(d); skip {
		return ev, nil
	}
	ev := g.resume(req.Previous, d.ID)
	run := BackupRun{Source: g.source, Name: ev.Run, Labels: map[string]string{
		labelManagedBy:  "doorstep",
		labelApp:        g.app,
		labelDeployment: strconv.FormatInt(int64(d.ID), 10),
		labelGate:       g.name,
		labelRun:        ev.RunID,
	}}
	var (
		st  BackupRunStatus
		err error
	)
	if ev.Created {
		st, err = g.runner.BackupRunStatus(ctx, run)
	} else {
		st, err = g.runner.StartBackup(ctx, run)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return Evaluation{}, ctxErr
	}
	status, message := g.judge(&ev, st, err)
	if status == core.GatePassed && g.keep > 0 {
		message = g.prune(ctx, d, &ev, message)
	}
	evidence, err := marshalEvidence(ev)
	if err != nil {
		return Evaluation{}, err
	}
	return Evaluation{Status: status, Message: clean(message), Evidence: evidence}, nil
}

func (g runBackupGate) prune(ctx context.Context, d core.Deployment, ev *runBackupEvidence, message string) string {
	budget := backupPruneBudget
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)-backupPruneMargin)
	}
	pruneCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	result, err := g.runner.PruneBackups(pruneCtx, BackupPrune{
		Source:   g.source,
		Current:  ev.Run,
		Selector: map[string]string{labelManagedBy: "doorstep", labelApp: g.app},
		Keep:     g.keep,
	})
	attrs := []any{slog.Int64("deployment", int64(d.ID)), slog.String("app", g.app), slog.String("gate", g.name), slog.String("cluster", g.source.String())}
	ev.Pruned = result.Deleted
	switch n := len(result.Deleted); {
	case n == 1:
		message += "; deleted 1 older Backup"
	case n > 1:
		message += fmt.Sprintf("; deleted %d older Backups", n)
	}
	if len(result.Deleted) > 0 {
		g.logger.InfoContext(ctx, "pruned older backups", append(attrs, slog.Any("deleted", result.Deleted))...)
	}
	if result.Skipped != "" {
		g.logger.InfoContext(ctx, "backup pruning skipped", append(attrs, slog.String("reason", result.Skipped))...)
	}
	if err != nil {
		ev.PruneError = truncateRunes(err.Error(), maxBackupPruneErrorLength)
		g.logger.WarnContext(ctx, "pruning older backups failed", append(attrs, slog.Any("error", err))...)
	}
	return message
}

func (g runBackupGate) resume(prev *core.GateResult, id core.DeploymentID) runBackupEvidence {
	var last runBackupEvidence
	if prev != nil && prev.Status == core.GatePending && len(prev.Evidence) > 0 && json.Unmarshal(prev.Evidence, &last) == nil &&
		last.Run != "" && last.RunID != "" && last.State != BackupSucceeded && last.State != BackupFailed {
		return last
	}
	runID := g.newID()
	return runBackupEvidence{
		Source:      string(g.source.Kind) + " " + g.source.String(),
		Run:         runName(id, g.name, runID),
		RunID:       runID,
		RequestedAt: timestamp(g.now()),
	}
}

func runName(id core.DeploymentID, gate, runID string) string {
	suffix := "-" + runID
	prefix := "doorstep-" + strconv.FormatInt(int64(id), 10) + "-"
	if len(prefix)+len(gate)+len(suffix) > maxRunName {
		sum := sha256.Sum256([]byte(gate))
		gate = hex.EncodeToString(sum[:4])
	}
	return prefix + gate + suffix
}

func newRunID() string {
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (g runBackupGate) judge(ev *runBackupEvidence, st BackupRunStatus, err error) (core.GateStatus, string) {
	what := g.describe(ev.Run)
	switch {
	case err == nil:
	case errors.Is(err, ErrBackupRunNotFound) && ev.Created:
		ev.State = BackupFailed
		return core.GateFailed, what + " was deleted before doorstep saw it finish"
	case errors.Is(err, ErrBackupSourceNotFound), errors.Is(err, ErrBackupNotConfigured), errors.Is(err, ErrBackupRejected), errors.Is(err, ErrBackupRunForeign):
		ev.State = BackupFailed
		return core.GateFailed, err.Error()
	default:
		return core.GatePending, err.Error() + "; retrying"
	}
	ev.Created = true
	ev.State = st.State
	ev.Detail = truncateRunes(st.Detail, maxBackupReferenceLength)
	switch st.State {
	case BackupSucceeded:
		return core.GatePassed, withDetail(what+" succeeded", ev.Detail)
	case BackupFailed:
		return core.GateFailed, withDetail(what+" failed", ev.Detail)
	default:
		return core.GatePending, withDetail(what+" running", ev.Detail)
	}
}

func (g runBackupGate) describe(run string) string {
	if g.source.Kind == config.BackupCNPG {
		return fmt.Sprintf("Backup %s/%s of cluster %s", g.source.Namespace, run, g.source)
	}
	return fmt.Sprintf("Job %s/%s from CronJob %s", g.source.Namespace, run, g.source)
}
