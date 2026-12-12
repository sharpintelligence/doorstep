package core

import (
	"testing"
	"time"
)

func TestPriorityString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		priority Priority
		want     string
	}{
		{PriorityNormal, "normal"},
		{PriorityUrgent, "urgent"},
		{PriorityRollback, "rollback"},
		{Priority(5), "5"},
		{Priority(-1), "-1"},
	}
	for _, tt := range tests {
		if got := tt.priority.String(); got != tt.want {
			t.Errorf("Priority(%d).String() = %q, want %q", int(tt.priority), got, tt.want)
		}
	}
}

func TestPrioritiesAreOrdered(t *testing.T) {
	t.Parallel()

	ascending := []Priority{PriorityNormal, PriorityUrgent, PriorityRollback}
	for i := 1; i < len(ascending); i++ {
		if ascending[i] <= ascending[i-1] {
			t.Errorf("%s (%d) is not above %s (%d)", ascending[i], ascending[i], ascending[i-1], ascending[i-1])
		}
	}
}

func TestQueueEntryInFlight(t *testing.T) {
	t.Parallel()

	lease := time.Now().Add(time.Minute)
	tests := []struct {
		name  string
		state State
		lease *time.Time
		want  bool
	}{
		{name: "queued without lease", state: StateQueued, want: false},
		{name: "queued with live lease", state: StateQueued, lease: &lease, want: true},
		{name: "resolving", state: StateResolving, want: true},
		{name: "pinning", state: StatePinning, want: true},
		{name: "syncing", state: StateSyncing, want: true},
		{name: "verifying with lease", state: StateVerifying, lease: &lease, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := QueueEntry{Deployment: Deployment{State: tt.state}, LeaseExpiresAt: tt.lease}
			if got := e.InFlight(); got != tt.want {
				t.Errorf("InFlight() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestQueueWaitString(t *testing.T) {
	t.Parallel()

	expires := time.Date(2026, 12, 5, 15, 0, 0, 0, time.FixedZone("CET", 3600))
	tests := []struct {
		wait QueueWait
		want string
	}{
		{
			QueueWait{Reason: WaitSharedApplication, App: "grafana", DeploymentID: 41, DeploymentNumber: 7, ArgoCDApplication: "argocd/monitoring"},
			"waiting for grafana deployment #7, which shares Argo CD Application argocd/monitoring",
		},
		{
			QueueWait{Reason: WaitAppLocked, App: "blog", Lock: Lock{Owner: "alice", Reason: "maintenance", ExpiresAt: &expires}},
			"waiting for the lock on blog held by alice: maintenance, until 2026-12-05T14:00:00Z",
		},
		{QueueWait{Reason: WaitGlobalFreeze, Lock: Lock{Global: true, Owner: "bob"}}, "waiting for the global freeze held by bob"},
		{
			QueueWait{Reason: WaitGatePending, Gate: "window", GateMessage: "outside the window", RetryAt: &expires},
			"waiting for before gate window: outside the window, retried at 2026-12-05T14:00:00Z",
		},
		{QueueWait{Reason: WaitGatePending, Gate: "approval"}, "waiting for before gate approval"},
		{
			QueueWait{Reason: WaitPromoteAfter, App: "controller", DeploymentID: 41, DeploymentNumber: 7, CommitSHA: "0123456789abcdef0123456789abcdef01234567"},
			"waiting for controller deployment #7 to finish first (promote.after)",
		},
		{
			QueueWait{Reason: WaitPromoteAfter, App: "controller", CommitSHA: "0123456789abcdef0123456789abcdef01234567", TimeoutAt: &expires},
			"waiting for controller to queue its promotion of 0123456789ab (promote.after), until 2026-12-05T14:00:00Z",
		},
	}
	for _, tt := range tests {
		if got := tt.wait.String(); got != tt.want {
			t.Errorf("String() = %q, want %q", got, tt.want)
		}
	}
}

func TestBindingLock(t *testing.T) {
	t.Parallel()

	soon := time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)
	later := soon.Add(time.Hour)
	global := Lock{Global: true, Owner: "global", ExpiresAt: &soon}
	app := Lock{Owner: "app", ExpiresAt: &later}
	forever := Lock{Owner: "forever"}
	tests := []struct {
		locks []Lock
		want  string
	}{
		{nil, ""},
		{[]Lock{global}, "global"},
		{[]Lock{global, app}, "app"},
		{[]Lock{app, global}, "app"},
		{[]Lock{global, forever}, "forever"},
		{[]Lock{forever, app}, "forever"},
		{[]Lock{{Global: true, Owner: "first"}, {Owner: "second"}}, "first"},
	}
	for _, tt := range tests {
		got, ok := BindingLock(tt.locks)
		if ok != (tt.want != "") || got.Owner != tt.want {
			t.Errorf("BindingLock(%v) = %q, %v; want %q", tt.locks, got.Owner, ok, tt.want)
		}
	}
}
