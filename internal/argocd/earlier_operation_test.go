package argocd

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd/argocdtest"
	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	branch = "deploy/blog"
)

var (
	opStarted  = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	opFinished = opStarted.Add(time.Minute)
)

func movedOn(operation, revision string, mutate func(*argocdtest.Application)) argocdtest.Application {
	return with(synced(revision), func(a *argocdtest.Application) {
		a.ReconciledAt = opFinished.Add(time.Minute)
		a.Operation = &argocdtest.Operation{Phase: core.OperationSucceeded, Revision: operation, StartedAt: opStarted, FinishedAt: opFinished}
		if mutate != nil {
			mutate(a)
		}
	})
}

func movedSources(operation, revisions []string, specs ...argocdtest.Source) argocdtest.Application {
	return movedOn("", "", func(a *argocdtest.Application) {
		a.SourceSpecs, a.Revisions, a.Operation.Revisions = specs, revisions, operation
	})
}

func pairs(revisions ...string) map[[2]string]bool {
	out := map[[2]string]bool{}
	for i := 0; i+1 < len(revisions); i += 2 {
		out[[2]string{revisions[i], revisions[i+1]}] = true
	}
	return out
}

func TestInspectDeployedFindsTheSyncOfThePin(t *testing.T) {
	t.Parallel()

	gitops := argocdtest.Source{RepoURL: repoURL, TargetRevision: "main"}
	chart := argocdtest.Source{RepoURL: chartURL, Chart: "blog", TargetRevision: "0.4.*"}
	deployed := argocdtest.Source{RepoURL: repoURL, TargetRevision: branch}
	other := argocdtest.Source{RepoURL: repoURL, TargetRevision: "stable"}
	tests := []struct {
		name         string
		app          argocdtest.Application
		deployBranch string
		unchanged    map[[2]string]bool
		wantPhase    string
		wantBehind   bool
	}{
		{name: "current operation", app: movedOn(pinSHA, pinSHA, nil), wantPhase: core.OperationSucceeded},
		{name: "the branch moved after the sync", app: movedOn(pinSHA, laterSHA, nil), unchanged: pairs(pinSHA, laterSHA), wantPhase: core.OperationSucceeded, wantBehind: true},
		{
			name:      "the branch moved after a failed sync",
			app:       movedOn(pinSHA, laterSHA, func(a *argocdtest.Application) { a.Operation.Phase = core.OperationFailed }),
			unchanged: pairs(pinSHA, laterSHA), wantPhase: core.OperationFailed, wantBehind: true,
		},
		{
			name: "unrelated commits before and after the sync",
			app:  movedOn(otherSHA, laterSHA, nil), unchanged: pairs(pinSHA, otherSHA, otherSHA, laterSHA),
			wantPhase: core.OperationSucceeded, wantBehind: true,
		},
		{name: "a sync older than the pin", app: movedOn(otherSHA, laterSHA, nil), unchanged: pairs(pinSHA, laterSHA, otherSHA, laterSHA, otherSHA, pinSHA)},
		{name: "a sync older than the pin with the pin synced", app: movedOn(otherSHA, pinSHA, nil), unchanged: pairs(otherSHA, pinSHA)},
		{name: "a sync of a newer or reverted pin", app: movedOn(otherSHA, laterSHA, nil), unchanged: pairs(pinSHA, laterSHA, otherSHA, laterSHA)},
		{name: "a sync of a commit the branch does not hold", app: movedOn(otherSHA, laterSHA, nil), unchanged: pairs(pinSHA, otherSHA, pinSHA, laterSHA)},
		{name: "the pin changed after the sync", app: movedOn(pinSHA, laterSHA, nil)},
		{
			name:      "out of sync",
			app:       movedOn(pinSHA, laterSHA, func(a *argocdtest.Application) { a.Sync = "OutOfSync" }),
			unchanged: pairs(pinSHA, laterSHA),
		},
		{
			name:      "an errored sync",
			app:       movedOn(pinSHA, laterSHA, func(a *argocdtest.Application) { a.Operation.Phase = core.OperationError }),
			unchanged: pairs(pinSHA, laterSHA),
		},
		{
			name:      "no finish time",
			app:       movedOn(pinSHA, laterSHA, func(a *argocdtest.Application) { a.Operation.FinishedAt = time.Time{} }),
			unchanged: pairs(pinSHA, laterSHA),
		},
		{
			name:      "a newer sync is running",
			app:       movedOn(otherSHA, laterSHA, func(a *argocdtest.Application) { a.Operation.Phase = core.OperationRunning }),
			unchanged: pairs(pinSHA, laterSHA), wantPhase: core.OperationRunning,
		},
		{
			name:      "a self-heal at the later revision",
			app:       movedOn(laterSHA, laterSHA, nil),
			unchanged: pairs(pinSHA, laterSHA), wantPhase: core.OperationSucceeded,
		},
		{
			name:      "no operation",
			app:       movedOn(pinSHA, laterSHA, func(a *argocdtest.Application) { a.Operation = nil }),
			unchanged: pairs(pinSHA, laterSHA),
		},
		{
			name: "only the other source moved", app: movedSources([]string{"0.4.2", pinSHA}, []string{"0.4.3", pinSHA}, chart, gitops),
			wantPhase: core.OperationSucceeded, wantBehind: true,
		},
		{
			name: "only the GitOps source moved", app: movedSources([]string{"0.4.2", pinSHA}, []string{"0.4.2", laterSHA}, chart, gitops),
			unchanged: pairs(pinSHA, laterSHA), wantPhase: core.OperationSucceeded, wantBehind: true,
		},
		{
			name: "the GitOps source of the sync predates the pin", app: movedSources([]string{"0.4.2", otherSHA}, []string{"0.4.3", pinSHA}, chart, gitops),
			unchanged: pairs(otherSHA, pinSHA),
		},
		{
			name: "a source was added after the sync", app: movedSources([]string{pinSHA}, []string{"0.4.2", pinSHA}, chart, gitops),
		},
		{
			name: "no source is the GitOps repository", app: movedSources([]string{pinSHA, "0.4.2"}, []string{pinSHA, "0.4.3"}, argocdtest.Source{RepoURL: "https://github.com/acme/other"}, chart),
		},
		{
			name: "a second GitOps source moved to the pin after the sync", app: movedSources([]string{pinSHA, otherSHA}, []string{pinSHA, pinSHA}, gitops, gitops),
		},
		{
			name: "a second GitOps source stays on an older commit", app: movedSources([]string{pinSHA, otherSHA, "0.4.2"}, []string{pinSHA, otherSHA, "0.4.3"}, gitops, other, chart),
			wantPhase: core.OperationSucceeded, wantBehind: true,
		},
		{
			name: "a promoted app's other source moved", deployBranch: branch,
			app:       movedSources([]string{"0.4.2", pinSHA}, []string{"0.4.3", pinSHA}, chart, deployed),
			wantPhase: core.OperationSucceeded, wantBehind: true,
		},
		{
			name: "a promoted app's branch moved", deployBranch: branch,
			app:       movedSources([]string{"0.4.2", pinSHA}, []string{"0.4.2", laterSHA}, chart, deployed),
			unchanged: pairs(pinSHA, laterSHA),
		},
		{
			name: "a promoted app's single source moved", deployBranch: branch,
			app:       movedOn(pinSHA, laterSHA, func(a *argocdtest.Application) { a.TargetRevision = branch }),
			unchanged: pairs(pinSHA, laterSHA),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, func(o *Options) {
				app := o.Applications[blogTarget]
				app.DeployBranch = tt.deployBranch
				o.Applications[blogTarget] = app
			})
			f.ancestry.unchanged = tt.unchanged
			f.srv.Set(tt.app)
			got, err := f.watcher.InspectDeployed(t.Context(), blogTarget, pinSHA)
			if err != nil {
				t.Fatalf("InspectDeployed: %v", err)
			}
			if got.OperationPhase != tt.wantPhase || got.OperationBehind != tt.wantBehind || got.Failure != nil {
				t.Fatalf("InspectDeployed = %q behind %t, failure %+v; want %q behind %t", got.OperationPhase, got.OperationBehind, got.Failure, tt.wantPhase, tt.wantBehind)
			}
			if tt.wantBehind && (!got.OperationStartedAt.Equal(opStarted) || !got.OperationFinishedAt.Equal(opFinished)) {
				t.Errorf("operation ran %s to %s, want %s to %s", got.OperationStartedAt, got.OperationFinishedAt, opStarted, opFinished)
			}
		})
	}
}

func TestInspectDeployedWhenTheProofFails(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	f.srv.Set(movedOn(pinSHA, laterSHA, nil))
	f.ancestry.unchangedErr = errors.New("github api: 502 Bad Gateway")
	if _, err := f.watcher.InspectDeployed(t.Context(), blogTarget, pinSHA); err == nil || !strings.Contains(err.Error(), "502 Bad Gateway") {
		t.Errorf("InspectDeployed error = %v, want GitHub's", err)
	}
	f.ancestry.unchangedErr = &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")}
	got, err := f.watcher.InspectDeployed(t.Context(), blogTarget, pinSHA)
	if err != nil || got.OperationPhase != "" || got.Failure == nil || got.Failure.Reason != core.SyncReasonRepoUnreachable {
		t.Errorf("InspectDeployed = %+v, %v; want repository_unreachable and no operation", got, err)
	}
	if _, err := f.watcher.InspectDeployed(t.Context(), blogTarget, "main"); err == nil {
		t.Error("InspectDeployed accepted a branch name")
	}
	if _, err := f.watcher.InspectDeployed(t.Context(), core.AppTarget("nope"), pinSHA); !errors.Is(err, core.ErrSyncTargetNotFound) {
		t.Errorf("InspectDeployed of an unknown app = %v", err)
	}
	if _, err := f.watcher.InspectDeployed(t.Context(), shopTarget, pinSHA); !errors.Is(err, core.ErrSyncTargetNotFound) {
		t.Errorf("InspectDeployed of a missing Application = %v", err)
	}
}

func TestInspectDeployedWithoutAPinFileNeedsTheExactPin(t *testing.T) {
	t.Parallel()

	f := newFixture(t, func(o *Options) {
		app := o.Applications[blogTarget]
		app.PinFiles = nil
		o.Applications[blogTarget] = app
	})
	f.srv.Set(movedOn(pinSHA, laterSHA, nil))
	if got, err := f.watcher.InspectDeployed(t.Context(), blogTarget, pinSHA); err != nil || got.OperationPhase != "" {
		t.Errorf("InspectDeployed = %+v, %v; want no operation", got, err)
	}
}

func TestWaitSyncedKeepsAFailedSyncAfterTheBranchMoved(t *testing.T) {
	t.Parallel()

	failed := func(mutate func(*argocdtest.Application)) argocdtest.Application {
		return movedOn(pinSHA, laterSHA, func(a *argocdtest.Application) {
			a.Health = "Progressing"
			a.Operation.Phase, a.Operation.Message = core.OperationFailed, "one or more synchronization tasks completed unsuccessfully"
			a.Operation.Resources = []argocdtest.SyncResource{{Group: "batch", Kind: "Job", Namespace: "blog", Name: "smoke", Status: "Synced", HookPhase: "Failed"}}
			if mutate != nil {
				mutate(a)
			}
		})
	}
	tests := []struct {
		name      string
		app       argocdtest.Application
		unchanged map[[2]string]bool
		wantErr   error
		wantClass core.FailureClass
	}{
		{name: "still synced", app: failed(nil), unchanged: pairs(pinSHA, laterSHA), wantErr: core.ErrSyncFailed, wantClass: core.FailureVersion},
		{
			name:      "out of sync waits for the next sync",
			app:       failed(func(a *argocdtest.Application) { a.Sync = "OutOfSync" }),
			unchanged: pairs(pinSHA, laterSHA), wantErr: context.DeadlineExceeded,
		},
		{name: "the failed sync is older than the pin", app: failed(func(a *argocdtest.Application) { a.Operation.Revision = otherSHA }), wantErr: context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, nil)
			f.ancestry.answer = map[string]bool{laterSHA: true}
			f.ancestry.unchanged = tt.unchanged
			f.srv.Set(tt.app)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			r := await(t, f.start(ctx, blogTarget))
			if !errors.Is(r.err, tt.wantErr) {
				t.Fatalf("WaitSynced error = %v, want %v", r.err, tt.wantErr)
			}
			if tt.wantClass != "" && (r.status.Failure == nil || r.status.Failure.Class != tt.wantClass || len(r.status.Failure.Resources) != 1) {
				t.Errorf("failure = %+v, want class %s and the failed hook", r.status.Failure, tt.wantClass)
			}
		})
	}
}

func TestTheProofIsAskedOncePerWait(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	f.ancestry.unchanged = pairs(pinSHA, laterSHA)
	c := newContainment(f.watcher, f.watcher.apps[blogTarget], pinSHA)
	for range 3 {
		if !c.carries(t.Context())(pinSHA, laterSHA) {
			t.Fatal("carries = false")
		}
	}
	if f.ancestry.compared != 1 {
		t.Errorf("asked %d times, want once", f.ancestry.compared)
	}
}
