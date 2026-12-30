package gates

import (
	"context"
	"errors"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	SyncSynced    = "Synced"
	SyncOutOfSync = "OutOfSync"
	SyncUnknown   = "Unknown"

	HealthHealthy     = "Healthy"
	HealthProgressing = "Progressing"
	HealthDegraded    = "Degraded"
	HealthSuspended   = "Suspended"
	HealthMissing     = "Missing"
	HealthUnknown     = "Unknown"

	OperationRunning     = "Running"
	OperationTerminating = "Terminating"
	OperationFailed      = "Failed"
	OperationError       = "Error"
	OperationSucceeded   = "Succeeded"
)

var (
	ErrApplicationNotFound = errors.New("argo cd application not found")
	ErrJobNotFound         = errors.New("validation job not found")

	ErrBackupRunNotFound    = errors.New("backup run not found")
	ErrBackupSourceNotFound = errors.New("backup source not found")
	ErrBackupNotConfigured  = errors.New("backup source has no backup configured")
	ErrBackupRejected       = errors.New("kubernetes rejected the backup run")
	ErrBackupRunForeign     = errors.New("backup run name already used by another run")
)

type TrackedChecks interface {
	TrackedCommits(ctx context.Context, repository, sha string) ([]core.TrackedCommit, error)
}

type LiveChecks interface {
	Checks(ctx context.Context, repository, sha string, required []string) (core.ChecksEvaluation, error)
}

type FreezeReader interface {
	Blocking(ctx context.Context, t core.Target) ([]core.Lock, error)
}

type ExternalReports interface {
	GetGateReport(ctx context.Context, id core.DeploymentID, gate string) (core.GateReport, error)
}

type ApplicationReader interface {
	Application(ctx context.Context, namespace, name string) (Application, error)
}

type DeployedApplicationReader interface {
	ApplicationReader
	DeployedApplication(ctx context.Context, t core.Target, pin string) (Application, error)
}

type Application struct {
	SyncStatus            string
	Revision              string
	Revisions             []string
	Health                string
	HealthMessage         string
	OperationBehind       bool
	OperationPhase        string
	OperationStartedAt    time.Time
	OperationFinishedAt   time.Time
	LastOperation         []string
	RepositoryUnreachable string
}

type JobReader interface {
	Job(ctx context.Context, namespace, name string) (Job, error)
}

type Job struct {
	UID             string
	CreatedAt       time.Time
	Deleting        bool
	Annotations     map[string]string
	Suspended       bool
	BackoffLimit    int32
	Active          int32
	Succeeded       int32
	Failed          int32
	StartedAt       time.Time
	CompletedAt     time.Time
	Complete        bool
	FailedCondition bool
	Reason          string
	Message         string
}

type BackupRunner interface {
	StartBackup(ctx context.Context, run BackupRun) (BackupRunStatus, error)
	BackupRunStatus(ctx context.Context, run BackupRun) (BackupRunStatus, error)
	PruneBackups(ctx context.Context, prune BackupPrune) (BackupPruneResult, error)
}

type BackupRun struct {
	Source config.BackupSource
	Name   string
	Labels map[string]string
}

type BackupRunStatus struct {
	State  string
	Detail string
}

type BackupPrune struct {
	Source   config.BackupSource
	Current  string
	Selector map[string]string
	Keep     int
}

type BackupPruneResult struct {
	Deleted []string
	Skipped string
}
