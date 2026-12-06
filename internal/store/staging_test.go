package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func mustStage(t *testing.T, st *store.Store, app, nonce string) core.Deployment {
	t.Helper()
	d := mustCreateIn(t, st, newDeployment(app), core.StateResolving)
	staged, err := st.TransitionDeployment(t.Context(), store.Transition{
		ID: d.ID, From: core.StateResolving, To: core.StateStaging, Actor: "doorstep",
		Data: json.RawMessage(`{"` + core.StagingNonceEventKey + `":"` + nonce + `","` +
			core.StagingRepositoryEventKey + `":"acme/gitops","` + core.StagingBranchEventKey + `":"staging-` + app + `"}`),
		Lineage: core.Lineage{Digest: testDigest},
	})
	if err != nil {
		t.Fatalf("TransitionDeployment(-> staging): %v", err)
	}
	return staged
}

func stagingRelease(d core.Deployment, judge store.StagingVerdict) store.StagingRelease {
	return store.StagingRelease{
		Transition: store.Transition{ID: d.ID, From: core.StateStaging, To: core.StatePinning, Actor: "doorstep", Message: "staging gates passed"},
		Gate:       core.GateResult{DeploymentID: d.ID, Name: "staging-lock", Type: "lock", Phase: core.GatePhaseStaging},
		Judge:      judge,
	}
}

func lockJudge(seen *[][]core.Lock) store.StagingVerdict {
	return func(locks []core.Lock) (core.GateStatus, string, json.RawMessage, error) {
		*seen = append(*seen, locks)
		if len(locks) > 0 {
			return core.GatePending, "frozen by " + locks[0].Owner, json.RawMessage(`{"locks":[]}`), nil
		}
		return core.GatePassed, "no freeze", json.RawMessage(`{"locks":[]}`), nil
	}
}

func TestStagingRun(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustStage(t, st, "web", "a1b2c3")
	run, err := st.StagingRun(t.Context(), d.ID)
	want := core.StagingRun{App: "web", Deployment: d.ID, Nonce: "a1b2c3", Location: core.StagingLocation{Repository: "acme/gitops", Branch: "staging-web"}}
	if err != nil || run != want {
		t.Fatalf("StagingRun() = %+v, %v", run, err)
	}
	if d.Digest != testDigest || d.StartedAt == nil {
		t.Errorf("staged deployment = %+v, want the digest recorded and started", d)
	}

	other := mustCreateIn(t, st, newDeployment("api"), core.StateResolving)
	if _, err := st.StagingRun(t.Context(), other.ID); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("StagingRun() of a deployment that never staged error = %v", err)
	}
	bad := mustStage(t, st, "shop", "nope")
	if _, err := st.StagingRun(t.Context(), bad.ID); !errors.Is(err, core.ErrInvalidStagingRun) {
		t.Errorf("StagingRun() with a bad nonce error = %v", err)
	}
}

func TestStagingLocations(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	mustStage(t, st, "web", "a1b2c3")
	finished := mustStage(t, st, "api", "a1b2c3")
	if _, err := st.TransitionDeployment(t.Context(), store.Transition{ID: finished.ID, From: core.StateStaging, To: core.StateFailed, Actor: "doorstep", FailureReason: "staging gates failed"}); err != nil {
		t.Fatalf("fail api: %v", err)
	}
	old := mustStage(t, st, "shop", "a1b2c3")
	if _, err := st.TransitionDeployment(t.Context(), store.Transition{ID: old.ID, From: core.StateStaging, To: core.StateCancelled, Actor: "doorstep"}); err != nil {
		t.Fatalf("cancel shop: %v", err)
	}
	if err := store.ExecSQL(t.Context(), st, "UPDATE deployments SET finished_at = now() - interval '2 days' WHERE id = $1", old.ID); err != nil {
		t.Fatalf("age shop: %v", err)
	}

	got, err := st.StagingLocations(t.Context(), 24*time.Hour)
	want := []core.StagingLocation{{Repository: "acme/gitops", Branch: "staging-api"}, {Repository: "acme/gitops", Branch: "staging-web"}}
	if err != nil || len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("StagingLocations() = %v, %v; want %v", got, err, want)
	}
}

func TestReleaseStaging(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustStage(t, st, "web", "a1b2c3")
	var seen [][]core.Lock

	appFreeze := mustFreeze(t, st, freeze(appTarget("web"), "alice", "launch"))
	held, err := st.ReleaseStaging(t.Context(), stagingRelease(d, lockJudge(&seen)))
	if err != nil {
		t.Fatalf("ReleaseStaging() under a freeze: %v", err)
	}
	if held.Released || held.Deployment.State != core.StateStaging || held.Gate.Status != core.GatePending || !held.Changed {
		t.Fatalf("ReleaseStaging() under a freeze = %+v", held)
	}
	if len(seen) != 1 || len(seen[0]) != 1 || seen[0][0].Owner != appFreeze.Owner {
		t.Fatalf("judge saw %+v", seen)
	}
	again, err := st.ReleaseStaging(t.Context(), stagingRelease(d, lockJudge(&seen)))
	if err != nil || again.Released || again.Changed {
		t.Fatalf("second held ReleaseStaging() = %+v, %v", again, err)
	}

	if _, err := st.ReleaseFreeze(t.Context(), appTarget("web"), "alice"); err != nil {
		t.Fatalf("ReleaseFreeze: %v", err)
	}
	mustFreeze(t, st, freeze(nil, "bob", "everything"))
	if held, err := st.ReleaseStaging(t.Context(), stagingRelease(d, lockJudge(&seen))); err != nil || held.Released {
		t.Fatalf("ReleaseStaging() under a global freeze = %+v, %v", held, err)
	}
	if _, err := st.ReleaseFreeze(t.Context(), nil, "bob"); err != nil {
		t.Fatalf("ReleaseFreeze(global): %v", err)
	}

	released, err := st.ReleaseStaging(t.Context(), stagingRelease(d, lockJudge(&seen)))
	if err != nil {
		t.Fatalf("ReleaseStaging(): %v", err)
	}
	if !released.Released || released.Deployment.State != core.StatePinning || released.Gate.Status != core.GatePassed || !released.Changed {
		t.Fatalf("ReleaseStaging() = %+v", released)
	}
	results, err := st.ListGateResults(t.Context(), d.ID)
	if err != nil || len(results) != 1 || results[0].Phase != core.GatePhaseStaging || results[0].Status != core.GatePassed {
		t.Fatalf("gate results = %+v, %v", results, err)
	}

	if _, err := st.ReleaseStaging(t.Context(), stagingRelease(d, lockJudge(&seen))); !errors.Is(err, core.ErrStateConflict) {
		t.Fatalf("ReleaseStaging() after the release error = %v", err)
	}
}

func TestReleaseStagingWaitsForAppsSharingTheApplication(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustStage(t, st, "web", "a1b2c3")
	syncing := mustCreateIn(t, st, newDeployment("api"), core.StateSyncing)
	held := mustStage(t, st, "shop", "d4e5f6")
	if _, _, err := st.RecordGateResult(t.Context(), core.GateResult{
		DeploymentID: held.ID, Name: core.StagingLockGate, Type: "lock", Phase: core.GatePhaseStaging, Status: core.GatePending, Message: "frozen",
	}); err != nil {
		t.Fatalf("RecordGateResult: %v", err)
	}
	mustExec(t, st, "UPDATE queue_entries SET lease_owner = 'w9', lease_expires_at = now() + interval '1 hour' WHERE deployment_id = $1", held.ID)
	var seen [][]core.Lock
	r := stagingRelease(d, lockJudge(&seen))
	r.Shared = func(t core.Target) store.SharedApplication {
		return store.NewSharedApplication(t, "argocd/monitoring", []string{"api", "shop"})
	}

	waiting, err := st.ReleaseStaging(t.Context(), r)
	if err != nil {
		t.Fatalf("ReleaseStaging() beside a peer in flight: %v", err)
	}
	want := fmt.Sprintf("waiting for api deployment %d, which shares Argo CD Application argocd/monitoring", syncing.ID)
	if waiting.Released || waiting.Deployment.State != core.StateStaging || waiting.Gate.Status != core.GatePending || waiting.Gate.Message != want {
		t.Fatalf("ReleaseStaging() beside a peer in flight = %+v, want held with %q", waiting, want)
	}

	mustAdvance(t, st, syncing, core.StateSucceeded)
	mustExec(t, st, "DELETE FROM queue_entries WHERE deployment_id = $1", syncing.ID)
	released, err := st.ReleaseStaging(t.Context(), r)
	if err != nil || !released.Released || released.Deployment.State != core.StatePinning || released.Gate.Status != core.GatePassed {
		t.Fatalf("ReleaseStaging() beside a peer held in staging = %+v, %v; want released", released, err)
	}
}

func TestReleaseStagingRejectsOtherTransitions(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustStage(t, st, "web", "a1b2c3")
	var seen [][]core.Lock
	r := stagingRelease(d, lockJudge(&seen))
	r.Transition.To = core.StateFailed
	if _, err := st.ReleaseStaging(t.Context(), r); !errors.Is(err, core.ErrInvalidTransition) {
		t.Errorf("ReleaseStaging(-> failed) error = %v", err)
	}
	r = stagingRelease(d, nil)
	if _, err := st.ReleaseStaging(t.Context(), r); !errors.Is(err, core.ErrInvalidTransition) {
		t.Errorf("ReleaseStaging() without a judge error = %v", err)
	}
	judgeErr := errors.New("boom")
	r = stagingRelease(d, func([]core.Lock) (core.GateStatus, string, json.RawMessage, error) { return "", "", nil, judgeErr })
	if _, err := st.ReleaseStaging(t.Context(), r); !errors.Is(err, judgeErr) {
		t.Errorf("ReleaseStaging() with a failing judge error = %v", err)
	}
	if results, _ := st.ListGateResults(t.Context(), d.ID); len(results) != 0 {
		t.Errorf("failed release recorded %+v", results)
	}
}

func TestReleaseStagingWaitsForAFreezeInProgress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		lock   string
		insert string
	}{
		{
			name:   "app freeze",
			lock:   "SELECT id FROM apps WHERE name = 'web' FOR NO KEY UPDATE",
			insert: "INSERT INTO locks (app_id, kind, owner, expires_at) SELECT id, 'freeze', 'alice', now() + interval '1 hour' FROM apps WHERE name = 'web'",
		},
		{
			name:   "global freeze",
			lock:   "SELECT pg_advisory_xact_lock(hashtextextended('doorstep:global-freeze:' || current_schema(), 0))",
			insert: "INSERT INTO locks (app_id, kind, owner, expires_at) VALUES (NULL, 'freeze', 'alice', now() + interval '1 hour')",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st, databaseURL := openMigrated(t)
			d := mustStage(t, st, "web", "a1b2c3")
			conn := connectRaw(t, databaseURL)
			tx, err := conn.Begin(t.Context())
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			for _, sql := range []string{tt.lock, tt.insert} {
				if _, err := tx.Exec(t.Context(), sql); err != nil {
					t.Fatalf("%s: %v", sql, err)
				}
			}

			type outcome struct {
				released store.StagingReleased
				err      error
			}
			done := make(chan outcome, 1)
			go func() {
				var seen [][]core.Lock
				r, err := st.ReleaseStaging(context.WithoutCancel(t.Context()), stagingRelease(d, lockJudge(&seen)))
				done <- outcome{r, err}
			}()
			select {
			case o := <-done:
				t.Fatalf("ReleaseStaging() returned %+v, %v while a freeze was being taken", o.released, o.err)
			case <-time.After(300 * time.Millisecond):
			}
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatalf("commit freeze: %v", err)
			}
			o := <-done
			if o.err != nil || o.released.Released || o.released.Deployment.State != core.StateStaging || o.released.Gate.Status != core.GatePending {
				t.Fatalf("ReleaseStaging() after the freeze = %+v, %v; want it held", o.released, o.err)
			}
		})
	}
}

func TestClaimStagingSweep(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	if _, err := st.ClaimStagingSweep(t.Context(), 0); err == nil {
		t.Fatal("ClaimStagingSweep(0) succeeded")
	}
	claimed, err := st.ClaimStagingSweep(t.Context(), time.Hour)
	if err != nil || !claimed {
		t.Fatalf("first ClaimStagingSweep() = %v, %v", claimed, err)
	}
	if claimed, err := st.ClaimStagingSweep(t.Context(), time.Hour); err != nil || claimed {
		t.Fatalf("second ClaimStagingSweep() = %v, %v; want the lease held", claimed, err)
	}
	if err := store.ExecSQL(t.Context(), st, "UPDATE staging_sweep_state SET next_sweep_at = now() - interval '1 second'"); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	if claimed, err := st.ClaimStagingSweep(t.Context(), time.Hour); err != nil || !claimed {
		t.Fatalf("ClaimStagingSweep() after the lease = %v, %v", claimed, err)
	}
}
