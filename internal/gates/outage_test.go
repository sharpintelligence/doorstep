package gates_test

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/gates"
)

const outageGateConfig = `
apps:
  - name: web
    source: {repo: acme/web}
    image: {repository: ghcr.io/acme/web}
    gitops: {repo: acme/platform, path: apps/web}
    argocd: {application: web-prod}
    gates:
      after:
        - type: health
        - type: soak
          duration: 5m
        - type: job
          name: smoke
          job: {namespace: web-prod, name: smoke-test}
`

type outageHarness struct {
	*harness
	fakes *builtinFakes
	jobs  *fakeJobs
}

func newOutageHarness(t *testing.T) *outageHarness {
	t.Helper()
	f := newBuiltinFakes()
	jobs := &fakeJobs{}
	catalog := loadCatalog(t, outageGateConfig)
	if err := catalog.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	r := gates.NewRegistry()
	if err := gates.RegisterBuiltins(r, f.deps()); err != nil {
		t.Fatalf("RegisterBuiltins: %v", err)
	}
	if err := gates.RegisterJobGate(r, gates.JobGateDeps{Jobs: jobs, Applications: f.apps, Now: f.clock.Now}); err != nil {
		t.Fatalf("RegisterJobGate: %v", err)
	}
	plans, err := r.Plans(catalog)
	if err != nil {
		t.Fatalf("Plans: %v", err)
	}
	return &outageHarness{harness: newHarness(t, plans["web"]), fakes: f, jobs: jobs}
}

func (h *outageHarness) advance(d time.Duration) {
	h.clock.Advance(d)
	h.fakes.clock.Advance(d)
}

func (h *outageHarness) evaluate(t *testing.T, app gates.Application) core.GateOutcome {
	t.Helper()
	h.fakes.apps.set(app, nil)
	return mustEvaluate(t, h.harness, deployment(core.KindDeploy), core.GatePhaseAfter)
}

func TestAfterGatesWaitOutAnUnreachableRepository(t *testing.T) {
	t.Parallel()

	h := newOutageHarness(t)
	syncStart := h.clock.Now().Add(-time.Minute)
	h.jobs.set(gates.Job{CreatedAt: syncStart.Add(time.Second), Annotations: postSync, Active: 1}, nil)
	synced := healthyApp
	synced.OperationStartedAt = syncStart

	if out := h.evaluate(t, synced); strings.Join(outcomeStatuses(out), " ") != "health=passed soak=pending smoke=pending" {
		t.Fatalf("before the outage = %v", outcomeStatuses(out))
	}
	h.advance(4 * time.Minute)
	down := unreachable(synced)
	down.SyncStatus = gates.SyncUnknown
	for range 12 {
		out := h.evaluate(t, down)
		if got := strings.Join(outcomeStatuses(out), " "); got != "health=passed soak=pending smoke=pending" {
			t.Fatalf("%s into the outage = %s, want the soak and the job pending", h.clock.Now().Sub(syncStart), got)
		}
		for _, r := range out.Results[1:] {
			if !strings.Contains(r.Message, "cannot be judged yet") {
				t.Errorf("gate %s message = %q, want it waiting on the repository", r.Name, r.Message)
			}
		}
		h.advance(5 * time.Minute)
	}

	h.jobs.set(gates.Job{CreatedAt: syncStart.Add(time.Second), Annotations: postSync, Complete: true}, nil)
	out := h.evaluate(t, synced)
	if got := strings.Join(outcomeStatuses(out), " "); got != "health=passed soak=pending smoke=passed" {
		t.Fatalf("after the outage = %s, want the soak restarted and the job passed", got)
	}
	if !strings.Contains(out.Results[1].Message, "soaking until") {
		t.Errorf("soak message = %q, want a restarted soak", out.Results[1].Message)
	}
	h.advance(5*time.Minute - time.Second)
	if out = h.evaluate(t, synced); out.Status != core.GatePending {
		t.Fatalf("before the restarted soak ends = %s, want pending", out.Status)
	}
	h.advance(time.Second)
	if out = h.evaluate(t, synced); out.Status != core.GatePassed {
		t.Fatalf("after the restarted soak = %s %v, want passed", out.Status, outcomeStatuses(out))
	}
}

func TestGateTimeoutCountsFromTheLastOutage(t *testing.T) {
	t.Parallel()

	h := newOutageHarness(t)
	h.jobs.set(gates.Job{}, gates.ErrJobNotFound)
	down := unreachable(progressingApp)
	for range 4 {
		if out := h.evaluate(t, down); out.Results[0].Status != core.GatePending {
			t.Fatalf("health during the outage = %s %q, want pending", out.Results[0].Status, out.Results[0].Message)
		}
		h.advance(5 * time.Minute)
	}

	h.advance(4 * time.Minute)
	if out := h.evaluate(t, progressingApp); out.Results[0].Status != core.GatePending {
		t.Fatalf("health 9m after the outage = %s %q, want pending", out.Results[0].Status, out.Results[0].Message)
	}
	h.advance(time.Minute)
	out := h.evaluate(t, progressingApp)
	health, job := out.Results[0], out.Results[2]
	if health.Status != core.GateFailed || health.Message != "timed out 10m0s after Argo CD last could not reach the repository" {
		t.Errorf("health 10m after the outage = %s %q, want timed out", health.Status, health.Message)
	}
	if job.Status != core.GateFailed || job.Message != "timed out 10m0s after Argo CD last could not reach the repository" {
		t.Errorf("job 10m after the outage = %s %q, want timed out", job.Status, job.Message)
	}
}

func TestEvaluationErrorAfterAnOutageKeepsTheRestartedTimeout(t *testing.T) {
	t.Parallel()

	h := newOutageHarness(t)
	h.jobs.set(gates.Job{}, gates.ErrJobNotFound)
	h.evaluate(t, progressingApp)
	for range 3 {
		h.advance(5 * time.Minute)
		h.evaluate(t, unreachable(progressingApp))
	}
	h.advance(time.Minute)
	h.fakes.apps.set(gates.Application{}, errors.New("kube api: connection reset"))
	out := mustEvaluate(t, h.harness, deployment(core.KindDeploy), core.GatePhaseAfter)
	if out.Results[0].Status != core.GatePending || !strings.Contains(out.Results[0].Message, "evaluation error") {
		t.Fatalf("health on a read error after the outage = %s %q, want pending", out.Results[0].Status, out.Results[0].Message)
	}
}

func TestOutageWaitIsLoggedOnceEachWay(t *testing.T) {
	t.Parallel()

	h := newOutageHarness(t)
	h.jobs.set(gates.Job{}, gates.ErrJobNotFound)
	h.evaluate(t, progressingApp)
	for range 3 {
		h.advance(time.Minute)
		h.evaluate(t, unreachable(progressingApp))
	}
	h.advance(time.Minute)
	h.evaluate(t, progressingApp)

	waiting := h.logs.Find("gate waiting while Argo CD cannot reach the repository")
	if len(waiting) != 3 {
		t.Fatalf("waiting logged %d times, want once per gate: %+v", len(waiting), waiting)
	}
	for _, r := range waiting {
		if r.Level != slog.LevelWarn || !strings.Contains(r.Attrs["message"], "i/o timeout") {
			t.Errorf("waiting record = %+v, want a warning with the outage", r)
		}
	}
	resumed := h.logs.Find("gate resumed after Argo CD could reach the repository again")
	if len(resumed) != 3 {
		t.Fatalf("resumed logged %d times, want once per gate: %+v", len(resumed), resumed)
	}
	for _, r := range resumed {
		if r.Level != slog.LevelInfo || r.Attrs["status"] != "pending" {
			t.Errorf("resumed record = %+v, want info with the gate's status", r)
		}
	}
}
