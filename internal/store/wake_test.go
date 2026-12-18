package store_test

import (
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

func parked(t *testing.T, st *store.Store, app string) core.Deployment {
	t.Helper()
	d := mustEnqueue(t, st, deploymentOf(app, randomSHA(t)), core.PriorityNormal)
	if _, _, ok, err := st.Claim(t.Context(), "w1", testLease); err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	if err := st.ReleaseQueueEntry(t.Context(), d.ID, "w1", time.Hour); err != nil {
		t.Fatalf("Release: %v", err)
	}
	return d
}

func waiting(t *testing.T, st *store.Store, d core.Deployment) bool {
	t.Helper()
	return queryInt(t, st, "SELECT count(*) FROM queue_entries WHERE deployment_id = $1 AND available_at > now() + interval '30 minutes'", d.ID) == 1
}

func TestFreezeExpiryWakesParkedDeployments(t *testing.T) {
	t.Parallel()

	st, databaseURL := openMigrated(t)
	l := listenRaw(t, databaseURL)
	d := parked(t, st, "web")
	l.expect("park", true)

	if _, err := st.DeleteExpiredFreezes(t.Context()); err != nil {
		t.Fatalf("DeleteExpiredFreezes: %v", err)
	}
	l.expect("nothing expired", false)
	if !waiting(t, st, d) {
		t.Fatal("a sweep that expired nothing woke the deployment")
	}

	mustFreeze(t, st, core.LockRequest{Target: appTarget("web"), Owner: "alice", Reason: "a", ExpiresIn: durationPtr(time.Hour)})
	mustExec(t, st, expireFreezes)
	if _, err := st.DeleteExpiredFreezes(t.Context()); err != nil {
		t.Fatalf("DeleteExpiredFreezes: %v", err)
	}
	l.expect("expired", true)
	if waiting(t, st, d) {
		t.Fatal("deployment still waits after the freeze expired")
	}
}

func TestFreezeExpiryWakesOnlyTheExpiredApp(t *testing.T) {
	t.Parallel()

	st, _ := openMigrated(t)
	web := parked(t, st, "web")
	api := parked(t, st, "api")
	mustFreeze(t, st, core.LockRequest{Target: appTarget("web"), Owner: "alice", Reason: "a", ExpiresIn: durationPtr(time.Hour)})
	mustExec(t, st, expireFreezes)
	if _, err := st.DeleteExpiredFreezes(t.Context()); err != nil {
		t.Fatalf("DeleteExpiredFreezes: %v", err)
	}
	if waiting(t, st, web) {
		t.Error("web still waits after its freeze expired")
	}
	if !waiting(t, st, api) {
		t.Error("api was woken by the expiry of web's freeze")
	}

	mustFreeze(t, st, core.LockRequest{Owner: "alice", Reason: "all", ExpiresIn: durationPtr(time.Hour)})
	mustExec(t, st, expireFreezes)
	if _, err := st.DeleteExpiredFreezes(t.Context()); err != nil {
		t.Fatalf("DeleteExpiredFreezes: %v", err)
	}
	if waiting(t, st, api) {
		t.Error("api still waits after the global freeze expired")
	}
}

func TestUnfreezeWakesOnlyTheFrozenApp(t *testing.T) {
	t.Parallel()

	st, _ := openMigrated(t)
	web := parked(t, st, "web")
	api := parked(t, st, "api")
	mustFreeze(t, st, freeze(appTarget("web"), "alice", "a"))

	if _, err := st.ReleaseFreeze(t.Context(), appTarget("web"), "bob"); err != nil {
		t.Fatalf("ReleaseFreeze: %v", err)
	}
	if waiting(t, st, web) {
		t.Error("web still waits after its freeze was released")
	}
	if !waiting(t, st, api) {
		t.Error("api was woken by the release of web's freeze")
	}

	mustFreeze(t, st, freeze(nil, "alice", "everything"))
	if _, err := st.ReleaseFreeze(t.Context(), nil, "bob"); err != nil {
		t.Fatalf("ReleaseFreeze: %v", err)
	}
	if waiting(t, st, api) {
		t.Error("api still waits after the global freeze was released")
	}
}

func TestTerminalGateReportWakesOnlyItsDeployment(t *testing.T) {
	t.Parallel()

	st, databaseURL := openMigrated(t)
	l := listenRaw(t, databaseURL)
	target := parked(t, st, "web")
	other := parked(t, st, "api")
	l.expect("park", true)

	mustSaveReport(t, st, target, gateReport(target.ID, core.GatePending))
	l.expect("pending report", false)
	if !waiting(t, st, target) {
		t.Fatal("a pending report woke the deployment")
	}

	mustSaveReport(t, st, target, gateReport(target.ID, core.GatePassed))
	l.expect("passed report", true)
	if waiting(t, st, target) {
		t.Error("deployment still waits after its gate passed")
	}
	if !waiting(t, st, other) {
		t.Error("another deployment was woken by the report")
	}

	mustSaveReport(t, st, target, gateReport(target.ID, core.GatePassed))
	l.expect("repeated report", false)
}
