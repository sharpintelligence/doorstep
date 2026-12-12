package store_test

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const failDeployment = "UPDATE deployments SET state = 'failed', finished_at = now() WHERE id = $1"

func promoteAfter(timeout time.Duration, named map[string][]string) store.After {
	return func(t core.Target) store.PromoteAfter {
		after := store.PromoteAfter{Timeout: timeout}
		for _, app := range named[t.App] {
			after.Apps = append(after.Apps, core.Target{App: app, Environment: t.Environment})
		}
		return after
	}
}

func newOrderEnv(t *testing.T) *batchEnv {
	t.Helper()
	e := newBatchEnv(t, 10)
	e.after = promoteAfter(time.Hour, map[string][]string{
		"workers":  {"controller"},
		"jobs":     {"controller"},
		"crons":    {"controller"},
		"frontend": {"workers"},
	})
	return e
}

func (e *batchEnv) end(name, sql string) {
	e.t.Helper()
	e.exec(sql, name)
	e.exec(completeEntry, name)
}

func (e *batchEnv) trackController(sha string) core.TrackedCommit {
	e.t.Helper()
	return mustTrack(e.t, e.st, newTrackedCommit("controller", sha))
}

func (e *batchEnv) enqueueTracked(name string, c core.TrackedCommit) {
	e.t.Helper()
	settled := mustEnqueueCommit(e.t, e.st, c)
	d, err := e.st.GetDeployment(e.t.Context(), *settled.DeploymentID)
	if err != nil {
		e.t.Fatalf("GetDeployment(%s): %v", name, err)
	}
	e.shas[name] = c.Commit.SHA
	e.apps[name] = c.Target.App
	e.record(name, d)
}

func (e *batchEnv) workersOrder() core.PromotionOrder {
	e.t.Helper()
	d, err := e.st.GetDeployment(e.t.Context(), e.ids["w1"])
	if err != nil {
		e.t.Fatalf("GetDeployment(w1): %v", err)
	}
	order, err := e.st.PromotionOrder(e.t.Context(), d, e.after(d.Target))
	if err != nil {
		e.t.Fatalf("PromotionOrder(w1): %v", err)
	}
	return order
}

func (e *batchEnv) assertClear() {
	e.t.Helper()
	if order := e.workersOrder(); order.Wait != nil || order.Refusal != "" {
		e.t.Errorf("order of w1 = wait %+v, refusal %q; want clear", order.Wait, order.Refusal)
	}
}

func (e *batchEnv) assertRefused(want ...string) {
	e.t.Helper()
	order := e.workersOrder()
	if order.Wait != nil {
		e.t.Errorf("order of w1 waits for %+v, want a refusal", *order.Wait)
	}
	for _, w := range want {
		if !strings.Contains(order.Refusal, w) {
			e.t.Errorf("refusal of w1 = %q, want it to contain %q", order.Refusal, w)
		}
	}
}

func TestClaimHoldsPromotionsUntilTheNamedAppsFinish(t *testing.T) {
	t.Parallel()

	const normal = core.PriorityNormal
	tests := []struct {
		name string
		run  func(e *batchEnv, sha string)
	}{
		{
			name: "nothing queued for the named app",
			run: func(e *batchEnv, sha string) {
				e.enqueue("w1", "workers", sha, normal)
				e.claim("w1")
				e.assertClear()
			},
		},
		{
			name: "waits for the named app's promotion of the same commit",
			run: func(e *batchEnv, sha string) {
				e.enqueue("c1", "controller", sha, normal)
				e.enqueue("w1", "workers", sha, normal)
				e.claim("c1")
				e.claim("")
				if got := e.waits(); got["w1"] != "c1" {
					e.t.Errorf("waits = %v, want w1 waiting for c1", got)
				}
				e.finish("c1")
				e.claim("w1")
				e.assertClear()
			},
		},
		{
			name: "a dependent queued first still waits",
			run: func(e *batchEnv, sha string) {
				e.enqueue("w1", "workers", sha, normal)
				e.enqueue("c1", "controller", sha, normal)
				e.claim("c1")
				e.claim("")
				e.finish("c1")
				e.claim("w1")
			},
		},
		{
			name: "another commit of the named app does not hold",
			run: func(e *batchEnv, sha string) {
				e.enqueue("w1", "workers", sha, normal)
				e.deploy("c1", "controller", normal)
				e.claim("w1")
			},
		},
		{
			name: "the named app does not wait for its dependent",
			run: func(e *batchEnv, sha string) {
				e.enqueue("w1", "workers", sha, normal)
				e.exec(startEntry, "w1")
				e.enqueue("c1", "controller", sha, normal)
				e.claim("w1")
				e.exec(completeEntry, "w1")
				e.claim("c1")
			},
		},
		{
			name: "a failed promotion of the named app releases the dependent to fail",
			run: func(e *batchEnv, sha string) {
				e.enqueue("c1", "controller", sha, normal)
				e.enqueue("w1", "workers", sha, normal)
				e.claim("c1")
				e.end("c1", failDeployment)
				e.claim("w1")
				e.assertRefused("controller deployment #1 of "+core.ShortSHA(sha)+" failed", "promote.after")
			},
		},
		{
			name: "a cancelled promotion of the named app refuses the dependent",
			run: func(e *batchEnv, sha string) {
				e.enqueue("c1", "controller", sha, normal)
				e.enqueue("w1", "workers", sha, normal)
				e.end("c1", "UPDATE deployments SET state = 'cancelled', finished_at = now() WHERE id = $1")
				e.claim("w1")
				e.assertRefused("cancelled")
			},
		},
		{
			name: "a skipped promotion of the named app clears the dependent",
			run: func(e *batchEnv, sha string) {
				e.enqueue("c1", "controller", sha, normal)
				e.enqueue("w1", "workers", sha, normal)
				e.end("c1", "UPDATE deployments SET state = 'skipped', finished_at = now() WHERE id = $1")
				e.claim("w1")
				e.assertClear()
			},
		},
		{
			name: "the newest outcome of the named app decides",
			run: func(e *batchEnv, sha string) {
				e.enqueue("c1", "controller", sha, normal)
				e.end("c1", failDeployment)
				e.enqueue("c2", "controller", sha, normal)
				e.enqueue("w1", "workers", sha, normal)
				e.claim("c2")
				e.claim("")
				e.finish("c2")
				e.claim("w1")
				e.assertClear()
			},
		},
		{
			name: "a superseded promotion of the named app is followed to the one that replaced it",
			run: func(e *batchEnv, sha string) {
				e.enqueue("c1", "controller", sha, normal)
				e.deploy("c2", "controller", normal)
				e.enqueue("w1", "workers", sha, normal)
				e.claim("c2", "c1")
				e.claim("")
				if got := e.waits(); got["w1"] != "c2" {
					e.t.Errorf("waits = %v, want w1 waiting for c2", got)
				}
				e.end("c2", failDeployment)
				e.claim("w1")
				e.assertRefused("controller deployment #2")
			},
		},
		{
			name: "an open tracked commit of the named app holds until it is queued",
			run: func(e *batchEnv, sha string) {
				tracked := e.trackController(sha)
				e.enqueue("w1", "workers", sha, normal)
				e.claim("")
				if got := e.waits(); got["w1"] != "promote_after:controller" {
					e.t.Errorf("waits = %v, want w1 waiting for controller to queue", got)
				}
				e.enqueueTracked("c1", tracked)
				e.claim("c1")
				e.claim("")
				e.finish("c1")
				e.claim("w1")
			},
		},
		{
			name: "a superseded tracked commit of the named app is followed",
			run: func(e *batchEnv, sha string) {
				e.trackController(sha)
				newer := e.trackController(randomSHA(e.t))
				e.enqueue("w1", "workers", sha, normal)
				e.claim("")
				e.enqueueTracked("c2", newer)
				e.claim("c2")
				e.end("c2", failDeployment)
				e.claim("w1")
				e.assertRefused("controller deployment")
			},
		},
		{
			name: "a skipped tracked commit of the named app does not hold",
			run: func(e *batchEnv, sha string) {
				tracked := e.trackController(sha)
				mustExec(e.t, e.st, "UPDATE tracked_commits SET skipped_at = now(), skip_reason = 'nothing changed' WHERE id = $1", tracked.ID)
				e.enqueue("w1", "workers", sha, normal)
				e.claim("w1")
				e.assertClear()
			},
		},
		{
			name: "the wait for an unqueued promotion times out into a refusal",
			run: func(e *batchEnv, sha string) {
				e.trackController(sha)
				e.enqueue("w1", "workers", sha, normal)
				e.claim("")
				mustExec(e.t, e.st, "UPDATE deployments SET created_at = now() - interval '2 hours' WHERE id = $1", e.ids["w1"])
				e.claim("w1")
				e.assertRefused("controller did not queue its promotion of " + core.ShortSHA(sha) + " within 1h0m0s")
			},
		},
		{
			name: "a queued promotion of the named app is waited for past the timeout",
			run: func(e *batchEnv, sha string) {
				e.enqueue("c1", "controller", sha, normal)
				e.enqueue("w1", "workers", sha, normal)
				e.freeze("controller", "user:alice", 0)
				mustExec(e.t, e.st, "UPDATE deployments SET created_at = now() - interval '2 hours' WHERE id = $1", e.ids["w1"])
				e.claim("")
				if got := e.waits(); got["w1"] != "c1" {
					e.t.Errorf("waits = %v, want w1 waiting for c1", got)
				}
			},
		},
		{
			name: "a requested deploy ignores outcomes that ended before it was requested",
			run: func(e *batchEnv, sha string) {
				e.enqueue("c1", "controller", sha, normal)
				e.end("c1", failDeployment)
				d := deploymentOf("workers", sha)
				d.Source = core.SourceAPI
				created, _, err := e.st.EnqueueDeployment(e.t.Context(), d, core.PriorityUrgent)
				if err != nil {
					e.t.Fatalf("EnqueueDeployment: %v", err)
				}
				e.record("w1", created)
				e.apps["w1"], e.shas["w1"] = "workers", sha
				e.claim("w1")
				e.assertClear()
			},
		},
		{
			name: "a requested deploy waits for a promotion still running",
			run: func(e *batchEnv, sha string) {
				e.enqueue("c1", "controller", sha, normal)
				e.exec(startEntry, "c1")
				d := deploymentOf("workers", sha)
				d.Source = core.SourceAPI
				created, _, err := e.st.EnqueueDeployment(e.t.Context(), d, core.PriorityUrgent)
				if err != nil {
					e.t.Fatalf("EnqueueDeployment: %v", err)
				}
				e.record("w1", created)
				e.apps["w1"], e.shas["w1"] = "workers", sha
				e.claim("c1")
				e.claim("")
				e.end("c1", failDeployment)
				e.claim("w1")
				e.assertRefused("failed")
			},
		},
		{
			name: "a chain promotes one app after the other",
			run: func(e *batchEnv, sha string) {
				e.enqueue("f1", "frontend", sha, normal)
				e.enqueue("w1", "workers", sha, normal)
				e.enqueue("c1", "controller", sha, normal)
				e.claim("c1")
				e.claim("")
				e.finish("c1")
				e.claim("w1")
				e.claim("")
				e.finish("w1")
				e.claim("f1")
			},
		},
		{
			name: "a newer merge of the dependent waits for an earlier promotion of the named app",
			run: func(e *batchEnv, sha string) {
				e.deploy("c1", "controller", normal)
				e.exec(startEntry, "c1")
				e.enqueue("w1", "workers", sha, normal)
				e.claim("c1")
				e.claim("")
				if got := e.waits(); got["w1"] != "c1" {
					e.t.Errorf("waits = %v, want w1 waiting for c1", got)
				}
				e.end("c1", failDeployment)
				e.claim("w1")
				e.assertClear()
			},
		},
		{
			name: "a newer merge of the dependent waits for an earlier open tracked commit of the named app",
			run: func(e *batchEnv, sha string) {
				e.trackController(randomSHA(e.t))
				e.enqueue("w1", "workers", sha, normal)
				e.claim("")
				mustExec(e.t, e.st, "UPDATE deployments SET created_at = now() - interval '2 hours' WHERE id = $1", e.ids["w1"])
				mustExec(e.t, e.st, "UPDATE tracked_commits SET created_at = now() - interval '3 hours'")
				e.claim("w1")
				e.assertClear()
			},
		},
		{
			name: "a requested deploy of an older commit does not wait for a newer head of the named app",
			run: func(e *batchEnv, sha string) {
				e.trackController(sha)
				e.trackController(randomSHA(e.t))
				d := deploymentOf("workers", sha)
				d.Source = core.SourceAPI
				created, _, err := e.st.EnqueueDeployment(e.t.Context(), d, core.PriorityUrgent)
				if err != nil {
					e.t.Fatalf("EnqueueDeployment: %v", err)
				}
				e.record("w1", created)
				e.apps["w1"], e.shas["w1"] = "workers", sha
				e.claim("w1")
				e.assertClear()
			},
		},
		{
			name: "a held dependent does not hold other apps",
			run: func(e *batchEnv, sha string) {
				e.enqueue("c1", "controller", sha, normal)
				e.enqueue("w1", "workers", sha, normal)
				e.deploy("o1", "other", normal)
				e.freeze("controller", "user:alice", 0)
				e.claim("o1")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(newOrderEnv(t), randomSHA(t))
		})
	}
}

func TestClaimHoldsADependentWhenTheNamedAppResumesAfterARestart(t *testing.T) {
	t.Parallel()

	e := newOrderEnv(t)
	sha := randomSHA(t)
	e.enqueue("c1", "controller", sha, core.PriorityNormal)
	e.enqueue("w1", "workers", sha, core.PriorityNormal)
	e.claim("c1")
	e.exec(startEntry, "c1")
	e.exec(expireLease, "c1")

	restarted := store.Holds{After: e.after}
	got, ok, err := e.st.ClaimBatch(t.Context(), "w2", testLease, nil, restarted)
	if err != nil || !ok || got.Deployment.ID != e.ids["c1"] {
		t.Fatalf("claim after restart = %v, %v, %v; want c1 resumed", e.names[got.Deployment.ID], ok, err)
	}
	if _, ok, err := e.st.ClaimBatch(t.Context(), "w2", testLease, nil, restarted); ok || err != nil {
		t.Fatalf("second claim after restart = %v, %v; want w1 held", ok, err)
	}
	e.finish("c1")
	got, ok, err = e.st.ClaimBatch(t.Context(), "w2", testLease, nil, restarted)
	if err != nil || !ok || got.Deployment.ID != e.ids["w1"] {
		t.Fatalf("claim after c1 finished = %v, %v, %v; want w1", e.names[got.Deployment.ID], ok, err)
	}
}

func TestConcurrentClaimsHoldEveryDependent(t *testing.T) {
	t.Parallel()

	e := newOrderEnv(t)
	sha := randomSHA(t)
	dependents := []string{"workers", "jobs", "crons"}
	for _, app := range dependents {
		e.enqueue(app, app, sha, core.PriorityNormal)
	}
	e.enqueue("controller", "controller", sha, core.PriorityNormal)

	claimAll := func() []string {
		var (
			mu      sync.Mutex
			claimed []string
			wg      sync.WaitGroup
		)
		for w := range 8 {
			wg.Go(func() {
				for {
					got, ok, err := e.st.ClaimBatch(t.Context(), fmt.Sprintf("worker-%d", w), testLease, nil, e.holds())
					if err != nil {
						t.Errorf("ClaimBatch: %v", err)
						return
					}
					if !ok {
						return
					}
					mu.Lock()
					claimed = append(claimed, e.names[got.Deployment.ID])
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		slices.Sort(claimed)
		return claimed
	}

	if got := claimAll(); !slices.Equal(got, []string{"controller"}) {
		t.Fatalf("claimed %v while controller was queued, want only controller", got)
	}
	e.finish("controller")
	if got, want := claimAll(), []string{"crons", "jobs", "workers"}; !slices.Equal(got, want) {
		t.Fatalf("claimed %v after controller finished, want %v", got, want)
	}
}
