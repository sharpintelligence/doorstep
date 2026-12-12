package store_test

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

type batchEnv struct {
	t     *testing.T
	st    *store.Store
	ids   map[string]core.DeploymentID
	names map[core.DeploymentID]string
	shas  map[string]string
	apps  map[string]string
	limit int
	peers store.Shared
	after store.After
}

func newBatchEnv(t *testing.T, limit int) *batchEnv {
	t.Helper()
	return &batchEnv{
		t:     t,
		st:    storetest.Open(t),
		ids:   map[string]core.DeploymentID{},
		names: map[core.DeploymentID]string{},
		shas:  map[string]string{},
		apps:  map[string]string{},
		limit: limit,
	}
}

func (e *batchEnv) record(name string, d core.Deployment) {
	e.ids[name] = d.ID
	e.names[d.ID] = name
}

func (e *batchEnv) deploy(name, app string, priority core.Priority) {
	e.t.Helper()
	e.enqueue(name, app, randomSHA(e.t), priority)
}

func (e *batchEnv) redeploy(name, of string, priority core.Priority) {
	e.t.Helper()
	e.enqueue(name, e.apps[of], e.shas[of], priority)
}

func (e *batchEnv) enqueue(name, app, sha string, priority core.Priority) {
	e.t.Helper()
	d, created, err := e.st.EnqueueDeployment(e.t.Context(), deploymentOf(app, sha), priority)
	if err != nil || !created {
		e.t.Fatalf("EnqueueDeployment(%s) = %v, %v", name, created, err)
	}
	e.shas[name] = sha
	e.apps[name] = app
	e.record(name, d)
}

func (e *batchEnv) finish(name string) {
	e.t.Helper()
	e.exec(succeedDeployment, name)
	e.exec(completeEntry, name)
}

func (e *batchEnv) rollback(name, app, of string) {
	e.t.Helper()
	d := deploymentOf(app, randomSHA(e.t))
	d.Kind = core.KindRollback
	d.Source = core.SourceSystem
	target := e.ids[of]
	d.RollbackOfID = &target
	e.apps[name] = app
	e.record(name, mustCreate(e.t, e.st, d, int(core.PriorityRollback)))
}

func (e *batchEnv) exec(sql, name string) {
	e.t.Helper()
	mustExec(e.t, e.st, sql, e.ids[name])
}

func (e *batchEnv) holds() store.Holds {
	return store.Holds{Shared: e.peers, After: e.after}
}

func (e *batchEnv) claim(want string, wantSuperseded ...string) {
	e.t.Helper()
	before := dbNow(e.t, e.st)
	got, ok, err := e.st.ClaimBatch(e.t.Context(), "w1", testLease, func(core.Target) int { return e.limit }, e.holds())
	if err != nil {
		e.t.Fatalf("ClaimBatch: %v", err)
	}
	if want == "" {
		if ok {
			e.t.Fatalf("ClaimBatch returned %s, want nothing", e.names[got.Deployment.ID])
		}
		return
	}
	if !ok {
		e.t.Fatalf("ClaimBatch returned nothing, want %s", want)
	}
	if got.Deployment.ID != e.ids[want] {
		e.t.Fatalf("ClaimBatch returned %s, want %s", e.names[got.Deployment.ID], want)
	}
	if got.Claim.Attempt < 1 || got.Claim.LeaseExpiresAt.Before(before.Add(testLease/2)) {
		e.t.Errorf("claim = %+v, want a live lease", got.Claim)
	}
	var superseded []string
	for _, id := range got.Superseded {
		superseded = append(superseded, e.names[id])
	}
	if !slices.Equal(superseded, wantSuperseded) {
		e.t.Errorf("superseded %v, want %v", superseded, wantSuperseded)
	}
	for _, name := range wantSuperseded {
		e.assertSuperseded(name, want)
	}
	var owner string
	if err := store.QueryRowSQL(e.t.Context(), e.st, "SELECT lease_owner FROM queue_entries WHERE deployment_id = $1", e.ids[want]).Scan(&owner); err != nil || owner != "w1" {
		e.t.Errorf("lease owner of %s = %q, %v; want w1", want, owner, err)
	}
	if n := queryInt(e.t, e.st, "SELECT count(*) FROM queue_entries WHERE lease_owner IS NOT NULL"); n != 1 {
		e.t.Errorf("%d leased entries after a claim, want 1", n)
	}
}

func (e *batchEnv) assertSuperseded(name, by string) {
	e.t.Helper()
	d, err := e.st.GetDeployment(e.t.Context(), e.ids[name])
	if err != nil {
		e.t.Fatalf("GetDeployment(%s): %v", name, err)
	}
	if d.State != core.StateSuperseded || d.SupersededByID == nil || *d.SupersededByID != e.ids[by] || d.SupersededByNumber == 0 || d.FinishedAt == nil {
		e.t.Errorf("%s = state %s, superseded by %v, finished %v; want superseded by %s", name, d.State, d.SupersededByID, d.FinishedAt, by)
	}
	if n := queryInt(e.t, e.st, "SELECT count(*) FROM queue_entries WHERE deployment_id = $1", d.ID); n != 0 {
		e.t.Errorf("%s still has a queue entry", name)
	}
	events := queryInt(e.t, e.st, `SELECT count(*) FROM deployment_events
		WHERE deployment_id = $1 AND type = 'transition' AND from_state = 'queued' AND to_state = 'superseded'
		AND actor = 'doorstep' AND message = $2`, d.ID, "superseded by deployment "+d.SupersededByNumber.Ref())
	if events != 1 {
		e.t.Errorf("%s has %d supersede events, want 1", name, events)
	}
}

func (e *batchEnv) assertState(name string, want core.State) {
	e.t.Helper()
	d, err := e.st.GetDeployment(e.t.Context(), e.ids[name])
	if err != nil {
		e.t.Fatalf("GetDeployment(%s): %v", name, err)
	}
	if d.State != want {
		e.t.Errorf("%s state = %s, want %s", name, d.State, want)
	}
}

func TestClaimBatch(t *testing.T) {
	t.Parallel()

	const normal, urgent = core.PriorityNormal, core.PriorityUrgent
	tests := []struct {
		name  string
		limit int
		run   func(e *batchEnv)
	}{
		{
			name:  "limit of one never batches",
			limit: 1,
			run: func(e *batchEnv) {
				e.deploy("c1", "web", normal)
				e.deploy("c2", "web", normal)
				e.deploy("c3", "web", normal)
				e.claim("c1")
				e.exec(completeEntry, "c1")
				e.claim("c2")
				e.exec(completeEntry, "c2")
				e.claim("c3")
				e.exec(completeEntry, "c3")
				e.claim("")
			},
		},
		{
			name:  "zero limit behaves as one",
			limit: 0,
			run: func(e *batchEnv) {
				e.deploy("c1", "web", normal)
				e.deploy("c2", "web", normal)
				e.claim("c1")
			},
		},
		{
			name:  "three of five then the rest",
			limit: 3,
			run: func(e *batchEnv) {
				for i := 1; i <= 5; i++ {
					e.deploy(fmt.Sprintf("c%d", i), "web", normal)
				}
				e.claim("c3", "c1", "c2")
				e.assertState("c4", core.StateQueued)
				e.exec(completeEntry, "c3")
				e.claim("c5", "c4")
				e.exec(completeEntry, "c5")
				e.claim("")
			},
		},
		{
			name:  "limit larger than the queue",
			limit: 10,
			run: func(e *batchEnv) {
				e.deploy("c1", "web", normal)
				e.deploy("c2", "web", normal)
				e.deploy("c3", "web", normal)
				e.claim("c3", "c1", "c2")
			},
		},
		{
			name:  "batches stay within their app",
			limit: 10,
			run: func(e *batchEnv) {
				e.deploy("w1", "web", normal)
				e.deploy("a1", "api", normal)
				e.deploy("w2", "web", normal)
				e.claim("w2", "w1")
				e.assertState("a1", core.StateQueued)
			},
		},
		{
			name:  "delayed entries inside the window are batched",
			limit: 10,
			run: func(e *batchEnv) {
				e.deploy("c1", "web", normal)
				e.deploy("c2", "web", normal)
				e.deploy("c3", "web", normal)
				e.exec(delayEntry, "c3")
				e.claim("c3", "c1", "c2")
			},
		},
		{
			name:  "urgent supersedes every older normal deploy regardless of the limit",
			limit: 1,
			run: func(e *batchEnv) {
				e.deploy("c1", "web", normal)
				e.deploy("c2", "web", normal)
				e.deploy("c3", "web", normal)
				e.deploy("hotfix", "web", urgent)
				e.deploy("c5", "web", normal)
				e.claim("hotfix", "c1", "c2", "c3")
				e.assertState("c5", core.StateQueued)
				e.exec(completeEntry, "hotfix")
				e.claim("c5")
			},
		},
		{
			name:  "urgent redeploy of an older commit leaves newer deploys queued",
			limit: 1,
			run: func(e *batchEnv) {
				e.deploy("c8", "web", normal)
				e.claim("c8")
				e.finish("c8")
				e.deploy("c9", "web", normal)
				e.deploy("c10", "web", normal)
				e.redeploy("c8 again", "c8", urgent)
				e.claim("c8 again")
				e.assertState("c9", core.StateQueued)
				e.assertState("c10", core.StateQueued)
				e.finish("c8 again")
				e.claim("c9")
				e.finish("c9")
				e.claim("c10")
			},
		},
		{
			name:  "urgent redeploy of an older commit still supersedes commits seen before it",
			limit: 10,
			run: func(e *batchEnv) {
				e.deploy("c7", "web", normal)
				e.deploy("c8", "web", normal)
				e.claim("c8", "c7")
				e.finish("c8")
				e.redeploy("c7 again", "c7", normal)
				e.deploy("c9", "web", normal)
				e.redeploy("c8 again", "c8", urgent)
				e.claim("c8 again", "c7 again")
				e.assertState("c9", core.StateQueued)
			},
		},
		{
			name:  "batch deploys the newest commit, not the latest request",
			limit: 10,
			run: func(e *batchEnv) {
				e.deploy("c8", "web", normal)
				e.claim("c8")
				e.finish("c8")
				e.deploy("c9", "web", normal)
				e.deploy("c10", "web", normal)
				e.redeploy("c8 again", "c8", normal)
				e.claim("c10", "c9", "c8 again")
			},
		},
		{
			name:  "urgent deploys batch among themselves",
			limit: 10,
			run: func(e *batchEnv) {
				e.deploy("c1", "web", normal)
				e.deploy("u1", "web", urgent)
				e.deploy("c3", "web", normal)
				e.deploy("u2", "web", urgent)
				e.deploy("c5", "web", normal)
				e.claim("u2", "c1", "u1", "c3")
				e.assertState("c5", core.StateQueued)
			},
		},
		{
			name:  "rollbacks never batch and are never superseded",
			limit: 10,
			run: func(e *batchEnv) {
				e.deploy("c1", "web", normal)
				e.deploy("c2", "web", normal)
				e.rollback("r1", "web", "c1")
				e.rollback("r2", "web", "c1")
				e.claim("r1")
				e.assertState("c1", core.StateQueued)
				e.assertState("c2", core.StateQueued)
				e.exec(completeEntry, "r1")
				e.claim("r2")
				e.exec(completeEntry, "r2")
				e.deploy("u3", "web", urgent)
				e.claim("u3", "c1", "c2")
			},
		},
		{
			name:  "urgent leaves queued rollbacks alone",
			limit: 10,
			run: func(e *batchEnv) {
				e.deploy("c1", "web", normal)
				e.rollback("r1", "web", "c1")
				e.exec(delayEntry, "r1")
				e.deploy("u2", "web", urgent)
				e.claim("")
				e.exec(releaseEntry, "r1")
				e.claim("r1")
				e.assertState("c1", core.StateQueued)
			},
		},
		{
			name:  "resumed in-flight deployment never batches",
			limit: 10,
			run: func(e *batchEnv) {
				e.deploy("c1", "web", normal)
				e.claim("c1")
				e.exec(startEntry, "c1")
				e.exec(expireLease, "c1")
				e.deploy("c2", "web", normal)
				e.deploy("c3", "web", urgent)
				e.claim("c1")
				e.assertState("c2", core.StateQueued)
				e.assertState("c3", core.StateQueued)
			},
		},
		{
			name:  "expired claim of a queued head is batched with newer deploys",
			limit: 10,
			run: func(e *batchEnv) {
				e.deploy("c1", "web", normal)
				e.claim("c1")
				e.exec(expireLease, "c1")
				e.deploy("c2", "web", normal)
				e.claim("c2", "c1")
			},
		},
		{
			name:  "cancelled deployments are not superseded",
			limit: 10,
			run: func(e *batchEnv) {
				e.deploy("c1", "web", normal)
				e.deploy("c2", "web", normal)
				e.deploy("c3", "web", normal)
				e.exec(cancelEntry, "c2")
				e.claim("c3", "c1")
				e.assertState("c2", core.StateCancelled)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(newBatchEnv(t, tt.limit))
		})
	}
}

func sharing(apps ...string) store.Shared {
	return func(t core.Target) store.SharedApplication {
		if !slices.Contains(apps, t.App) {
			return store.SharedApplication{Key: "argocd/" + t.App}
		}
		shared := store.SharedApplication{Key: "argocd/monitoring"}
		for _, app := range apps {
			if app != t.App {
				shared.Peers = append(shared.Peers, core.Target{App: app, Environment: t.Environment})
			}
		}
		return shared
	}
}

const stageEntry = "UPDATE deployments SET state = 'staging', started_at = now() WHERE id = $1"

func (e *batchEnv) holdStaging(name string) {
	e.t.Helper()
	if _, _, err := e.st.RecordGateResult(e.t.Context(), core.GateResult{
		DeploymentID: e.ids[name], Name: core.StagingLockGate, Type: "lock", Phase: core.GatePhaseStaging,
		Status: core.GatePending, Message: "frozen",
	}, ""); err != nil {
		e.t.Fatalf("RecordGateResult(%s): %v", name, err)
	}
}

func (e *batchEnv) claimWithout(app string) (store.SkipReason, bool) {
	e.t.Helper()
	appID := queryInt(e.t, e.st, "SELECT id FROM apps WHERE name = $1", app)
	d, ok, err := store.ClaimSharedExcluding(e.t.Context(), e.st, "w1", testLease, []store.AppID{store.AppID(appID)}, e.peers)
	if ok {
		e.t.Fatalf("claim without %s returned %s, want a rejection", app, e.names[d.ID])
	}
	return store.ClaimRejectReason(err)
}

func TestClaimBatchSettlesTheGatesOfSupersededDeployments(t *testing.T) {
	t.Parallel()

	e := newBatchEnv(t, 1)
	e.deploy("c1", "web", core.PriorityNormal)
	e.deploy("c2", "web", core.PriorityNormal)
	e.deploy("hotfix", "web", core.PriorityUrgent)
	mustRecord(t, e.st, core.GateResult{DeploymentID: e.ids["c1"], Name: "window", Type: "window", Phase: core.GatePhaseBefore, Status: core.GatePending})
	mustRecord(t, e.st, core.GateResult{DeploymentID: e.ids["c2"], Name: "window", Type: "window", Phase: core.GatePhaseBefore, Status: core.GatePassed})
	mustRecord(t, e.st, core.GateResult{DeploymentID: e.ids["hotfix"], Name: "window", Type: "window", Phase: core.GatePhaseBefore, Status: core.GatePending})
	e.claim("hotfix", "c1", "c2")

	for name, want := range map[string]core.GateStatus{"c1": core.GateNotEvaluated, "c2": core.GatePassed, "hotfix": core.GatePending} {
		if got, _ := gateStatusOf(t, e.st, e.ids[name], "window"); got != want {
			t.Errorf("window of %s = %s, want %s", name, got, want)
		}
	}
}

func TestClaimBatchSerialisesAppsSharingAnApplication(t *testing.T) {
	t.Parallel()

	const normal = core.PriorityNormal
	tests := []struct {
		name string
		run  func(e *batchEnv)
	}{
		{
			name: "an in-flight deploy holds the other apps",
			run: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.claim("p1")
				e.exec(startEntry, "p1")
				if err := e.st.ReleaseQueueEntry(e.t.Context(), e.ids["p1"], "w1", time.Hour); err != nil {
					e.t.Fatalf("ReleaseQueueEntry: %v", err)
				}
				e.deploy("g1", "grafana", normal)
				e.claim("")
				e.deploy("w1", "web", normal)
				e.claim("w1")
				e.finish("w1")
				e.finish("p1")
				e.claim("g1")
			},
		},
		{
			name: "a claimed queued deploy holds the other apps",
			run: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.deploy("g1", "grafana", normal)
				e.claim("p1")
				e.claim("")
				e.exec(completeEntry, "p1")
				e.claim("g1")
			},
		},
		{
			name: "a deploy held in queued does not hold the other apps",
			run: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.deploy("g1", "grafana", normal)
				e.exec(delayEntry, "p1")
				e.claim("g1")
			},
		},
		{
			name: "a queued rollback goes before the other apps",
			run: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.finish("p1")
				e.deploy("g1", "grafana", normal)
				e.rollback("r1", "prometheus", "p1")
				if reason, rejected := e.claimWithout("prometheus"); !rejected || reason != store.SkipShared {
					e.t.Fatalf("claim of g1 = %q, %v; want rejected as shared", reason, rejected)
				}
				e.claim("r1")
				e.exec(completeEntry, "r1")
				e.claim("g1")
			},
		},
		{
			name: "a rollback held by a gate does not hold the other apps",
			run: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.finish("p1")
				e.deploy("g1", "grafana", normal)
				e.rollback("r1", "prometheus", "p1")
				e.exec(delayEntry, "r1")
				e.claim("g1")
			},
		},
		{
			name: "queued rollbacks run oldest first",
			run: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.deploy("g1", "grafana", normal)
				e.finish("p1")
				e.finish("g1")
				e.rollback("r1", "prometheus", "p1")
				e.rollback("r2", "grafana", "g1")
				if reason, rejected := e.claimWithout("prometheus"); !rejected || reason != store.SkipShared {
					e.t.Fatalf("claim of r2 = %q, %v; want rejected as shared", reason, rejected)
				}
				e.claim("r1")
				e.exec(completeEntry, "r1")
				e.claim("r2")
			},
		},
		{
			name: "a deploy in staging holds the other apps",
			run: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.claim("p1")
				e.exec(stageEntry, "p1")
				if err := e.st.ReleaseQueueEntry(e.t.Context(), e.ids["p1"], "w1", time.Hour); err != nil {
					e.t.Fatalf("ReleaseQueueEntry: %v", err)
				}
				e.deploy("g1", "grafana", normal)
				e.claim("")
				e.finish("p1")
				e.claim("g1")
			},
		},
		{
			name: "a deploy held in staging by a freeze does not hold the other apps",
			run: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.claim("p1")
				e.exec(stageEntry, "p1")
				e.holdStaging("p1")
				if err := e.st.ReleaseQueueEntry(e.t.Context(), e.ids["p1"], "w1", time.Hour); err != nil {
					e.t.Fatalf("ReleaseQueueEntry: %v", err)
				}
				e.deploy("g1", "grafana", normal)
				e.claim("g1")
			},
		},
		{
			name: "a deploy held in staging by a freeze does not hold the other apps while its handler holds the lease",
			run: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.claim("p1")
				e.exec(stageEntry, "p1")
				e.holdStaging("p1")
				e.deploy("g1", "grafana", normal)
				got, ok, err := e.st.ClaimBatch(e.t.Context(), "w2", testLease, nil, store.Holds{Shared: e.peers})
				if err != nil || !ok || got.Deployment.ID != e.ids["g1"] {
					e.t.Fatalf("ClaimBatch = %d, %v, %v; want g1 beside the leased, held p1", got.Deployment.ID, ok, err)
				}
			},
		},
		{
			name: "deploys already in flight resume",
			run: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.deploy("g1", "grafana", normal)
				e.exec(startEntry, "p1")
				e.exec(startEntry, "g1")
				e.claim("p1")
				e.exec(completeEntry, "p1")
				e.claim("g1")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newBatchEnv(t, 10)
			e.peers = sharing("prometheus", "grafana")
			tt.run(e)
		})
	}
}

func (e *batchEnv) waits() map[string]string {
	e.t.Helper()
	entries, err := e.st.QueueEntries(e.t.Context(), "")
	if err != nil {
		e.t.Fatalf("QueueEntries: %v", err)
	}
	if err := e.st.FillWaits(e.t.Context(), entries, e.holds()); err != nil {
		e.t.Fatalf("FillWaits: %v", err)
	}
	waits := map[string]string{}
	for _, entry := range entries {
		w := entry.WaitingFor
		if w == nil {
			continue
		}
		name := e.names[entry.Deployment.ID]
		switch w.Reason {
		case core.WaitSharedApplication:
			holder := e.names[w.DeploymentID]
			if w.App != e.apps[holder] || w.ArgoCDApplication != "argocd/monitoring" {
				e.t.Errorf("wait of %s = %+v, want %s of argocd/monitoring", name, *w, e.apps[holder])
			}
			waits[name] = holder
		case core.WaitAppLocked, core.WaitGlobalFreeze:
			locked := e.apps[name]
			if w.Lock.Global {
				locked = ""
			}
			if w.App != locked {
				e.t.Errorf("wait of %s names app %q, want %q", name, w.App, locked)
			}
			waits[name] = string(w.Reason) + ":" + w.Lock.Owner
		case core.WaitGatePending:
			if w.RetryAt == nil || !w.RetryAt.Equal(entry.AvailableAt) || w.GateMessage != "outside the deploy window" {
				e.t.Errorf("wait of %s = %+v, want a retry at %s with the gate message", name, *w, entry.AvailableAt)
			}
			waits[name] = string(w.Reason) + ":" + w.Gate
		case core.WaitPromoteAfter:
			if w.DeploymentNumber == 0 {
				if w.TimeoutAt == nil || w.CommitSHA == "" {
					e.t.Errorf("wait of %s = %+v, want a commit and a timeout", name, *w)
				}
				waits[name] = string(w.Reason) + ":" + w.App
				continue
			}
			holder := e.names[w.DeploymentID]
			if w.App != e.apps[holder] || w.CommitSHA != e.shas[holder] {
				e.t.Errorf("wait of %s = %+v, want %s of %s", name, *w, holder, e.apps[holder])
			}
			waits[name] = holder
		default:
			e.t.Errorf("wait of %s has reason %q", name, w.Reason)
		}
	}
	return waits
}

func (e *batchEnv) freeze(app, owner string, expiresIn time.Duration) {
	e.t.Helper()
	req := core.LockRequest{Owner: owner, Reason: "release"}
	if app != "" {
		req.Target = appTarget(app)
	}
	if expiresIn > 0 {
		req.ExpiresIn = &expiresIn
	}
	mustFreeze(e.t, e.st, req)
}

func (e *batchEnv) beforeGate(name string, status core.GateStatus) {
	e.t.Helper()
	mustRecord(e.t, e.st, core.GateResult{
		DeploymentID: e.ids[name], Name: "window", Type: "schedule", Phase: core.GatePhaseBefore, Status: status, Message: "outside the deploy window",
	})
}

func TestFillWaits(t *testing.T) {
	t.Parallel()

	const normal = core.PriorityNormal
	tests := []struct {
		name  string
		setup func(e *batchEnv)
		want  map[string]string
	}{
		{
			name: "a claimed deploy holds the next deploy of the other app",
			setup: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.deploy("g1", "grafana", normal)
				e.deploy("g2", "grafana", normal)
				e.claim("p1")
			},
			want: map[string]string{"g1": "p1"},
		},
		{
			name: "an in-flight deploy holds the other app",
			setup: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.exec(startEntry, "p1")
				e.deploy("g1", "grafana", normal)
			},
			want: map[string]string{"g1": "p1"},
		},
		{
			name: "a queued rollback holds the other app",
			setup: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.finish("p1")
				e.deploy("g1", "grafana", normal)
				e.rollback("r1", "prometheus", "p1")
			},
			want: map[string]string{"g1": "r1"},
		},
		{
			name: "queued deploys of both apps wait on nothing",
			setup: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.deploy("g1", "grafana", normal)
			},
			want: map[string]string{},
		},
		{
			name: "a deploy delayed without a pending before gate shows no wait",
			setup: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.claim("p1")
				e.deploy("g1", "grafana", normal)
				e.beforeGate("g1", core.GatePassed)
				e.exec(delayEntry, "g1")
			},
			want: map[string]string{},
		},
		{
			name: "a pending before gate outranks a shared Application",
			setup: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.claim("p1")
				e.deploy("g1", "grafana", normal)
				e.beforeGate("g1", core.GatePending)
				e.exec(delayEntry, "g1")
			},
			want: map[string]string{"g1": "gate_pending:window"},
		},
		{
			name: "a pending before gate due for its retry shows the shared wait",
			setup: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.claim("p1")
				e.deploy("g1", "grafana", normal)
				e.beforeGate("g1", core.GatePending)
			},
			want: map[string]string{"g1": "p1"},
		},
		{
			name: "a deploy behind one held back by a gate waits for its own app",
			setup: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.claim("p1")
				e.deploy("g1", "grafana", normal)
				e.deploy("g2", "grafana", core.PriorityUrgent)
				e.exec(delayEntry, "g2")
				prometheus := store.AppID(queryInt(e.t, e.st, "SELECT id FROM apps WHERE name = 'prometheus'"))
				if d, ok, err := store.ClaimExcluding(e.t.Context(), e.st, "w2", testLease, []store.AppID{prometheus}); ok || err != nil {
					e.t.Fatalf("claim of grafana = %s, %v, %v; want nothing while g2 waits for its gate", e.names[d.ID], ok, err)
				}
			},
			want: map[string]string{},
		},
		{
			name: "an app that shares nothing does not wait",
			setup: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.claim("p1")
				e.deploy("w1", "web", normal)
			},
			want: map[string]string{},
		},
		{
			name: "an app lock outranks a pending gate and a shared Application",
			setup: func(e *batchEnv) {
				e.deploy("p1", "prometheus", normal)
				e.claim("p1")
				e.deploy("g1", "grafana", normal)
				e.beforeGate("g1", core.GatePending)
				e.exec(delayEntry, "g1")
				e.freeze("grafana", "alice", 0)
			},
			want: map[string]string{"g1": "app_locked:alice"},
		},
		{
			name: "a global freeze holds every app",
			setup: func(e *batchEnv) {
				e.deploy("w1", "web", normal)
				e.deploy("w2", "web", normal)
				e.freeze("", "bob", time.Hour)
			},
			want: map[string]string{"w1": "global_freeze:bob"},
		},
		{
			name: "a global freeze outranks a pending gate",
			setup: func(e *batchEnv) {
				e.deploy("w1", "web", normal)
				e.beforeGate("w1", core.GatePending)
				e.exec(delayEntry, "w1")
				e.freeze("", "bob", 0)
			},
			want: map[string]string{"w1": "global_freeze:bob"},
		},
		{
			name: "the lock without an expiry binds",
			setup: func(e *batchEnv) {
				e.deploy("w1", "web", normal)
				e.freeze("web", "alice", 0)
				e.freeze("", "bob", time.Hour)
			},
			want: map[string]string{"w1": "app_locked:alice"},
		},
		{
			name: "the lock expiring last binds",
			setup: func(e *batchEnv) {
				e.deploy("w1", "web", normal)
				e.freeze("web", "alice", time.Hour)
				e.freeze("", "bob", 2*time.Hour)
			},
			want: map[string]string{"w1": "global_freeze:bob"},
		},
		{
			name: "a rollback is never held by a lock",
			setup: func(e *batchEnv) {
				e.deploy("w0", "web", normal)
				e.finish("w0")
				e.rollback("r1", "web", "w0")
				e.freeze("web", "alice", 0)
			},
			want: map[string]string{},
		},
		{
			name: "an in-flight deploy of the locked app shows no wait",
			setup: func(e *batchEnv) {
				e.deploy("w1", "web", normal)
				e.deploy("w2", "web", normal)
				e.exec(startEntry, "w1")
				e.freeze("web", "alice", 0)
			},
			want: map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newBatchEnv(t, 10)
			e.peers = sharing("prometheus", "grafana")
			tt.setup(e)
			if got := e.waits(); !maps.Equal(got, tt.want) {
				t.Errorf("waits = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFillWaitsWithoutSharedApplications(t *testing.T) {
	t.Parallel()

	e := newBatchEnv(t, 10)
	e.deploy("w1", "web", core.PriorityNormal)
	e.freeze("web", "alice", 0)
	if got, want := e.waits(), map[string]string{"w1": "app_locked:alice"}; !maps.Equal(got, want) {
		t.Errorf("waits = %v, want %v", got, want)
	}
}

func TestClaimBatchWaitsForAClaimOfAnAppSharingTheApplication(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		first, second store.Shared
	}{
		{name: "same configuration", first: sharing("prometheus", "grafana"), second: sharing("prometheus", "grafana")},
		{name: "second replica knows another app", first: sharing("prometheus", "grafana"), second: sharing("prometheus", "grafana", "alertmanager")},
		{name: "first replica knows only its own app", first: sharing("prometheus"), second: sharing("prometheus", "grafana")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			prometheus := mustCreate(t, st, deploymentOf("prometheus", randomSHA(t)), 0)
			mustCreate(t, st, deploymentOf("grafana", randomSHA(t)), 0)
			type claimed struct {
				ok  bool
				err error
			}
			second := make(chan claimed, 1)
			err := st.InTx(t.Context(), func(tx *store.Store) error {
				got, ok, err := tx.ClaimBatch(t.Context(), "w1", testLease, nil, store.Holds{Shared: tt.first})
				if err != nil || !ok || got.Deployment.ID != prometheus.ID {
					t.Fatalf("ClaimBatch = %d, %v, %v; want deployment %d", got.Deployment.ID, ok, err, prometheus.ID)
				}
				go func() {
					_, ok, err := st.ClaimBatch(t.Context(), "w2", testLease, nil, store.Holds{Shared: tt.second})
					second <- claimed{ok: ok, err: err}
				}()
				deadline := time.Now().Add(10 * time.Second)
				for {
					n, err := store.SharedApplicationWaiters(t.Context(), st)
					if err != nil {
						t.Fatalf("SharedApplicationWaiters: %v", err)
					}
					if n > 0 {
						return nil
					}
					if time.Now().After(deadline) {
						t.Fatal("the second claim did not wait for the first")
					}
					time.Sleep(10 * time.Millisecond)
				}
			})
			if err != nil {
				t.Fatalf("InTx: %v", err)
			}
			if got := <-second; got.err != nil || got.ok {
				t.Errorf("second ClaimBatch = %v, %v; want nothing while prometheus is claimed", got.ok, got.err)
			}
		})
	}
}

func TestClaimBatchUsesTheTargetLimit(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	var web, api []core.DeploymentID
	for range 3 {
		web = append(web, mustCreate(t, st, deploymentOf("web", randomSHA(t)), 0).ID)
		api = append(api, mustCreate(t, st, deploymentOf("api", randomSHA(t)), 0).ID)
	}
	limits := map[string]int{"web": 2, "api": 3}
	var seen []core.Target
	limit := func(target core.Target) int {
		seen = append(seen, target)
		return limits[target.App]
	}
	want := map[string]core.DeploymentID{"web": web[1], "api": api[2]}
	for range 2 {
		got, ok, err := st.ClaimBatch(t.Context(), "w1", testLease, limit, store.Holds{})
		if err != nil || !ok {
			t.Fatalf("ClaimBatch = %v, %v", ok, err)
		}
		if got.Deployment.ID != want[got.Deployment.Target.App] {
			t.Errorf("claimed %d for %s, want %d", got.Deployment.ID, got.Deployment.Target, want[got.Deployment.Target.App])
		}
	}
	if len(seen) != 2 || seen[0].Environment != "prod" {
		t.Errorf("limit called with %v", seen)
	}
}

func TestClaimBatchRejectsInvalidArguments(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	mustCreate(t, st, newDeployment("web"), 0)
	tests := []struct {
		name   string
		worker string
		lease  time.Duration
	}{
		{name: "empty worker", worker: "", lease: time.Minute},
		{name: "zero lease", worker: "w1", lease: 0},
	}
	for _, tt := range tests {
		if _, ok, err := st.ClaimBatch(t.Context(), tt.worker, tt.lease, nil, store.Holds{}); err == nil || ok {
			t.Errorf("%s: ClaimBatch = %v, %v; want error", tt.name, ok, err)
		}
	}
	got, ok, err := st.ClaimBatch(t.Context(), "w1", testLease, nil, store.Holds{})
	if err != nil || !ok || len(got.Superseded) != 0 {
		t.Errorf("ClaimBatch with nil limit = %+v, %v, %v", got, ok, err)
	}
}

func TestClaimBatchConcurrent(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	const apps, perApp, workers = 4, 5, 16
	newest := map[string]core.DeploymentID{}
	for i := range apps * perApp {
		app := fmt.Sprintf("app-%d", i%apps)
		d, _, err := st.EnqueueDeployment(t.Context(), deploymentOf(app, randomSHA(t)), core.PriorityNormal)
		if err != nil {
			t.Fatalf("EnqueueDeployment: %v", err)
		}
		newest[app] = d.ID
	}

	var mu sync.Mutex
	claimed := map[string][]core.DeploymentID{}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := range workers {
		wg.Go(func() {
			<-start
			got, ok, err := st.ClaimBatch(t.Context(), fmt.Sprintf("worker-%d", w), testLease, func(core.Target) int { return 10 }, store.Holds{})
			if err != nil {
				t.Errorf("ClaimBatch: %v", err)
				return
			}
			if ok {
				mu.Lock()
				claimed[got.Deployment.Target.App] = append(claimed[got.Deployment.Target.App], got.Deployment.ID)
				mu.Unlock()
			}
		})
	}
	close(start)
	wg.Wait()

	if len(claimed) != apps {
		t.Errorf("claimed work for %d apps, want %d", len(claimed), apps)
	}
	for app, ids := range claimed {
		if len(ids) != 1 || ids[0] != newest[app] {
			t.Errorf("%s claimed %v, want only %d", app, ids, newest[app])
		}
	}
	if n := queryInt(t, st, "SELECT count(*) FROM deployments WHERE state = 'superseded'"); n != apps*(perApp-1) {
		t.Errorf("%d superseded deployments, want %d", n, apps*(perApp-1))
	}
	if n := queryInt(t, st, "SELECT count(*) FROM queue_entries"); n != apps {
		t.Errorf("%d queue entries left, want %d", n, apps)
	}
}

func TestClaimBatchSupersedingRacesAReport(t *testing.T) {
	t.Parallel()

	e := newBatchEnv(t, 1)
	for i := range 30 {
		app := fmt.Sprintf("web-%d", i)
		e.deploy("c1", app, core.PriorityNormal)
		e.deploy("hotfix", app, core.PriorityUrgent)
		c1, err := e.st.GetDeployment(t.Context(), e.ids["c1"])
		if err != nil {
			t.Fatalf("GetDeployment: %v", err)
		}
		mustExec(t, e.st, delayEntry, c1.ID)
		mustRecord(t, e.st, externalResult(c1.ID, core.GatePending))

		var (
			wg        sync.WaitGroup
			reportErr error
			claimErr  error
			claimed   store.ClaimedBatch
		)
		wg.Go(func() {
			_, _, reportErr = e.st.SaveGateReport(t.Context(), gateReport(c1.ID, core.GatePassed), reportAudit(c1, core.GatePassed))
		})
		wg.Go(func() {
			claimed, _, claimErr = e.st.ClaimBatch(t.Context(), "w1", testLease, func(core.Target) int { return 1 }, store.Holds{})
		})
		wg.Wait()

		if claimErr != nil || claimed.Deployment.ID != e.ids["hotfix"] || !slices.Equal(claimed.Superseded, []core.DeploymentID{c1.ID}) {
			t.Fatalf("round %d: ClaimBatch = %+v, %v; want hotfix superseding c1", i, claimed, claimErr)
		}
		if reportErr != nil && !errors.Is(reportErr, core.ErrGateDecided) {
			t.Fatalf("round %d: report = %v, want it saved or refused as decided", i, reportErr)
		}
		e.exec(completeEntry, "hotfix")
	}
}

func TestClaimBatchSupersedingRacesATransitionUnderAnExpiredLease(t *testing.T) {
	t.Parallel()

	e := newBatchEnv(t, 1)
	for i := range 100 {
		app := fmt.Sprintf("web-%d", i)
		e.deploy("c1", app, core.PriorityNormal)
		e.deploy("hotfix", app, core.PriorityUrgent)
		e.exec(expireLeaseOfW0, "c1")
		mustRecord(t, e.st, externalResult(e.ids["c1"], core.GatePending))

		var (
			wg            sync.WaitGroup
			transitionErr error
			claimErr      error
			claimed       store.ClaimedBatch
			found         bool
		)
		wg.Go(func() {
			_, transitionErr = e.st.TransitionDeployment(t.Context(), store.Transition{
				ID: e.ids["c1"], From: core.StateQueued, To: core.StateFailed, Actor: "doorstep", FailureReason: "gate failed",
			})
		})
		wg.Go(func() {
			claimed, found, claimErr = e.st.ClaimBatch(t.Context(), "w1", testLease, func(core.Target) int { return 1 }, store.Holds{})
		})
		wg.Wait()

		if claimErr != nil {
			t.Fatalf("round %d: ClaimBatch = %v", i, claimErr)
		}
		if transitionErr != nil && !errors.Is(transitionErr, core.ErrStateConflict) {
			t.Fatalf("round %d: transition = %v, want it applied or refused as a state conflict", i, transitionErr)
		}
		var superseded []core.DeploymentID
		if transitionErr != nil {
			superseded = []core.DeploymentID{e.ids["c1"]}
		}
		if (found || transitionErr != nil) && (claimed.Deployment.ID != e.ids["hotfix"] || !slices.Equal(claimed.Superseded, superseded)) {
			t.Fatalf("round %d: ClaimBatch = %+v, want hotfix superseding %v", i, claimed, superseded)
		}
		e.exec(completeEntry, "hotfix")
	}
}

const expireLeaseOfW0 = "UPDATE queue_entries SET lease_owner = 'w0', lease_expires_at = now() - interval '1 second' WHERE deployment_id = $1"
