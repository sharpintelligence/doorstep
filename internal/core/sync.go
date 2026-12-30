package core

import (
	"errors"
	"time"
)

var (
	ErrSyncTimeout        = errors.New("sync timed out")
	ErrSyncDegraded       = errors.New("application stayed degraded")
	ErrSyncCrashLooping   = errors.New("new pods kept crashing")
	ErrSyncFailed         = errors.New("sync failed")
	ErrSyncTargetNotFound = errors.New("sync target not found")
	ErrSyncUnavailable    = errors.New("sync status unavailable")
	ErrSyncForbidden      = errors.New("sync status forbidden")
)

const (
	DefaultSyncTimeout   = 10 * time.Minute
	DefaultDegradedGrace = time.Minute
)

type HealthStatus string

const (
	HealthHealthy     HealthStatus = "healthy"
	HealthProgressing HealthStatus = "progressing"
	HealthDegraded    HealthStatus = "degraded"
	HealthSuspended   HealthStatus = "suspended"
	HealthMissing     HealthStatus = "missing"
	HealthUnknown     HealthStatus = "unknown"
)

func (h HealthStatus) Valid() bool {
	switch h {
	case HealthHealthy, HealthProgressing, HealthDegraded, HealthSuspended, HealthMissing, HealthUnknown:
		return true
	default:
		return false
	}
}

type SyncState string

const (
	SyncSynced    SyncState = "synced"
	SyncOutOfSync SyncState = "out_of_sync"
	SyncUnknown   SyncState = "unknown"
)

func (s SyncState) Valid() bool {
	switch s {
	case SyncSynced, SyncOutOfSync, SyncUnknown:
		return true
	default:
		return false
	}
}

const (
	OperationRunning     = "Running"
	OperationTerminating = "Terminating"
	OperationSucceeded   = "Succeeded"
	OperationFailed      = "Failed"
	OperationError       = "Error"
)

type ResourceStatus struct {
	Group     string
	Kind      string
	Namespace string
	Name      string
	Health    HealthStatus
	Sync      string
	Message   string
}

type Health struct {
	Status     HealthStatus
	Message    string
	Resources  []ResourceStatus
	ObservedAt time.Time
}

type SyncStatus struct {
	State               SyncState
	Revision            string
	Revisions           []string
	Reached             bool
	OperationBehind     bool
	OperationPhase      string
	OperationMessage    string
	OperationStartedAt  time.Time
	OperationFinishedAt time.Time
	ReconciledAt        time.Time
	LastOperation       []string
	Health              Health
	HealthStale         bool
	Failure             *SyncFailure
}

func (s SyncStatus) OperationInProgress() bool {
	return s.OperationPhase == OperationRunning || s.OperationPhase == OperationTerminating
}

func (s SyncStatus) Ready() bool {
	return s.Reached && s.State == SyncSynced && s.Health.Status == HealthHealthy && !s.HealthStale && !s.OperationInProgress()
}

type SyncFailureReason string

const (
	SyncReasonNotObserved     SyncFailureReason = "not_observed"
	SyncReasonOutOfSync       SyncFailureReason = "out_of_sync"
	SyncReasonRunning         SyncFailureReason = "sync_running"
	SyncReasonError           SyncFailureReason = "sync_error"
	SyncReasonFailed          SyncFailureReason = "sync_failed"
	SyncReasonDegraded        SyncFailureReason = "degraded"
	SyncReasonStayedDegraded  SyncFailureReason = "stayed_degraded"
	SyncReasonCrashLooping    SyncFailureReason = "crash_looping"
	SyncReasonProgressing     SyncFailureReason = "progressing"
	SyncReasonSuspended       SyncFailureReason = "suspended"
	SyncReasonMissing         SyncFailureReason = "missing"
	SyncReasonNotFound        SyncFailureReason = "not_found"
	SyncReasonForbidden       SyncFailureReason = "forbidden"
	SyncReasonUnavailable     SyncFailureReason = "unavailable"
	SyncReasonUntracked       SyncFailureReason = "untracked_revision"
	SyncReasonRepoUnreachable SyncFailureReason = "repository_unreachable"
	SyncReasonCheckRunFailed  SyncFailureReason = "check_run_failed"
	SyncReasonNoCheckRun      SyncFailureReason = "no_check_run"
)

type FailureClass string

const (
	FailureTransient     FailureClass = "transient"
	FailureVersion       FailureClass = "version"
	FailureConfiguration FailureClass = "configuration"
	FailureUnknown       FailureClass = "unknown"
)

func (r SyncFailureReason) Class(automatedSync bool) FailureClass {
	switch r {
	case SyncReasonNotObserved, SyncReasonError, SyncReasonUnavailable, SyncReasonRepoUnreachable, SyncReasonNoCheckRun:
		return FailureTransient
	case SyncReasonDegraded, SyncReasonStayedDegraded, SyncReasonCrashLooping, SyncReasonCheckRunFailed:
		return FailureVersion
	case SyncReasonNotFound, SyncReasonForbidden, SyncReasonUntracked:
		return FailureConfiguration
	case SyncReasonOutOfSync:
		if automatedSync {
			return FailureUnknown
		}
		return FailureConfiguration
	case SyncReasonFailed, SyncReasonRunning, SyncReasonProgressing, SyncReasonSuspended, SyncReasonMissing:
		return FailureUnknown
	default:
		return FailureUnknown
	}
}

func (r SyncFailureReason) Reobservable() bool {
	return r != SyncReasonCheckRunFailed && r != SyncReasonNoCheckRun
}

type SyncFailure struct {
	Reason    SyncFailureReason
	Class     FailureClass
	Message   string
	Resources []ResourceStatus
}
