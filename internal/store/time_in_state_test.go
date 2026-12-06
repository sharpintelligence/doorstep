package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func setEnteredAt(t *testing.T, st *store.Store, id core.DeploymentID, state core.State, at time.Time) {
	t.Helper()
	mustExec(t, st, `UPDATE deployment_events SET occurred_at = $3 WHERE deployment_id = $1 AND to_state = $2`, id, state, at)
}

func assertTimeInState(t *testing.T, st *store.Store, id core.DeploymentID, state core.State, entered time.Time) {
	t.Helper()
	before := dbNow(t, st)
	got, err := st.TimeInState(t.Context(), id, state)
	after := dbNow(t, st)
	if err != nil || got < before.Sub(entered) || got > after.Sub(entered) {
		t.Fatalf("TimeInState = %v, %v, want between %v and %v", got, err, before.Sub(entered), after.Sub(entered))
	}
}

func TestTimeInState(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	anchor := dbNow(t, st)
	d := mustCreateIn(t, st, newDeployment("web"), core.StateSyncing)
	setEnteredAt(t, st, d.ID, core.StateSyncing, anchor.Add(-90*time.Minute))
	mustExec(t, st, `INSERT INTO deployment_events (deployment_id, app_id, type, actor, message, occurred_at)
		SELECT id, app_id, 'note', 'worker', 'later note', now() FROM deployments WHERE id = $1`, d.ID)
	cancelled := mustCreateIn(t, st, newDeployment("web"), core.StateCancelled)
	setEnteredAt(t, st, cancelled.ID, core.StateQueued, anchor.Add(-72*time.Hour))
	future := mustCreateIn(t, st, newDeployment("api"), core.StateResolving)
	setEnteredAt(t, st, future.ID, core.StateResolving, anchor.Add(2*time.Minute))

	tests := []struct {
		name    string
		id      core.DeploymentID
		state   core.State
		entered time.Time
		err     error
	}{
		{name: "entered state", id: d.ID, state: core.StateSyncing, entered: anchor.Add(-90 * time.Minute)},
		{name: "queued at creation", id: cancelled.ID, state: core.StateQueued, entered: anchor.Add(-72 * time.Hour)},
		{name: "entered on a clock ahead of the database", id: future.ID, state: core.StateResolving, entered: anchor.Add(2 * time.Minute)},
		{name: "never entered", id: d.ID, state: core.StateVerifying, err: core.ErrNotFound},
		{name: "skipped state", id: cancelled.ID, state: core.StateResolving, err: core.ErrNotFound},
		{name: "unknown deployment", id: d.ID + cancelled.ID + future.ID + 1000, state: core.StateSyncing, err: core.ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.err == nil {
				assertTimeInState(t, st, tt.id, tt.state, tt.entered)
				return
			}
			if got, err := st.TimeInState(t.Context(), tt.id, tt.state); !errors.Is(err, tt.err) {
				t.Fatalf("TimeInState = %v, %v, want %v", got, err, tt.err)
			}
		})
	}
}

func TestTimeInStateNewestTransitionWins(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	anchor := dbNow(t, st)
	d := mustCreateIn(t, st, newDeployment("web"), core.StateResolving)
	mustExec(t, st, `UPDATE deployment_events SET occurred_at = $2 WHERE deployment_id = $1`, d.ID, anchor.Add(-2*time.Hour))
	newest := anchor.Add(-5 * time.Minute)
	mustExec(t, st, `INSERT INTO deployment_events (deployment_id, app_id, type, from_state, to_state, actor, occurred_at)
		SELECT id, app_id, 'transition', 'queued', 'resolving', 'worker', $2 FROM deployments WHERE id = $1`, d.ID, newest)

	assertTimeInState(t, st, d.ID, core.StateResolving, newest)
}
