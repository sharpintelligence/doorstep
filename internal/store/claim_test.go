package store_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

const (
	testLease = time.Minute
	none      = -1
)

type claimEnv struct {
	t   *testing.T
	st  *store.Store
	ids []core.DeploymentID
}

func (e *claimEnv) enqueue(app string, priority int) {
	e.t.Helper()
	e.ids = append(e.ids, mustCreate(e.t, e.st, newDeployment(app), priority).ID)
}

func (e *claimEnv) exec(sql string, entry int) {
	e.t.Helper()
	mustExec(e.t, e.st, sql, e.ids[entry])
}

func (e *claimEnv) expectClaim(worker string, want, wantAttempt int) {
	e.t.Helper()
	before := dbNow(e.t, e.st)
	d, c, ok, err := e.st.Claim(e.t.Context(), worker, testLease)
	if err != nil {
		e.t.Fatalf("Claim: %v", err)
	}
	if want == none {
		if ok {
			e.t.Fatalf("Claim returned deployment %d (%s), want nothing", d.ID, d.Target)
		}
		return
	}
	if !ok {
		e.t.Fatalf("Claim returned nothing, want entry %d (deployment %d)", want, e.ids[want])
	}
	if d.ID != e.ids[want] {
		e.t.Fatalf("Claim returned deployment %d, want entry %d (deployment %d)", d.ID, want, e.ids[want])
	}
	if c.Attempt != wantAttempt {
		e.t.Errorf("Attempt = %d, want %d", c.Attempt, wantAttempt)
	}
	if c.LeaseExpiresAt.Before(before.Add(testLease)) || c.LeaseExpiresAt.After(dbNow(e.t, e.st).Add(testLease)) {
		e.t.Errorf("LeaseExpiresAt = %v, want about %v from now", c.LeaseExpiresAt, testLease)
	}
	owner := ""
	if err := store.QueryRowSQL(e.t.Context(), e.st, "SELECT lease_owner FROM queue_entries WHERE deployment_id = $1", d.ID).Scan(&owner); err != nil {
		e.t.Fatalf("read lease owner: %v", err)
	}
	if owner != worker {
		e.t.Errorf("lease_owner = %q, want %q", owner, worker)
	}
}

const (
	completeEntry = "DELETE FROM queue_entries WHERE deployment_id = $1"
	expireLease   = "UPDATE queue_entries SET lease_expires_at = now() - interval '1 second' WHERE deployment_id = $1"
	delayEntry    = "UPDATE queue_entries SET available_at = now() + interval '1 hour' WHERE deployment_id = $1"
	releaseEntry  = "UPDATE queue_entries SET available_at = now() - interval '1 second' WHERE deployment_id = $1"
	cancelEntry   = "UPDATE deployments SET state = 'cancelled' WHERE id = $1"
	startEntry    = "UPDATE deployments SET state = 'resolving', started_at = now() WHERE id = $1"

	succeedDeployment = "UPDATE deployments SET state = 'succeeded', finished_at = now() WHERE id = $1"
)

func TestClaim(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		run  func(e *claimEnv)
	}{
		{
			name: "empty queue",
			run: func(e *claimEnv) {
				e.expectClaim("w1", none, 0)
			},
		},
		{
			name: "fifo within an app",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("web", 0)
				e.enqueue("web", 0)
				e.expectClaim("w1", 0, 1)
				e.exec(completeEntry, 0)
				e.expectClaim("w1", 1, 1)
				e.exec(completeEntry, 1)
				e.expectClaim("w1", 2, 1)
				e.exec(completeEntry, 2)
				e.expectClaim("w1", none, 0)
			},
		},
		{
			name: "priority ahead of id",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("web", 10)
				e.enqueue("web", 5)
				e.expectClaim("w1", 1, 1)
				e.exec(completeEntry, 1)
				e.expectClaim("w1", 2, 1)
				e.exec(completeEntry, 2)
				e.expectClaim("w1", 0, 1)
			},
		},
		{
			name: "global order prefers priority then id across apps",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("api", 0)
				e.enqueue("db", 3)
				e.expectClaim("w1", 2, 1)
				e.expectClaim("w2", 0, 1)
				e.expectClaim("w3", 1, 1)
			},
		},
		{
			name: "second entry blocked while first is leased",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("web", 0)
				e.expectClaim("w1", 0, 1)
				e.expectClaim("w2", none, 0)
			},
		},
		{
			name: "entry behind an unavailable head waits",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("web", 0)
				e.exec(delayEntry, 0)
				e.expectClaim("w1", none, 0)
				e.exec(releaseEntry, 0)
				e.expectClaim("w1", 0, 1)
			},
		},
		{
			name: "other apps claimable in parallel",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("web", 0)
				e.enqueue("api", 0)
				e.expectClaim("w1", 0, 1)
				e.expectClaim("w2", 2, 1)
				e.expectClaim("w3", none, 0)
			},
		},
		{
			name: "same environment name in different apps is independent",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("worker", 0)
				e.expectClaim("w1", 0, 1)
				e.expectClaim("w1", 1, 1)
			},
		},
		{
			name: "future available_at not claimable",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.exec(delayEntry, 0)
				e.expectClaim("w1", none, 0)
				e.exec(releaseEntry, 0)
				e.expectClaim("w1", 0, 1)
			},
		},
		{
			name: "expired lease is reclaimed with attempts incremented",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("web", 0)
				e.expectClaim("w1", 0, 1)
				e.expectClaim("w2", none, 0)
				e.exec(expireLease, 0)
				e.expectClaim("w2", 0, 2)
				e.exec(expireLease, 0)
				e.expectClaim("w3", 0, 3)
			},
		},
		{
			name: "high priority entry waits for a live lease in its app",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.expectClaim("w1", 0, 1)
				e.enqueue("web", 100)
				e.expectClaim("w2", none, 0)
				e.exec(expireLease, 0)
				e.expectClaim("w2", 1, 1)
				e.expectClaim("w3", none, 0)
			},
		},
		{
			name: "terminal entry is skipped and does not hold the line",
			run: func(e *claimEnv) {
				e.enqueue("web", 10)
				e.enqueue("web", 0)
				e.exec(cancelEntry, 0)
				e.expectClaim("w1", 1, 1)
				e.expectClaim("w2", none, 0)
			},
		},
		{
			name: "terminal entry with a live lease still blocks its app",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.expectClaim("w1", 0, 1)
				e.exec(cancelEntry, 0)
				e.enqueue("web", 0)
				e.enqueue("api", 0)
				e.expectClaim("w2", 2, 1)
				e.expectClaim("w2", none, 0)
				e.exec(expireLease, 0)
				e.expectClaim("w2", 1, 1)
			},
		},
		{
			name: "expired terminal entry is never reclaimed",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.expectClaim("w1", 0, 1)
				e.exec(cancelEntry, 0)
				e.exec(expireLease, 0)
				e.expectClaim("w2", none, 0)
			},
		},
		{
			name: "in-flight deployment outranks a higher priority entry after its lease expires",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.expectClaim("w1", 0, 1)
				e.exec(startEntry, 0)
				e.exec(expireLease, 0)
				e.enqueue("web", 100)
				e.enqueue("web", 200)
				e.expectClaim("w2", 0, 2)
				e.expectClaim("w3", none, 0)
			},
		},
		{
			name: "in-flight deployments are resumed before queued work of other apps",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("api", 200)
				e.expectClaim("w1", 1, 1)
				e.expectClaim("w1", 0, 1)
				e.exec(startEntry, 0)
				e.exec(expireLease, 0)
				e.exec(completeEntry, 1)
				e.enqueue("db", 200)
				e.expectClaim("w2", 0, 2)
				e.expectClaim("w2", 2, 1)
			},
		},
		{
			name: "high priority entry claimable once the leased entry completes",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("web", 0)
				e.expectClaim("w1", 0, 1)
				e.enqueue("web", 100)
				e.expectClaim("w2", none, 0)
				e.exec(completeEntry, 0)
				e.expectClaim("w2", 2, 1)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(&claimEnv{t: t, st: storetest.Open(t)})
		})
	}
}

func (e *claimEnv) enqueueRollback(app string, priority int) {
	e.t.Helper()
	d := newDeployment(app)
	d.Kind = core.KindRollback
	origin := e.ids[0]
	d.RollbackOfID = &origin
	e.ids = append(e.ids, mustCreate(e.t, e.st, d, priority).ID)
}

func (e *claimEnv) freeze(app string) {
	e.t.Helper()
	var target *core.Target
	if app != "" {
		target = &core.Target{App: app, Environment: "prod"}
	}
	if _, _, err := e.st.AcquireFreeze(e.t.Context(), core.LockRequest{Target: target, Owner: "ops", Reason: "test"}); err != nil {
		e.t.Fatalf("AcquireFreeze(%q): %v", app, err)
	}
}

func (e *claimEnv) unfreeze(app string) {
	e.t.Helper()
	var target *core.Target
	if app != "" {
		target = &core.Target{App: app, Environment: "prod"}
	}
	if _, err := e.st.ReleaseFreeze(e.t.Context(), target, "ops"); err != nil {
		e.t.Fatalf("ReleaseFreeze(%q): %v", app, err)
	}
}

func (e *claimEnv) execAll(sql string) {
	e.t.Helper()
	mustExec(e.t, e.st, sql)
}

const (
	expireAllFreezes = "UPDATE locks SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second' WHERE kind = 'freeze'"
)

func TestClaimHonoursFreezes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		run  func(e *claimEnv)
	}{
		{
			name: "app freeze blocks a queued deploy but not other apps",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("api", 0)
				e.freeze("web")
				e.expectClaim("w1", 1, 1)
				e.expectClaim("w2", none, 0)
			},
		},
		{
			name: "frozen app sorting first does not hide other work",
			run: func(e *claimEnv) {
				e.enqueue("web", 10)
				e.enqueue("api", 0)
				e.freeze("web")
				e.expectClaim("w1", 1, 1)
			},
		},
		{
			name: "frozen head holds the entries behind it",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("web", 0)
				e.freeze("web")
				e.expectClaim("w1", none, 0)
				e.unfreeze("web")
				e.expectClaim("w1", 0, 1)
			},
		},
		{
			name: "global freeze blocks every queued deploy",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("api", 0)
				e.freeze("")
				e.expectClaim("w1", none, 0)
				e.unfreeze("")
				e.expectClaim("w1", 0, 1)
				e.expectClaim("w1", 1, 1)
			},
		},
		{
			name: "expired freeze does not block",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueue("api", 0)
				e.freeze("web")
				e.freeze("")
				e.expectClaim("w1", none, 0)
				e.execAll(expireAllFreezes)
				e.expectClaim("w1", 0, 1)
				e.expectClaim("w1", 1, 1)
			},
		},
		{
			name: "active deployment with an expired lease is reclaimed under an app freeze",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.expectClaim("w1", 0, 1)
				e.exec(startEntry, 0)
				e.freeze("web")
				e.exec(expireLease, 0)
				e.expectClaim("w2", 0, 2)
			},
		},
		{
			name: "active deployment with an expired lease is reclaimed under a global freeze",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.expectClaim("w1", 0, 1)
				e.exec(startEntry, 0)
				e.freeze("")
				e.exec(expireLease, 0)
				e.expectClaim("w2", 0, 2)
			},
		},
		{
			name: "rollback runs under an app freeze ahead of the frozen deploy",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.enqueueRollback("web", 100)
				e.freeze("web")
				e.expectClaim("w1", 1, 1)
				e.exec(completeEntry, 1)
				e.expectClaim("w1", none, 0)
			},
		},
		{
			name: "rollback runs under a global freeze",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				e.exec(cancelEntry, 0)
				e.enqueueRollback("web", 100)
				e.enqueue("api", 0)
				e.freeze("")
				e.expectClaim("w1", 1, 1)
				e.expectClaim("w1", none, 0)
			},
		},
		{
			name: "freeze on another environment does not block",
			run: func(e *claimEnv) {
				e.enqueue("web", 0)
				if _, _, err := e.st.AcquireFreeze(e.t.Context(), core.LockRequest{Target: &core.Target{App: "web", Environment: "staging"}, Owner: "ops", Reason: "staging"}); err != nil {
					e.t.Fatalf("AcquireFreeze: %v", err)
				}
				e.expectClaim("w1", 0, 1)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.run(&claimEnv{t: t, st: storetest.Open(t)})
		})
	}
}

func TestClaimRecheckRejectsFreezeCommittedDuringClaim(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		app    string
		freeze string
	}{
		{name: "app freeze", app: "web", freeze: "INSERT INTO locks (app_id, kind, owner) SELECT id, 'freeze', 'ops' FROM apps WHERE name = 'web'"},
		{name: "global freeze", app: "web", freeze: "INSERT INTO locks (app_id, kind, owner) VALUES (NULL, 'freeze', 'ops')"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			mustCreate(t, st, newDeployment(tt.app), 0)
			mustExec(t, st, "CREATE FUNCTION freeze_on_lease() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN "+tt.freeze+"; RETURN NEW; END $$")
			mustExec(t, st, "CREATE TRIGGER freeze_on_lease AFTER UPDATE OF lease_owner ON queue_entries FOR EACH ROW WHEN (NEW.lease_owner IS NOT NULL) EXECUTE FUNCTION freeze_on_lease()")

			d, ok, err := store.ClaimExcluding(t.Context(), st, "w1", testLease, []store.AppID{})
			if reason, rejected := store.ClaimRejectReason(err); !rejected || reason != store.SkipFrozen || ok {
				t.Fatalf("ClaimExcluding = %d, %v, %v; want the claim rejected as frozen", d.ID, ok, err)
			}
			if n := queryInt(t, st, "SELECT count(*) FROM queue_entries WHERE lease_owner IS NOT NULL"); n != 0 {
				t.Errorf("rejected claim left %d leases", n)
			}
		})
	}
}

func TestClaimReportsSkippedTargets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		trigger string
		want    store.SkipReason
	}{
		{
			name:    "frozen",
			trigger: "INSERT INTO locks (app_id, kind, owner) VALUES (NEW.app_id, 'freeze', 'ops') ON CONFLICT DO NOTHING",
			want:    store.SkipFrozen,
		},
		{
			name:    "leased",
			trigger: "UPDATE queue_entries SET lease_owner = 'other', lease_expires_at = now() + interval '1 minute' WHERE app_id = NEW.app_id AND deployment_id <> NEW.deployment_id AND lease_owner IS NULL",
			want:    store.SkipLeased,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			web := mustCreate(t, st, newDeployment("web"), 1)
			mustCreate(t, st, newDeployment("web"), 0)
			api := mustCreate(t, st, newDeployment("api"), 0)
			webAppID := queryInt(t, st, "SELECT app_id FROM queue_entries WHERE deployment_id = $1", web.ID)
			mustExec(t, st, "CREATE FUNCTION skip_on_lease() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN "+tt.trigger+"; RETURN NEW; END $$")
			mustExec(t, st, fmt.Sprintf("CREATE TRIGGER skip_on_lease AFTER UPDATE OF lease_owner ON queue_entries FOR EACH ROW WHEN (NEW.lease_owner = 'w1' AND NEW.deployment_id = %d) EXECUTE FUNCTION skip_on_lease()", web.ID))

			d, c, ok, err := st.Claim(t.Context(), "w1", testLease)
			if err != nil || !ok || d.ID != api.ID {
				t.Fatalf("Claim = %d, %v, %v; want deployment %d", d.ID, ok, err, api.ID)
			}
			want := []store.SkippedTarget{{AppID: store.AppID(webAppID), Reason: tt.want}}
			if fmt.Sprint(c.Skipped) != fmt.Sprint(want) {
				t.Errorf("Skipped = %+v, want %+v", c.Skipped, want)
			}
		})
	}
}

func TestClaimAndGlobalFreezeAreOrdered(t *testing.T) {
	t.Parallel()

	t.Run("freeze waits for an open claim", func(t *testing.T) {
		t.Parallel()
		st := storetest.Open(t)
		created := mustCreate(t, st, newDeployment("web"), 0)
		frozen := make(chan error, 1)
		err := st.InTx(t.Context(), func(tx *store.Store) error {
			d, ok, err := store.ClaimExcluding(t.Context(), tx, "w1", testLease, []store.AppID{})
			if err != nil || !ok || d.ID != created.ID {
				t.Fatalf("ClaimExcluding = %d, %v, %v", d.ID, ok, err)
			}
			go func() {
				_, _, err := st.AcquireFreeze(t.Context(), freeze(nil, "ops", "freeze"))
				frozen <- err
			}()
			waitForGlobalFreezeWaiter(t, st)
			select {
			case err := <-frozen:
				t.Fatalf("AcquireFreeze returned %v before the claim committed", err)
			default:
			}
			return nil
		})
		if err != nil {
			t.Fatalf("InTx: %v", err)
		}
		if err := <-frozen; err != nil {
			t.Fatalf("AcquireFreeze: %v", err)
		}
		if n := queryInt(t, st, "SELECT count(*) FROM queue_entries WHERE lease_owner = 'w1'"); n != 1 {
			t.Errorf("claim leases = %d, want 1", n)
		}
	})

	t.Run("claim waits for an open freeze", func(t *testing.T) {
		t.Parallel()
		st := storetest.Open(t)
		mustCreate(t, st, newDeployment("web"), 0)
		type claimed struct {
			ok  bool
			err error
		}
		done := make(chan claimed, 1)
		err := st.InTx(t.Context(), func(tx *store.Store) error {
			if _, _, err := tx.AcquireFreeze(t.Context(), freeze(nil, "ops", "freeze")); err != nil {
				t.Fatalf("AcquireFreeze: %v", err)
			}
			go func() {
				_, _, ok, err := st.Claim(t.Context(), "w1", testLease)
				done <- claimed{ok: ok, err: err}
			}()
			waitForGlobalFreezeWaiter(t, st)
			return nil
		})
		if err != nil {
			t.Fatalf("InTx: %v", err)
		}
		if got := <-done; got.err != nil || got.ok {
			t.Errorf("Claim after a global freeze = %v, %v; want nothing claimed", got.ok, got.err)
		}
	})
}

func waitForGlobalFreezeWaiter(t *testing.T, st *store.Store) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		n, err := store.GlobalFreezeWaiters(t.Context(), st)
		if err != nil {
			t.Fatalf("GlobalFreezeWaiters: %v", err)
		}
		if n > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("nothing waited for the global freeze lock")
}

func TestClaimTakesOnlyClaimableStates(t *testing.T) {
	t.Parallel()

	for _, state := range core.States() {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			d := mustCreate(t, st, newDeployment("web"), 0)
			mustExec(t, st, "UPDATE deployments SET state = $2 WHERE id = $1", d.ID, state)
			got, _, ok, err := st.Claim(t.Context(), "w1", testLease)
			if err != nil {
				t.Fatalf("Claim: %v", err)
			}
			if ok != state.Claimable() {
				t.Fatalf("Claim of a %s deployment = %v, want %v", state, ok, state.Claimable())
			}
			if ok && got.ID != d.ID {
				t.Errorf("Claim returned deployment %d, want %d", got.ID, d.ID)
			}
		})
	}
}

func TestClaimExcludesContendedApps(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		exclude []string
		want    string
	}{
		{name: "nothing excluded", exclude: nil, want: "web"},
		{name: "head app excluded", exclude: []string{"web"}, want: "api"},
		{name: "every app excluded", exclude: []string{"web", "api"}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			mustCreate(t, st, newDeployment("web"), 1)
			mustCreate(t, st, newDeployment("api"), 0)
			excluded := []store.AppID{}
			for _, app := range tt.exclude {
				id, err := st.EnsureApp(t.Context(), core.Target{App: app, Environment: "prod"})
				if err != nil {
					t.Fatalf("EnsureApp: %v", err)
				}
				excluded = append(excluded, id)
			}
			d, ok, err := store.ClaimExcluding(t.Context(), st, "w1", testLease, excluded)
			if err != nil {
				t.Fatalf("ClaimExcluding: %v", err)
			}
			if ok != (tt.want != "") || d.Target.App != tt.want {
				t.Errorf("ClaimExcluding = %q, %v; want %q", d.Target.App, ok, tt.want)
			}
		})
	}
}

func TestClaimRejectsInvalidArguments(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	mustCreate(t, st, newDeployment("web"), 0)
	tests := []struct {
		name   string
		worker string
		lease  time.Duration
	}{
		{name: "empty worker", worker: "", lease: time.Minute},
		{name: "blank worker", worker: "  ", lease: time.Minute},
		{name: "zero lease", worker: "w1", lease: 0},
		{name: "negative lease", worker: "w1", lease: -time.Second},
	}
	for _, tt := range tests {
		_, _, ok, err := st.Claim(t.Context(), tt.worker, tt.lease)
		if err == nil || ok {
			t.Errorf("%s: Claim(%q, %s) = ok %v, err %v; want error", tt.name, tt.worker, tt.lease, ok, err)
		}
	}
	if n := queryInt(t, st, "SELECT count(*) FROM queue_entries WHERE lease_owner IS NOT NULL"); n != 0 {
		t.Errorf("rejected claims leased %d entries", n)
	}
}

func TestClaimInsideTransactionRollsBack(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	created := mustCreate(t, st, newDeployment("web"), 0)
	err := st.InTx(t.Context(), func(tx *store.Store) error {
		d, _, ok, err := tx.Claim(t.Context(), "w1", testLease)
		if err != nil || !ok || d.ID != created.ID {
			t.Fatalf("Claim in transaction = %d, %v, %v", d.ID, ok, err)
		}
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatalf("InTx = %v", err)
	}
	d, c, ok, err := st.Claim(t.Context(), "w2", testLease)
	if err != nil || !ok || d.ID != created.ID || c.Attempt != 1 {
		t.Errorf("Claim after rollback = %d, %+v, %v, %v", d.ID, c, ok, err)
	}
}

var errRollback = errors.New("rollback")

func TestClaimConcurrent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		apps       int
		perApp     int
		workers    int
		priorities func(i int) int
	}{
		{name: "fifo", apps: 4, perApp: 3, workers: 16, priorities: func(int) int { return 0 }},
		{name: "mixed priorities", apps: 3, perApp: 4, workers: 12, priorities: func(i int) int { return (i * 7) % 3 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			head := map[core.Target]core.DeploymentID{}
			headPriority := map[core.Target]int{}
			for i := range tt.apps * tt.perApp {
				priority := tt.priorities(i)
				d := mustCreate(t, st, newDeployment(fmt.Sprintf("app-%d", i%tt.apps)), priority)
				if best, ok := headPriority[d.Target]; !ok || priority > best {
					head[d.Target] = d.ID
					headPriority[d.Target] = priority
				}
			}

			type result struct {
				d   core.Deployment
				ok  bool
				err error
			}
			results := make(chan result, tt.workers)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for w := range tt.workers {
				wg.Go(func() {
					<-start
					d, _, ok, err := st.Claim(t.Context(), fmt.Sprintf("worker-%d", w), testLease)
					results <- result{d: d, ok: ok, err: err}
				})
			}
			close(start)
			wg.Wait()
			close(results)

			claimed := map[core.DeploymentID]bool{}
			perTarget := map[core.Target]int{}
			for r := range results {
				if r.err != nil {
					t.Errorf("Claim: %v", r.err)
					continue
				}
				if !r.ok {
					continue
				}
				if claimed[r.d.ID] {
					t.Errorf("deployment %d claimed twice", r.d.ID)
				}
				claimed[r.d.ID] = true
				perTarget[r.d.Target]++
				if head[r.d.Target] != r.d.ID {
					t.Errorf("claimed deployment %d for %s, head of line is %d", r.d.ID, r.d.Target, head[r.d.Target])
				}
			}
			if len(claimed) != tt.apps {
				t.Errorf("%d claims succeeded, want %d", len(claimed), tt.apps)
			}
			for target, n := range perTarget {
				if n != 1 {
					t.Errorf("%s claimed %d times", target, n)
				}
			}
			live := queryInt(t, st, `SELECT count(*) FROM (
				SELECT app_id FROM queue_entries WHERE lease_expires_at > now() GROUP BY app_id HAVING count(*) > 1
			) contended`)
			if live != 0 {
				t.Errorf("%d apps hold more than one live lease", live)
			}
		})
	}
}

func TestClaimConcurrentWithLateHighPriorityEntries(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	const apps = 4
	for i := range apps {
		mustCreate(t, st, newDeployment(fmt.Sprintf("app-%d", i)), 0)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range apps {
		wg.Go(func() {
			<-start
			if _, err := st.CreateDeployment(t.Context(), newDeployment(fmt.Sprintf("app-%d", i)), 100); err != nil {
				t.Errorf("CreateDeployment: %v", err)
			}
		})
	}
	for w := range 4 * apps {
		wg.Go(func() {
			<-start
			if _, _, _, err := st.Claim(t.Context(), fmt.Sprintf("worker-%d", w), testLease); err != nil {
				t.Errorf("Claim: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()

	live := queryInt(t, st, `SELECT count(*) FROM (
		SELECT app_id FROM queue_entries WHERE lease_expires_at > now() GROUP BY app_id HAVING count(*) > 1
	) contended`)
	if live != 0 {
		t.Errorf("%d apps hold more than one live lease", live)
	}
}

func TestClaimReportsThePreviousHolder(t *testing.T) {
	t.Parallel()

	claim := func(t *testing.T, st *store.Store, worker string, want core.DeploymentID) store.Claim {
		t.Helper()
		d, c, ok, err := st.Claim(t.Context(), worker, testLease)
		if err != nil || !ok || d.ID != want {
			t.Fatalf("Claim(%s) = %d, %v, %v; want deployment %d", worker, d.ID, ok, err, want)
		}
		return c
	}
	release := func(t *testing.T, st *store.Store, id core.DeploymentID, worker string) {
		t.Helper()
		if err := st.ReleaseQueueEntry(t.Context(), id, worker, 0); err != nil {
			t.Fatalf("ReleaseQueueEntry: %v", err)
		}
	}
	tests := []struct {
		name        string
		run         func(t *testing.T, st *store.Store, id core.DeploymentID) store.Claim
		want        string
		wantExpired bool
	}{
		{
			name: "never claimed",
			run: func(t *testing.T, st *store.Store, id core.DeploymentID) store.Claim {
				t.Helper()
				return claim(t, st, "w1", id)
			},
			want: "",
		},
		{
			name: "released by another worker",
			run: func(t *testing.T, st *store.Store, id core.DeploymentID) store.Claim {
				t.Helper()
				claim(t, st, "w1", id)
				release(t, st, id, "w1")
				return claim(t, st, "w2", id)
			},
			want: "w1",
		},
		{
			name: "lease expired after an earlier release",
			run: func(t *testing.T, st *store.Store, id core.DeploymentID) store.Claim {
				t.Helper()
				claim(t, st, "w1", id)
				release(t, st, id, "w1")
				claim(t, st, "w2", id)
				mustExec(t, st, expireLease, id)
				return claim(t, st, "w3", id)
			},
			want:        "w2",
			wantExpired: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			d := mustCreate(t, st, newDeployment("web"), 0)
			got := tt.run(t, st, d.ID)
			if got.PreviousHolder != tt.want {
				t.Errorf("PreviousHolder = %q, want %q", got.PreviousHolder, tt.want)
			}
			if expired := got.ExpiredLease != nil; expired != tt.wantExpired {
				t.Errorf("ExpiredLease = %v, want one: %t", got.ExpiredLease, tt.wantExpired)
			}
			if got.ExpiredLease != nil && got.ExpiredLease.After(dbNow(t, st)) {
				t.Errorf("ExpiredLease = %v, want a time in the past", got.ExpiredLease)
			}
		})
	}
}

func TestClaimBatchReportsThePreviousHolderOfTheWinner(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	mustCreate(t, st, newDeployment("web"), 0)
	newer := newDeployment("web")
	newer.Commit.SHA = "1123456789abcdef0123456789abcdef01234567"
	winner := mustCreate(t, st, newer, 0)
	mustExec(t, st, "UPDATE queue_entries SET last_lease_owner = 'w0' WHERE deployment_id = $1", winner.ID)
	got, ok, err := st.ClaimBatch(t.Context(), "w1", testLease, func(core.Target) int { return 2 }, store.Holds{})
	if err != nil || !ok || got.Deployment.ID != winner.ID {
		t.Fatalf("ClaimBatch = %d, %v, %v; want deployment %d", got.Deployment.ID, ok, err, winner.ID)
	}
	if got.Claim.PreviousHolder != "w0" || got.Claim.ExpiredLease != nil {
		t.Errorf("PreviousHolder = %q, ExpiredLease = %v; want w0, which released it", got.Claim.PreviousHolder, got.Claim.ExpiredLease)
	}
}

func TestClaimBatchReportsTheExpiredLeaseOfTheWinner(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	mustCreate(t, st, newDeployment("web"), 0)
	newer := newDeployment("web")
	newer.Commit.SHA = "1123456789abcdef0123456789abcdef01234567"
	winner := mustCreate(t, st, newer, 0)
	mustExec(t, st, "UPDATE queue_entries SET lease_owner = 'w0', lease_expires_at = now() - interval '1 minute' WHERE deployment_id = $1", winner.ID)
	got, ok, err := st.ClaimBatch(t.Context(), "w1", testLease, func(core.Target) int { return 2 }, store.Holds{})
	if err != nil || !ok || got.Deployment.ID != winner.ID {
		t.Fatalf("ClaimBatch = %d, %v, %v; want deployment %d", got.Deployment.ID, ok, err, winner.ID)
	}
	if got.Claim.PreviousHolder != "w0" || got.Claim.ExpiredLease == nil {
		t.Errorf("PreviousHolder = %q, ExpiredLease = %v; want w0 with its expired lease", got.Claim.PreviousHolder, got.Claim.ExpiredLease)
	}
}
