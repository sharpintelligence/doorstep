package core

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

var ErrUnknownNotificationKind = errors.New("unknown notification kind")

type NotificationKind string

const (
	NotificationDeployQueued     NotificationKind = "deploy.queued"
	NotificationDeployStarted    NotificationKind = "deploy.started"
	NotificationDeployRetrying   NotificationKind = "deploy.retrying"
	NotificationDeploySucceeded  NotificationKind = "deploy.succeeded"
	NotificationDeployFailed     NotificationKind = "deploy.failed"
	NotificationDeployRolledBack NotificationKind = "deploy.rolled_back"
	NotificationDeployCancelled  NotificationKind = "deploy.cancelled"
	NotificationDeploySuperseded NotificationKind = "deploy.superseded"
	NotificationDeploySkipped    NotificationKind = "deploy.skipped"
	NotificationLockChanged      NotificationKind = "lock.changed"
	NotificationLockReminder     NotificationKind = "lock.reminder"
	NotificationMergeMisplaced   NotificationKind = "merge.misplaced"
)

func NotificationKinds() []NotificationKind {
	return []NotificationKind{
		NotificationDeployQueued,
		NotificationDeployStarted,
		NotificationDeployRetrying,
		NotificationDeploySucceeded,
		NotificationDeployFailed,
		NotificationDeployRolledBack,
		NotificationDeployCancelled,
		NotificationDeploySuperseded,
		NotificationDeploySkipped,
		NotificationLockChanged,
		NotificationLockReminder,
		NotificationMergeMisplaced,
	}
}

func DefaultNotificationKinds() []NotificationKind {
	return []NotificationKind{
		NotificationDeployStarted,
		NotificationDeployRetrying,
		NotificationDeploySucceeded,
		NotificationDeployFailed,
		NotificationDeployRolledBack,
		NotificationLockChanged,
		NotificationLockReminder,
		NotificationMergeMisplaced,
	}
}

func ParseNotificationKind(s string) (NotificationKind, error) {
	kind := NotificationKind(s)
	if !kind.Valid() {
		return "", fmt.Errorf("%w: %q", ErrUnknownNotificationKind, s)
	}
	return kind, nil
}

func (k NotificationKind) String() string {
	return string(k)
}

func (k NotificationKind) Valid() bool {
	return slices.Contains(NotificationKinds(), k)
}

func (k NotificationKind) IsDeploy() bool {
	return k.Valid() && !k.IsLock() && k != NotificationMergeMisplaced
}

func (k NotificationKind) IsLock() bool {
	return k == NotificationLockChanged || k == NotificationLockReminder
}

type LockChange string

const (
	LockAcquired LockChange = "acquired"
	LockReleased LockChange = "released"
)

func LockChanges() []LockChange {
	return []LockChange{LockAcquired, LockReleased}
}

func (c LockChange) Valid() bool {
	return slices.Contains(LockChanges(), c)
}

// MisplacedMerge is a delegated merge that landed on another branch than the one it was checked for, or, with
// ExpectedBase and ActualBase, on another commit of it. Without an ActualBranch it is not known whether the pull request
// was merged, or where.
type MisplacedMerge struct {
	PullRequest    int
	Commit         Commit
	ExpectedBranch string
	ActualBranch   string
	ExpectedBase   string
	ActualBase     string
}

type Notification struct {
	Kind       NotificationKind
	Target     Target
	Deployment *Deployment
	RollbackOf *Deployment
	Lock       *Lock
	LockChange LockChange
	Merge      *MisplacedMerge
	Actor      string
	Message    string
	OccurredAt time.Time
}

func (n Notification) Validate() error {
	if !n.Kind.Valid() {
		return fmt.Errorf("%w: %q", ErrUnknownNotificationKind, n.Kind)
	}
	errs := []error{n.Target.Validate()}
	switch {
	case n.Kind.IsDeploy():
		errs = append(errs, n.validateDeployment()...)
	case n.Kind.IsLock():
		errs = append(errs, n.validateLock()...)
	default:
		errs = append(errs, n.validateMerge()...)
	}
	if n.Merge != nil && n.Kind != NotificationMergeMisplaced {
		errs = append(errs, fmt.Errorf("%s notification must not carry a merge", n.Kind))
	}
	return errors.Join(errs...)
}

func (n Notification) validateDeployment() []error {
	var errs []error
	if n.Lock != nil || n.LockChange != "" {
		errs = append(errs, fmt.Errorf("%s notification must not carry a lock", n.Kind))
	}
	if n.Deployment == nil {
		return append(errs, fmt.Errorf("%s notification needs a deployment", n.Kind))
	}
	if n.Deployment.Target != n.Target {
		errs = append(errs, fmt.Errorf("deployment target %s does not match notification target %s", n.Deployment.Target, n.Target))
	}
	if n.Kind == NotificationDeployRolledBack {
		if n.Deployment.Kind != KindRollback {
			errs = append(errs, fmt.Errorf("%s notification needs a deployment of kind %s", n.Kind, KindRollback))
		}
		if n.RollbackOf == nil {
			errs = append(errs, fmt.Errorf("%s notification needs the deployment that was rolled back", n.Kind))
		}
	}
	if n.RollbackOf != nil {
		if n.Deployment.Kind != KindRollback {
			errs = append(errs, errors.New("only a rollback deployment may name the deployment it rolls back"))
		}
		if n.RollbackOf.Target != n.Target {
			errs = append(errs, fmt.Errorf("rolled back deployment target %s does not match notification target %s", n.RollbackOf.Target, n.Target))
		}
	}
	return errs
}

func (n Notification) validateMerge() []error {
	var errs []error
	if n.Deployment != nil || n.RollbackOf != nil || n.Lock != nil || n.LockChange != "" {
		errs = append(errs, fmt.Errorf("%s notification must not carry a deployment or a lock", n.Kind))
	}
	if n.Merge == nil {
		errs = append(errs, fmt.Errorf("%s notification needs a merge", n.Kind))
	}
	return errs
}

func (n Notification) validateLock() []error {
	var errs []error
	if n.Deployment != nil || n.RollbackOf != nil {
		errs = append(errs, fmt.Errorf("%s notification must not carry a deployment", n.Kind))
	}
	if n.Lock == nil {
		errs = append(errs, fmt.Errorf("%s notification needs a lock", n.Kind))
	} else if n.Lock.Target != n.Target {
		errs = append(errs, fmt.Errorf("lock target %s does not match notification target %s", n.Lock.Target, n.Target))
	}
	switch {
	case n.Kind == NotificationLockChanged && !n.LockChange.Valid():
		errs = append(errs, fmt.Errorf("%s notification needs a lock change of acquired or released, got %q", n.Kind, n.LockChange))
	case n.Kind == NotificationLockReminder && n.LockChange != "":
		errs = append(errs, fmt.Errorf("%s notification must not carry a lock change", n.Kind))
	}
	return errs
}
