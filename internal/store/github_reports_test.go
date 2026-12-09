package store_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func TestEndedUnreported(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	ended := func(app string, to core.State, age string) core.Deployment {
		t.Helper()
		d := mustAdvance(t, st, mustCreate(t, st, deploymentOf(app, randomSHA(t)), 0), to)
		mustExec(t, st, "UPDATE deployments SET finished_at = now() - $2::interval WHERE id = $1", d.ID, age)
		got, err := st.GetDeployment(t.Context(), d.ID)
		if err != nil {
			t.Fatalf("GetDeployment(%d): %v", d.ID, err)
		}
		return got
	}
	failed := ended("blog", core.StateFailed, "10 minutes")
	succeeded := ended("shop", core.StateSucceeded, "20 minutes")
	cancelled := ended("wiki", core.StateCancelled, "30 minutes")
	superseded := ended("mail", core.StateSuperseded, "40 minutes")
	skipped := ended("docs", core.StateSkipped, "50 minutes")
	ended("feed", core.StateFailed, "8 days")
	ended("news", core.StateFailed, "30 seconds")
	ended("hush", core.StateFailed, "10 minutes")
	mustCreateIn(t, st, deploymentOf("chat", randomSHA(t)), core.StateSyncing)
	apps := []string{"blog", "shop", "wiki", "mail", "docs", "feed", "news", "chat"}

	unreported := func(limit int, want ...core.Deployment) []core.Deployment {
		t.Helper()
		got, err := st.EndedUnreported(t.Context(), apps, 7*24*time.Hour, 2*time.Minute, limit)
		if err != nil {
			t.Fatalf("EndedUnreported(%d): %v", limit, err)
		}
		var ids, wantIDs []core.DeploymentID
		for _, d := range got {
			ids = append(ids, d.ID)
		}
		for _, d := range want {
			wantIDs = append(wantIDs, d.ID)
		}
		if !slices.Equal(ids, wantIDs) {
			t.Fatalf("EndedUnreported(%d) = %v, want %v, newest first", limit, ids, wantIDs)
		}
		return got
	}

	got := unreported(10, failed, succeeded, cancelled, superseded, skipped)
	if !reflect.DeepEqual(got[0], failed) {
		t.Errorf("deployment = %+v, want %+v", got[0], failed)
	}
	unreported(2, failed, succeeded)

	for _, d := range []core.Deployment{failed, cancelled} {
		if err := st.MarkGitHubReported(t.Context(), d.ID); err != nil {
			t.Fatalf("MarkGitHubReported(%d): %v", d.ID, err)
		}
	}
	unreported(10, succeeded, superseded, skipped)

	after, err := st.GetDeployment(t.Context(), failed.ID)
	if err != nil || !after.UpdatedAt.Equal(failed.UpdatedAt) {
		t.Errorf("updated_at after the mark = %s, %v; want %s kept", after.UpdatedAt, err, failed.UpdatedAt)
	}
	if err := st.MarkGitHubReported(t.Context(), failed.ID); err != nil {
		t.Errorf("marking again: %v", err)
	}
}

func TestSucceededSince(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	succeed := func(app, age string) core.Deployment {
		t.Helper()
		d := mustAdvance(t, st, mustCreate(t, st, deploymentOf(app, randomSHA(t)), 0), core.StateSucceeded)
		mustExec(t, st, "UPDATE deployments SET finished_at = now() - $2::interval WHERE id = $1", d.ID, age)
		return d
	}
	older := succeed("blog", "1 hour")
	newer := succeed("blog", "10 minutes")
	succeed("shop", "1 minute")
	failed := mustAdvance(t, st, mustCreate(t, st, deploymentOf("blog", randomSHA(t)), 0), core.StateFailed)
	for _, tt := range []struct {
		d    core.Deployment
		want bool
	}{{older, true}, {newer, false}, {failed, false}} {
		if got, err := st.SucceededSince(t.Context(), tt.d.ID); err != nil || got != tt.want {
			t.Errorf("SucceededSince(%d) = %t, %v; want %t", tt.d.ID, got, err, tt.want)
		}
	}
}

func TestMarkGitHubReportedSkipsUnfinishedDeployments(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateSyncing)
	if err := st.MarkGitHubReported(t.Context(), d.ID); err != nil {
		t.Fatalf("MarkGitHubReported: %v", err)
	}
	if _, err := st.TransitionDeployment(t.Context(), store.Transition{ID: d.ID, From: core.StateSyncing, To: core.StateFailed, Actor: "worker", FailureReason: "test failure"}); err != nil {
		t.Fatalf("TransitionDeployment: %v", err)
	}
	mustExec(t, st, "UPDATE deployments SET finished_at = now() - interval '10 minutes' WHERE id = $1", d.ID)
	got, err := st.EndedUnreported(t.Context(), []string{"blog"}, 7*24*time.Hour, 2*time.Minute, 10)
	if err != nil || len(got) != 1 || got[0].ID != d.ID {
		t.Errorf("EndedUnreported = %+v, %v; want the deployment marked before it ended", got, err)
	}
}

func TestEndedUnreportedUsesTheUnreportedIndex(t *testing.T) {
	t.Parallel()

	if plan := queryPlan(t, store.EndedUnreportedSQL, 7*24*time.Hour, 2*time.Minute, 50, []string{"blog"}); !strings.Contains(plan, "deployments_github_unreported_idx") {
		t.Errorf("plan does not use deployments_github_unreported_idx:\n%s", plan)
	}
}

func TestGitHubReportedBackfill(t *testing.T) {
	t.Parallel()

	st := openUnmigrated(t, storetest.DatabaseURL(t))
	ctx := t.Context()
	if err := store.MigrateTo(ctx, st, 27); err != nil {
		t.Fatalf("MigrateTo(27): %v", err)
	}
	ended := func(age string) int64 {
		t.Helper()
		id, err := insertRaw(t, st, "web", validRaw())
		if err != nil {
			t.Fatalf("insert: %v", err)
		}
		mustExec(t, st, "UPDATE deployments SET state = 'cancelled', started_at = now() - $2::interval, finished_at = now() - $2::interval WHERE id = $1", id, age)
		return id
	}
	old, recent := ended("8 days"), ended("1 day")
	mustExec(t, st, "ALTER TABLE deployments DISABLE TRIGGER deployments_set_updated_at")
	mustExec(t, st, "UPDATE deployments SET updated_at = '2026-01-02T03:04:05Z'")
	mustExec(t, st, "ALTER TABLE deployments ENABLE TRIGGER deployments_set_updated_at")
	if err := store.MigrateTo(ctx, st, 28); err != nil {
		t.Fatalf("MigrateTo(28): %v", err)
	}
	for id, want := range map[int64]bool{old: true, recent: false} {
		var reported, kept bool
		if err := store.QueryRowSQL(ctx, st, "SELECT github_reported_at IS NOT NULL AND github_reported_at = finished_at, updated_at = '2026-01-02T03:04:05Z' FROM deployments WHERE id = $1", id).Scan(&reported, &kept); err != nil {
			t.Fatalf("read deployment %d: %v", id, err)
		}
		if reported != want || !kept {
			t.Errorf("deployment %d: reported = %t (want %t), updated_at kept = %t", id, reported, want, kept)
		}
	}
}
