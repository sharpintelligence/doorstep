package queue_test

import (
	"context"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/queue"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

const (
	parkedFor    = time.Hour
	wakeDeadline = 10 * time.Second
)

func TestRunnerWakesWhenWhatItWaitsForChanges(t *testing.T) {
	t.Parallel()

	appTarget := core.Target{App: "web", Environment: "prod"}
	freeze := func(target *core.Target) func(t *testing.T, st *store.Store, d core.Deployment) {
		return func(t *testing.T, st *store.Store, _ core.Deployment) {
			t.Helper()
			if _, _, err := st.AcquireFreeze(t.Context(), core.LockRequest{Target: target, Owner: "user:alice", Reason: "maintenance"}); err != nil {
				t.Fatalf("AcquireFreeze: %v", err)
			}
		}
	}
	tests := []struct {
		name   string
		setup  func(t *testing.T, st *store.Store, d core.Deployment)
		change func(t *testing.T, st *store.Store, d core.Deployment)
	}{
		{
			name: "gate report",
			change: func(t *testing.T, st *store.Store, d core.Deployment) {
				t.Helper()
				report := core.GateReport{DeploymentID: d.ID, Gate: "e2e", Status: core.GatePassed, ReportedBy: "token:ci"}
				audit := core.AuditEntry{
					Actor:        core.Actor{Kind: core.ActorToken, ID: "ci"},
					Role:         core.RoleReporter,
					Action:       core.AuditGateReport,
					Target:       &d.Target,
					DeploymentID: &d.ID,
				}
				if _, _, err := st.SaveGateReport(t.Context(), report, audit); err != nil {
					t.Fatalf("SaveGateReport: %v", err)
				}
			},
		},
		{
			name:  "app unfreeze",
			setup: freeze(&appTarget),
			change: func(t *testing.T, st *store.Store, d core.Deployment) {
				t.Helper()
				if _, err := st.ReleaseFreeze(t.Context(), &d.Target, "user:alice"); err != nil {
					t.Fatalf("ReleaseFreeze: %v", err)
				}
			},
		},
		{
			name:  "global unfreeze",
			setup: freeze(nil),
			change: func(t *testing.T, st *store.Store, _ core.Deployment) {
				t.Helper()
				if _, err := st.ReleaseFreeze(t.Context(), nil, "user:alice"); err != nil {
					t.Fatalf("ReleaseFreeze: %v", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			st := storetest.Open(t)
			q := queue.New(queue.Options{Store: st})
			enqueued, err := q.Enqueue(t.Context(), deployment(t, appTarget.App), queue.EnqueueOptions{})
			if err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			d := enqueued.Deployment

			handled := make(chan int, 4)
			attempts := 0
			var handle queue.Handler = func(context.Context, queue.Claimed) (queue.Result, error) {
				attempts++
				handled <- attempts
				if attempts == 1 {
					return queue.Result{RequeueAfter: parkedFor}, nil
				}
				return queue.Result{}, nil
			}
			runner := queue.NewRunner(queue.RunnerOptions{
				Source:       q,
				Listen:       q.Listen,
				WorkerID:     "worker-1",
				PollInterval: parkedFor,
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- runner.Run(ctx, handle) }()
			t.Cleanup(func() {
				cancel()
				if err := <-done; err != nil {
					t.Errorf("Run: %v", err)
				}
			})

			expectAttempt(t, handled, 1)
			waitUntilParked(t, q, appTarget.App)
			if tt.setup != nil {
				tt.setup(t, st, d)
			}
			select {
			case n := <-handled:
				t.Fatalf("attempt %d ran before anything changed", n)
			case <-time.After(300 * time.Millisecond):
			}

			tt.change(t, st, d)
			expectAttempt(t, handled, 2)
		})
	}
}

func expectAttempt(t *testing.T, handled <-chan int, want int) {
	t.Helper()
	select {
	case got := <-handled:
		if got != want {
			t.Fatalf("attempt = %d, want %d", got, want)
		}
	case <-time.After(wakeDeadline):
		t.Fatalf("attempt %d did not run within %s although the poll interval is %s", want, wakeDeadline, parkedFor)
	}
}

func waitUntilParked(t *testing.T, q *queue.Queue, app string) {
	t.Helper()
	deadline := time.Now().Add(wakeDeadline)
	for time.Now().Before(deadline) {
		entries, err := q.AppEntries(t.Context(), app)
		if err != nil {
			t.Fatalf("AppEntries: %v", err)
		}
		if len(entries) == 1 && entries[0].LeaseExpiresAt == nil && time.Until(entries[0].AvailableAt) > time.Minute {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s was not released to wait within %s", app, wakeDeadline)
}
