package gates_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/gates"
)

type runnerCall struct {
	op  string
	run gates.BackupRun
}

type fakeRunner struct {
	mu          sync.Mutex
	calls       []runnerCall
	status      gates.BackupRunStatus
	err         error
	prunes      []gates.BackupPrune
	pruneResult gates.BackupPruneResult
	pruneErr    error
}

func (r *fakeRunner) PruneBackups(ctx context.Context, prune gates.BackupPrune) (gates.BackupPruneResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := ctx.Deadline(); !ok {
		return gates.BackupPruneResult{}, errors.New("prune without a deadline")
	}
	r.prunes = append(r.prunes, prune)
	return r.pruneResult, r.pruneErr
}

func (r *fakeRunner) pruned() []gates.BackupPrune {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]gates.BackupPrune(nil), r.prunes...)
}

func (r *fakeRunner) StartBackup(_ context.Context, run gates.BackupRun) (gates.BackupRunStatus, error) {
	return r.record("start", run)
}

func (r *fakeRunner) BackupRunStatus(_ context.Context, run gates.BackupRun) (gates.BackupRunStatus, error) {
	return r.record("status", run)
}

func (r *fakeRunner) record(op string, run gates.BackupRun) (gates.BackupRunStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, runnerCall{op: op, run: run})
	return r.status, r.err
}

func (r *fakeRunner) set(status gates.BackupRunStatus, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status, r.err = status, err
}

func (r *fakeRunner) received() []runnerCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runnerCall(nil), r.calls...)
}

func runBackupGate(t *testing.T, runner *fakeRunner, mutate ...func(*config.Gate)) gates.Gate {
	t.Helper()
	return loggedRunBackupGate(t, runner, nil, mutate...)
}

func loggedRunBackupGate(t *testing.T, runner *fakeRunner, logger *slog.Logger, mutate ...func(*config.Gate)) gates.Gate {
	t.Helper()
	f := newBackupFixture(t)
	f.deps.Runner = runner
	f.deps.Logger = logger
	var mu sync.Mutex
	ids := 0
	f.deps.NewRunID = func() string {
		mu.Lock()
		defer mu.Unlock()
		ids++
		return fmt.Sprintf("r%d", ids)
	}
	cronJob := func(g *config.Gate) { g.Webhook, g.CronJob = nil, "db/nightly" }
	return f.plan(t, backupConfig(append([]func(*config.Gate){cronJob}, mutate...)...)).Gate
}

func running() gates.BackupRunStatus {
	return gates.BackupRunStatus{State: gates.BackupRunning, Detail: "1 active, 0 failed"}
}

func TestRunBackupGateStartsThenWaits(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{status: running()}
	g := runBackupGate(t, runner)
	d := migrationDeployment(core.KindDeploy)

	first := evaluateGate(t, g, d, nil)
	if first.Status != core.GatePending || first.Message != "Job db/doorstep-7-backup-r1 from CronJob db/nightly running: 1 active, 0 failed" {
		t.Errorf("first = %s %q", first.Status, first.Message)
	}
	runner.set(gates.BackupRunStatus{State: gates.BackupSucceeded}, nil)
	second := evaluateGate(t, g, d, resultOf(first))
	if second.Status != core.GatePassed || second.Message != "Job db/doorstep-7-backup-r1 from CronJob db/nightly succeeded" {
		t.Errorf("second = %s %q", second.Status, second.Message)
	}

	calls := runner.received()
	if len(calls) != 2 || calls[0].op != "start" || calls[1].op != "status" {
		t.Fatalf("calls = %+v, want start then status", calls)
	}
	want := gates.BackupRun{
		Source: config.BackupSource{Kind: config.BackupCronJob, Namespace: "db", Name: "nightly"},
		Name:   "doorstep-7-backup-r1",
		Labels: map[string]string{"app.kubernetes.io/managed-by": "doorstep", "doorstep/app": "web", "doorstep/deployment": "7", "doorstep/gate": "backup", "doorstep/run": "r1"},
	}
	for _, c := range calls {
		if !reflect.DeepEqual(c.run, want) {
			t.Errorf("run = %+v, want %+v", c.run, want)
		}
	}
	ev := evidenceMap(t, second)
	if ev["source"] != "cronjob db/nightly" || ev["run"] != "doorstep-7-backup-r1" || ev["run_id"] != "r1" || ev["created"] != true || ev["state"] != "succeeded" || ev["requested_at"] != "2026-11-23T12:00:00Z" {
		t.Errorf("evidence = %s", second.Evidence)
	}
}

func TestRunBackupGateVerdicts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cnpg    bool
		status  gates.BackupRunStatus
		err     error
		want    core.GateStatus
		wantMsg string
	}{
		{name: "succeeded", status: gates.BackupRunStatus{State: gates.BackupSucceeded}, want: core.GatePassed, wantMsg: "Job db/doorstep-7-backup-r1 from CronJob db/nightly succeeded"},
		{name: "failed", status: gates.BackupRunStatus{State: gates.BackupFailed, Detail: "BackoffLimitExceeded"}, want: core.GateFailed, wantMsg: "Job db/doorstep-7-backup-r1 from CronJob db/nightly failed: BackoffLimitExceeded"},
		{name: "cnpg running", cnpg: true, status: gates.BackupRunStatus{State: gates.BackupRunning, Detail: "started"}, want: core.GatePending, wantMsg: "Backup db/doorstep-7-backup-r1 of cluster db/pg running: started"},
		{name: "source missing", err: fmt.Errorf("%w: CronJob db/nightly", gates.ErrBackupSourceNotFound), want: core.GateFailed, wantMsg: "CronJob db/nightly"},
		{name: "cluster without backups", cnpg: true, err: fmt.Errorf("%w: cluster db/pg", gates.ErrBackupNotConfigured), want: core.GateFailed, wantMsg: "cluster db/pg"},
		{name: "rejected by the API", err: fmt.Errorf("%w: 422 Invalid", gates.ErrBackupRejected), want: core.GateFailed, wantMsg: "422 Invalid"},
		{name: "name used by another run", err: fmt.Errorf("%w: label doorstep/run", gates.ErrBackupRunForeign), want: core.GateFailed, wantMsg: "already used by another run"},
		{name: "api error retries", err: errors.New("kube api: 403 Forbidden: cannot create jobs"), want: core.GatePending, wantMsg: "kube api: 403 Forbidden: cannot create jobs; retrying"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &fakeRunner{status: tt.status, err: tt.err}
			var mutate []func(*config.Gate)
			if tt.cnpg {
				mutate = append(mutate, func(g *config.Gate) { g.CronJob, g.CNPG = "", "db/pg" })
			}
			ev := evaluateGate(t, runBackupGate(t, runner, mutate...), migrationDeployment(core.KindDeploy), nil)
			if ev.Status != tt.want || !strings.Contains(ev.Message, tt.wantMsg) {
				t.Errorf("evaluation = %s %q, want %s %q", ev.Status, ev.Message, tt.want, tt.wantMsg)
			}
		})
	}
}

func TestRunBackupGateRetriesCreateWithTheSameName(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{err: errors.New("connection refused")}
	g := runBackupGate(t, runner)
	d := migrationDeployment(core.KindDeploy)
	first := evaluateGate(t, g, d, nil)
	if evidenceMap(t, first)["created"] != false {
		t.Errorf("evidence = %s, want not created", first.Evidence)
	}
	runner.set(running(), nil)
	evaluateGate(t, g, d, resultOf(first))
	calls := runner.received()
	if len(calls) != 2 || calls[1].op != "start" || calls[0].run.Name != calls[1].run.Name {
		t.Errorf("calls = %+v, want a second start with the same name", calls)
	}
}

func TestRunBackupGateFailsWhenRunDisappears(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{status: running()}
	g := runBackupGate(t, runner)
	d := migrationDeployment(core.KindDeploy)
	first := evaluateGate(t, g, d, nil)
	runner.set(gates.BackupRunStatus{}, fmt.Errorf("%w: Job db/doorstep-7-backup-r1", gates.ErrBackupRunNotFound))
	second := evaluateGate(t, g, d, resultOf(first))
	if second.Status != core.GateFailed || !strings.Contains(second.Message, "was deleted before doorstep saw it finish") {
		t.Errorf("second = %s %q", second.Status, second.Message)
	}
}

func TestRunBackupGateStartsOverAfterTerminalResult(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{status: gates.BackupRunStatus{State: gates.BackupFailed}}
	g := runBackupGate(t, runner)
	d := migrationDeployment(core.KindDeploy)
	first := evaluateGate(t, g, d, nil)
	runner.set(running(), nil)
	second := evaluateGate(t, g, d, resultOf(first))
	timedOut := resultOf(second)
	timedOut.Status = core.GateFailed
	evaluateGate(t, g, d, timedOut)

	var names []string
	for _, c := range runner.received() {
		if c.op != "start" {
			t.Errorf("call %+v, want every run started fresh", c)
		}
		names = append(names, c.run.Name)
	}
	if want := "doorstep-7-backup-r1 doorstep-7-backup-r2 doorstep-7-backup-r3"; strings.Join(names, " ") != want {
		t.Errorf("runs = %v, want %s", names, want)
	}
}

func TestRunBackupGateDoesNotResumeAFinishedRun(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{status: gates.BackupRunStatus{State: gates.BackupSucceeded}}
	g := runBackupGate(t, runner)
	d := migrationDeployment(core.KindDeploy)
	finished := resultOf(evaluateGate(t, g, d, nil))
	finished.Status = core.GatePending
	runner.set(running(), nil)
	evaluateGate(t, g, d, finished)
	calls := runner.received()
	if len(calls) != 2 || calls[1].op != "start" || calls[1].run.Name == calls[0].run.Name {
		t.Errorf("calls = %+v, want a fresh run instead of the finished one", calls)
	}
}

func TestRunBackupGateSkips(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{status: running()}
	ev := evaluateGate(t, runBackupGate(t, runner), deployment(core.KindDeploy), nil)
	if ev.Status != core.GateSkipped || len(runner.received()) != 0 {
		t.Errorf("evaluation = %s %q with %d calls, want a skip without a run", ev.Status, ev.Message, len(runner.received()))
	}
	rollback := evaluateGate(t, runBackupGate(t, runner), migrationDeployment(core.KindRollback), nil)
	if rollback.Status != core.GateSkipped || rollback.Message != "skipped for rollback" {
		t.Errorf("rollback = %s %q", rollback.Status, rollback.Message)
	}
}

func TestRunBackupGateShortensLongNames(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{status: running()}
	name := strings.Repeat("g", 63)
	d := migrationDeployment(core.KindDeploy)
	d.ID = 1234567
	evaluateGate(t, runBackupGate(t, runner, func(g *config.Gate) { g.Name = name }), d, nil)
	run := runner.received()[0].run
	if len(run.Name) > 63 || !strings.HasPrefix(run.Name, "doorstep-1234567-") || !strings.HasSuffix(run.Name, "-r1") {
		t.Errorf("run name = %q", run.Name)
	}
	if run.Labels["doorstep/gate"] != name {
		t.Errorf("gate label = %q", run.Labels["doorstep/gate"])
	}
}

func TestRunBackupGateCancelledContext(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{status: running()}
	g := runBackupGate(t, runner)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.Evaluate(ctx, gates.Request{Deployment: migrationDeployment(core.KindDeploy), Phase: core.GatePhaseBefore}); !errors.Is(err, context.Canceled) {
		t.Errorf("Evaluate = %v, want context.Canceled", err)
	}
}

func cnpgSource(g *config.Gate) { g.CronJob, g.CNPG = "", "db/pg" }

func succeeded() gates.BackupRunStatus {
	return gates.BackupRunStatus{State: gates.BackupSucceeded}
}

func TestRunBackupGatePrunesOlderBackupsAfterSuccess(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{status: succeeded(), pruneResult: gates.BackupPruneResult{Deleted: []string{"doorstep-3-backup-a", "doorstep-2-backup-b"}}}
	ev := evaluateGate(t, runBackupGate(t, runner, cnpgSource, func(g *config.Gate) { g.Keep = new(2) }), migrationDeployment(core.KindDeploy), nil)
	if ev.Status != core.GatePassed || ev.Message != "Backup db/doorstep-7-backup-r1 of cluster db/pg succeeded; deleted 2 older Backups" {
		t.Errorf("evaluation = %s %q", ev.Status, ev.Message)
	}
	want := []gates.BackupPrune{{
		Source:   config.BackupSource{Kind: config.BackupCNPG, Namespace: "db", Name: "pg"},
		Current:  "doorstep-7-backup-r1",
		Selector: map[string]string{"app.kubernetes.io/managed-by": "doorstep", "doorstep/app": "web"},
		Keep:     2,
	}}
	if got := runner.pruned(); !reflect.DeepEqual(got, want) {
		t.Errorf("prunes = %+v, want %+v", got, want)
	}
	pruned, _ := evidenceMap(t, ev)["pruned"].([]any)
	if len(pruned) != 2 || pruned[0] != "doorstep-3-backup-a" {
		t.Errorf("evidence = %s", ev.Evidence)
	}
}

func TestRunBackupGateKeepsThreeByDefault(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{status: succeeded()}
	ev := evaluateGate(t, runBackupGate(t, runner, cnpgSource), migrationDeployment(core.KindDeploy), nil)
	if ev.Status != core.GatePassed || ev.Message != "Backup db/doorstep-7-backup-r1 of cluster db/pg succeeded" {
		t.Errorf("evaluation = %s %q", ev.Status, ev.Message)
	}
	if got := runner.pruned(); len(got) != 1 || got[0].Keep != config.DefaultBackupKeep {
		t.Errorf("prunes = %+v, want one keeping %d", got, config.DefaultBackupKeep)
	}
}

func TestRunBackupGateDoesNotPrune(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status gates.BackupRunStatus
		mutate []func(*config.Gate)
	}{
		{name: "keep 0", status: succeeded(), mutate: []func(*config.Gate){cnpgSource, func(g *config.Gate) { g.Keep = new(0) }}},
		{name: "cronjob", status: succeeded()},
		{name: "still running", status: running(), mutate: []func(*config.Gate){cnpgSource}},
		{name: "failed", status: gates.BackupRunStatus{State: gates.BackupFailed}, mutate: []func(*config.Gate){cnpgSource}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner := &fakeRunner{status: tt.status}
			evaluateGate(t, runBackupGate(t, runner, tt.mutate...), migrationDeployment(core.KindDeploy), nil)
			if got := runner.pruned(); len(got) != 0 {
				t.Errorf("prunes = %+v, want none", got)
			}
		})
	}
}

func TestRunBackupGatePruneFailureIsNotFatal(t *testing.T) {
	t.Parallel()

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	runner := &fakeRunner{
		status:      succeeded(),
		pruneResult: gates.BackupPruneResult{Deleted: []string{"doorstep-2-backup-b"}},
		pruneErr:    errors.New("delete Backup db/doorstep-1-backup-a: kube api: 403 Forbidden"),
	}
	ev := evaluateGate(t, loggedRunBackupGate(t, runner, logger, cnpgSource), migrationDeployment(core.KindDeploy), nil)
	if ev.Status != core.GatePassed || ev.Message != "Backup db/doorstep-7-backup-r1 of cluster db/pg succeeded; deleted 1 older Backup" {
		t.Errorf("evaluation = %s %q", ev.Status, ev.Message)
	}
	if got := evidenceMap(t, ev)["prune_error"]; got != "delete Backup db/doorstep-1-backup-a: kube api: 403 Forbidden" {
		t.Errorf("prune_error = %v", got)
	}
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "pruning older backups failed") || !strings.Contains(out, "403 Forbidden") {
		t.Errorf("logs = %s", out)
	}
}
