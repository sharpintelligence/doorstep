package gates_test

import (
	"errors"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/gates"
	"github.com/sharpintelligence/doorstep/internal/metrics"
)

var stagingRun = core.StagingRun{App: "web", Deployment: 7, Nonce: "a1b2c3"}

func stagedWebApp() config.App {
	app := webApp()
	app.Staging = config.Staging{Enabled: true, Path: "apps/web-staging"}
	return app
}

func TestPlanBuildsStagingBindingsOnlyWhenStagingIsEnabled(t *testing.T) {
	t.Parallel()

	f := newBuiltinFakes()
	r := gates.NewRegistry()
	if err := gates.RegisterBuiltins(r, f.deps()); err != nil {
		t.Fatalf("RegisterBuiltins: %v", err)
	}
	app := stagedWebApp()
	app.Gates = config.Gates{
		Staging: []config.Gate{{Type: config.GateHealth, Name: config.StagingHealthGate}, {Type: config.GateSoak, Name: "staging-soak", Duration: config.Duration(time.Minute)}},
		After:   []config.Gate{{Type: config.GateHealth, Name: "health"}},
	}
	plan, err := r.Plan(app)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Staging) != 2 || plan.Phase(core.GatePhaseStaging)[0].Name != config.StagingHealthGate || plan.Staging[1].Phase != core.GatePhaseStaging {
		t.Fatalf("staging bindings = %+v", plan.Staging)
	}
	if plan.Staging[0].Timeout != 0 {
		t.Errorf("staging gate without a timeout bound to %s", plan.Staging[0].Timeout)
	}

	app.Staging.Enabled = false
	plan, err = r.Plan(app)
	if err != nil || plan.Staging != nil {
		t.Fatalf("Plan() without staging = %+v, %v", plan.Staging, err)
	}
}

func TestHealthAndSoakReadTheStagingApplication(t *testing.T) {
	t.Parallel()

	for _, g := range []config.Gate{
		{Type: config.GateHealth, Name: "staging-health"},
		{Type: config.GateSoak, Name: "staging-soak", Duration: config.Duration(time.Minute)},
	} {
		t.Run(string(g.Type), func(t *testing.T) {
			t.Parallel()
			f := newBuiltinFakes()
			f.apps.set(healthyApp, nil)
			gate := builtinGate(t, f.deps(), stagedWebApp(), g)

			ev, err := gate.Evaluate(t.Context(), gates.Request{Deployment: deployment(core.KindDeploy), Phase: core.GatePhaseStaging, Staging: &stagingRun})
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if f.apps.namespace != "argocd" || f.apps.name != "web-stage-7-a1b2c3" {
				t.Fatalf("read Application %s/%s, want argocd/web-stage-7-a1b2c3", f.apps.namespace, f.apps.name)
			}
			if got := evidenceMap(t, ev)["application"]; got != "argocd/web-stage-7-a1b2c3" {
				t.Errorf("evidence application = %v", got)
			}

			if _, err := gate.Evaluate(t.Context(), gates.Request{Deployment: deployment(core.KindDeploy), Phase: core.GatePhaseAfter}); err != nil {
				t.Fatalf("Evaluate(after): %v", err)
			}
			if f.apps.name != "web-prod" {
				t.Errorf("after phase read Application %s, want web-prod", f.apps.name)
			}
		})
	}
}

func TestJobGateReadsTheStagingNamespace(t *testing.T) {
	t.Parallel()

	jobs := &fakeJobs{}
	apps := &fakeApplications{}
	started := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	apps.set(gates.Application{SyncStatus: gates.SyncSynced, Health: gates.HealthHealthy, OperationPhase: gates.OperationSucceeded, OperationStartedAt: started}, nil)
	jobs.set(gates.Job{
		CreatedAt:   started.Add(time.Second),
		Annotations: map[string]string{"argocd.argoproj.io/hook": "PostSync"},
		Complete:    true,
	}, nil)
	r := gates.NewRegistry()
	if err := gates.RegisterJobGate(r, gates.JobGateDeps{Jobs: jobs, Applications: apps}); err != nil {
		t.Fatalf("RegisterJobGate: %v", err)
	}
	app := stagedWebApp()
	app.Gates = config.Gates{Staging: []config.Gate{
		{Type: config.GateJob, Name: "smoke", Job: &config.JobGate{Name: "smoke-test"}},
		{Type: config.GateJob, Name: "elsewhere", Job: &config.JobGate{Namespace: "tests", Name: "e2e"}},
	}}
	plan, err := r.Plan(app)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	req := gates.Request{Deployment: deployment(core.KindDeploy), Phase: core.GatePhaseStaging, Staging: &stagingRun}

	ev, err := plan.Staging[0].Gate.Evaluate(t.Context(), req)
	if err != nil || ev.Status != core.GatePassed {
		t.Fatalf("Evaluate = %+v, %v", ev, err)
	}
	if jobs.namespace != "web-stage-7-a1b2c3" || jobs.name != "smoke-test" || apps.name != "web-stage-7-a1b2c3" {
		t.Fatalf("read Job %s/%s through Application %s", jobs.namespace, jobs.name, apps.name)
	}
	evidence := evidenceMap(t, ev)
	if evidence["job"] != "web-stage-7-a1b2c3/smoke-test" || evidence["application"] != "argocd/web-stage-7-a1b2c3" {
		t.Errorf("evidence = %v", evidence)
	}

	if _, err := plan.Staging[1].Gate.Evaluate(t.Context(), req); err != nil {
		t.Fatalf("Evaluate(explicit namespace): %v", err)
	}
	if jobs.namespace != "tests" {
		t.Errorf("explicit job.namespace replaced by %s", jobs.namespace)
	}
}

func TestEvaluateStaging(t *testing.T) {
	t.Parallel()

	gate := verdicts(core.GatePassed)
	h := newHarness(t, gates.Plan{Staging: []gates.Binding{bind("staging-health", core.GatePhaseStaging, gate)}})
	d := deployment(core.KindDeploy)
	d.State = core.StateStaging

	outcome, err := h.eval.EvaluateStaging(t.Context(), d, stagingRun, "")
	if err != nil || outcome.Status != core.GatePassed || outcome.Phase != core.GatePhaseStaging {
		t.Fatalf("EvaluateStaging() = %+v, %v", outcome, err)
	}
	if req := gate.lastRequest(); req.Staging == nil || *req.Staging != stagingRun || req.Phase != core.GatePhaseStaging {
		t.Fatalf("gate request = %+v", req)
	}
	if stored, ok := h.store.get(d.ID, "staging-health"); !ok || stored.Phase != core.GatePhaseStaging {
		t.Fatalf("stored = %+v, %v", stored, ok)
	}

	if _, err := h.eval.Evaluate(t.Context(), d, core.GatePhaseStaging, ""); !errors.Is(err, gates.ErrInvalidPhase) {
		t.Errorf("Evaluate(staging) without a run error = %v", err)
	}
	if _, err := h.eval.EvaluateStaging(t.Context(), d, core.StagingRun{App: "web"}, ""); !errors.Is(err, core.ErrInvalidStagingRun) {
		t.Errorf("EvaluateStaging(invalid run) error = %v", err)
	}
}

func TestRecordedAnnouncesAResultRecordedElsewhere(t *testing.T) {
	t.Parallel()

	h := newHarness(t, gates.Plan{})
	finished := h.clock.Now()
	r := core.GateResult{DeploymentID: 7, Name: config.StagingLockGate, Type: string(config.GateLock), Phase: core.GatePhaseStaging, Status: core.GatePassed, StartedAt: finished.Add(-time.Minute), FinishedAt: &finished}

	h.eval.Recorded(t.Context(), deployment(core.KindDeploy), metrics.GateKindLock, r)
	if got := h.observer.statuses(); len(got) != 1 || got[0] != "staging-lock=passed" {
		t.Fatalf("observer saw %v", got)
	}
	if got := h.metrics.all(); len(got) != 1 || got[0].gate != metrics.GateKindLock || got[0].result != metrics.GateResultPassed {
		t.Fatalf("metrics = %+v", got)
	}
}

func TestLockVerdict(t *testing.T) {
	t.Parallel()

	ev, err := gates.LockVerdict(nil)
	if err != nil || ev.Status != core.GatePassed || ev.Message != "no freeze" {
		t.Fatalf("LockVerdict(nil) = %+v, %v", ev, err)
	}
	ev, err = gates.LockVerdict([]core.Lock{{Owner: "alice", Reason: "launch", Global: true, CreatedAt: time.Now()}})
	if err != nil || ev.Status != core.GatePending || ev.Message != "globally frozen by alice: launch" {
		t.Fatalf("LockVerdict(freeze) = %+v, %v", ev, err)
	}
}
