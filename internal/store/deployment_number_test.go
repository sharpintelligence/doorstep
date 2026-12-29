package store_test

import (
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func TestDeploymentNumbersCountPerApp(t *testing.T) {
	t.Parallel()

	st, _ := openMigrated(t)
	ctx := t.Context()
	first := mustCreate(t, st, deploymentOf("web", randomSHA(t)), 0)
	other := mustCreate(t, st, deploymentOf("api", randomSHA(t)), 0)
	second := mustCreate(t, st, deploymentOf("web", randomSHA(t)), 0)
	skipped, err := st.CreateSkippedDeployment(ctx, deploymentOf("web", randomSHA(t)), "no code changes")
	if err != nil {
		t.Fatalf("CreateSkippedDeployment: %v", err)
	}
	staging := deploymentOf("web", randomSHA(t))
	staging.Target.Environment = "staging"
	otherEnvironment := mustCreate(t, st, staging, 0)

	for _, tt := range []struct {
		name string
		got  core.DeploymentNumber
		want core.DeploymentNumber
	}{
		{name: "first of web", got: first.Number, want: 1},
		{name: "first of api", got: other.Number, want: 1},
		{name: "second of web", got: second.Number, want: 2},
		{name: "skipped", got: skipped.Number, want: 3},
		{name: "other environment", got: otherEnvironment.Number, want: 1},
	} {
		if tt.got != tt.want {
			t.Errorf("%s: number = %d, want %d", tt.name, tt.got, tt.want)
		}
	}

	got, err := st.GetDeploymentByNumber(ctx, first.Target, 2)
	if err != nil {
		t.Fatalf("GetDeploymentByNumber: %v", err)
	}
	if got.ID != second.ID {
		t.Errorf("GetDeploymentByNumber(web, 2) = deployment %d, want %d", got.ID, second.ID)
	}
	if _, err := st.GetDeploymentByNumber(ctx, first.Target, 9); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("GetDeploymentByNumber(web, 9) error = %v, want ErrNotFound", err)
	}
	if _, err := st.GetDeploymentByNumber(ctx, core.Target{App: "web", Environment: "other"}, 1); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("GetDeploymentByNumber(web in other, 1) error = %v, want ErrNotFound", err)
	}
}

func TestDeploymentNumbersOfReferencedDeployments(t *testing.T) {
	t.Parallel()

	st, _ := openMigrated(t)
	ctx := t.Context()
	mustCreate(t, st, deploymentOf("noise", randomSHA(t)), 0)
	target := mustCreate(t, st, deploymentOf("web", randomSHA(t)), 0)
	retry := deploymentOf("web", randomSHA(t))
	retry.ParentID = &target.ID
	retried := mustCreate(t, st, retry, 0)
	rollback := deploymentOf("web", randomSHA(t))
	rollback.Kind = core.KindRollback
	rollback.RollbackOfID = &retried.ID
	rolledBack := mustCreate(t, st, rollback, 0)

	got, err := st.GetDeployment(ctx, rolledBack.ID)
	if err != nil {
		t.Fatalf("GetDeployment: %v", err)
	}
	if got.Number != 3 || got.RollbackOfNumber != 2 || got.ParentNumber != 0 {
		t.Errorf("rollback numbers = %d, rollback of %d, parent %d; want 3, 2, 0", got.Number, got.RollbackOfNumber, got.ParentNumber)
	}
	if retried.ParentNumber != 1 {
		t.Errorf("retry parent number = %d, want 1", retried.ParentNumber)
	}
}

func TestDeploymentNumbersUnderConcurrentInserts(t *testing.T) {
	t.Parallel()

	st, _ := openMigrated(t)
	const inserts = 8
	var wg sync.WaitGroup
	numbers := make(chan core.DeploymentNumber, inserts)
	errs := make(chan error, inserts)
	for range inserts {
		sha := randomSHA(t)
		wg.Go(func() {
			created, err := st.CreateDeployment(t.Context(), deploymentOf("web", sha), 0)
			if err != nil {
				errs <- err
				return
			}
			numbers <- created.Number
		})
	}
	wg.Wait()
	close(numbers)
	close(errs)
	for err := range errs {
		t.Errorf("CreateDeployment: %v", err)
	}
	seen := make(map[core.DeploymentNumber]bool, inserts)
	for n := range numbers {
		if seen[n] {
			t.Errorf("number %d assigned twice", n)
		}
		seen[n] = true
	}
	for n := core.DeploymentNumber(1); n <= inserts; n++ {
		if !seen[n] {
			t.Errorf("number %d never assigned; got %v", n, seen)
		}
	}
}

func TestDeploymentNumbersBackfillExistingRows(t *testing.T) {
	t.Parallel()

	st := openUnmigrated(t, storetest.DatabaseURL(t))
	ctx := t.Context()
	if err := store.MigrateTo(ctx, st, 25); err != nil {
		t.Fatalf("MigrateTo(25): %v", err)
	}
	var ids []int64
	for _, app := range []string{"web", "api", "web", "web", "api"} {
		id, err := insertRaw(t, st, app, validRaw())
		if err != nil {
			t.Fatalf("insert %s: %v", app, err)
		}
		ids = append(ids, id)
	}
	updated := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, sql := range []string{
		"ALTER TABLE deployments DISABLE TRIGGER deployments_set_updated_at",
		"UPDATE deployments SET updated_at = '2026-01-02T03:04:05Z'",
		"ALTER TABLE deployments ENABLE TRIGGER deployments_set_updated_at",
	} {
		if err := store.ExecSQL(ctx, st, sql); err != nil {
			t.Fatalf("set updated_at: %v", err)
		}
	}
	if err := store.MigrateTo(ctx, st, 26); err != nil {
		t.Fatalf("MigrateTo(26): %v", err)
	}
	if _, err := st.Migrate(ctx, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	want := []core.DeploymentNumber{1, 1, 2, 3, 2}
	for i, id := range ids {
		d, err := st.GetDeployment(ctx, core.DeploymentID(id))
		if err != nil {
			t.Fatalf("GetDeployment(%d): %v", id, err)
		}
		if d.Number != want[i] {
			t.Errorf("deployment %d of %s: number = %d, want %d", id, d.Target.App, d.Number, want[i])
		}
		if !d.UpdatedAt.Equal(updated) {
			t.Errorf("deployment %d: updated_at = %s after the backfill, want %s kept", id, d.UpdatedAt, updated)
		}
	}

	id, err := insertRaw(t, st, "web", validRaw())
	if err != nil {
		t.Fatalf("insert as the previous release does: %v", err)
	}
	d, err := st.GetDeployment(ctx, core.DeploymentID(id))
	if err != nil {
		t.Fatalf("GetDeployment: %v", err)
	}
	if d.Number != 4 {
		t.Errorf("web deployment inserted without a number after the backfill: number = %d, want 4", d.Number)
	}
}

func TestDeploymentNumbersUnderConcurrentInsertsWithoutTheAppLock(t *testing.T) {
	t.Parallel()

	st, _ := openMigrated(t)
	const inserts = 8
	var wg sync.WaitGroup
	ids := make(chan int64, inserts)
	errs := make(chan error, inserts)
	for range inserts {
		wg.Go(func() {
			id, err := insertRaw(t, st, "web", validRaw())
			if err != nil {
				errs <- err
				return
			}
			ids <- id
		})
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Errorf("insert as the previous release does: %v", err)
	}
	seen := make(map[core.DeploymentNumber]bool, inserts)
	for id := range ids {
		d, err := st.GetDeployment(t.Context(), core.DeploymentID(id))
		if err != nil {
			t.Fatalf("GetDeployment(%d): %v", id, err)
		}
		if seen[d.Number] {
			t.Errorf("number %d assigned twice", d.Number)
		}
		seen[d.Number] = true
	}
	for n := core.DeploymentNumber(1); n <= inserts; n++ {
		if !seen[n] {
			t.Errorf("number %d never assigned; got %v", n, seen)
		}
	}
}
