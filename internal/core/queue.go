package core

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

type Priority int

const (
	PriorityNormal   Priority = 0
	PriorityUrgent   Priority = 100
	PriorityRollback Priority = 200
)

var ErrLeaseLost = errors.New("queue lease lost")

func (p Priority) String() string {
	switch p {
	case PriorityNormal:
		return "normal"
	case PriorityUrgent:
		return "urgent"
	case PriorityRollback:
		return "rollback"
	default:
		return strconv.Itoa(int(p))
	}
}

type QueueEntry struct {
	Position       int
	Deployment     Deployment
	Priority       Priority
	EnqueuedAt     time.Time
	AvailableAt    time.Time
	LeaseExpiresAt *time.Time
	Attempts       int
	WaitingFor     *QueueWait
}

type WaitReason string

const (
	WaitSharedApplication WaitReason = "shared_argocd_application"
	WaitAppLocked         WaitReason = "app_locked"
	WaitGlobalFreeze      WaitReason = "global_freeze"
	WaitGatePending       WaitReason = "gate_pending"
	WaitPromoteAfter      WaitReason = "promote_after"
)

type QueueWait struct {
	Reason            WaitReason
	App               string
	DeploymentID      DeploymentID
	DeploymentNumber  DeploymentNumber
	ArgoCDApplication string
	Lock              Lock
	Gate              string
	GateMessage       string
	RetryAt           *time.Time
	CommitSHA         string
	TimeoutAt         *time.Time
}

func (w QueueWait) String() string {
	switch w.Reason {
	case WaitSharedApplication:
		return fmt.Sprintf("waiting for %s deployment %s, which shares Argo CD Application %s", w.App, w.DeploymentNumber.Ref(), w.ArgoCDApplication)
	case WaitAppLocked, WaitGlobalFreeze:
		s := "waiting for the lock on " + w.App
		if w.Reason == WaitGlobalFreeze {
			s = "waiting for the global freeze"
		}
		s += " held by " + w.Lock.Owner
		if w.Lock.Reason != "" {
			s += ": " + w.Lock.Reason
		}
		if w.Lock.ExpiresAt != nil {
			s += ", until " + w.Lock.ExpiresAt.UTC().Format(time.RFC3339)
		}
		return s
	case WaitGatePending:
		s := "waiting for before gate " + w.Gate
		if w.GateMessage != "" {
			s += ": " + w.GateMessage
		}
		if w.RetryAt != nil {
			s += ", retried at " + w.RetryAt.UTC().Format(time.RFC3339)
		}
		return s
	case WaitPromoteAfter:
		if w.DeploymentNumber != 0 {
			return fmt.Sprintf("waiting for %s deployment %s to finish first (promote.after)", w.App, w.DeploymentNumber.Ref())
		}
		s := fmt.Sprintf("waiting for %s to queue its promotion of %s (promote.after)", w.App, ShortSHA(w.CommitSHA))
		if w.TimeoutAt != nil {
			s += ", until " + w.TimeoutAt.UTC().Format(time.RFC3339)
		}
		return s
	default:
		return "waiting"
	}
}

type PromotionOrder struct {
	Wait    *QueueWait
	Refusal string
}

func BindingLock(locks []Lock) (Lock, bool) {
	if len(locks) == 0 {
		return Lock{}, false
	}
	binding := locks[0]
	for _, l := range locks[1:] {
		switch {
		case binding.ExpiresAt == nil:
		case l.ExpiresAt == nil || l.ExpiresAt.After(*binding.ExpiresAt):
			binding = l
		}
	}
	return binding, true
}

func (e QueueEntry) InFlight() bool {
	return e.Deployment.State.Active() || e.LeaseExpiresAt != nil
}
