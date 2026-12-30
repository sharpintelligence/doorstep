package argocd

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd/argocdtest"
	"github.com/sharpintelligence/doorstep/internal/core"
)

func TestWatcherSources(t *testing.T) {
	t.Parallel()

	f := newFixture(t, nil)
	f.srv.Set(with(synced(pinSHA), func(a *argocdtest.Application) { a.TargetRevision = "deploy/blog" }))
	got, err := f.watcher.Sources(t.Context(), blogTarget)
	want := []Source{{RepoURL: repoURL, Repository: "acme/gitops", Path: "apps/blog", TargetRevision: "deploy/blog", Revision: pinSHA}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Sources(single) = %+v, %v; want %+v", got, err, want)
	}

	f.srv.Set(with(synced(pinSHA), func(a *argocdtest.Application) {
		a.SourceSpecs = []argocdtest.Source{
			{RepoURL: repoURL, Path: "apps/blog", TargetRevision: "deploy/blog", ValueFiles: []string{"$values/apps/blog/values.yaml"}},
			{RepoURL: repoURL, TargetRevision: "deploy/blog", Ref: "values"},
			{RepoURL: chartURL, Chart: "blog", TargetRevision: "1.2.3"},
		}
		a.Revisions = []string{pinSHA, pinSHA, "1.2.3"}
	}))
	got, err = f.watcher.Sources(t.Context(), blogTarget)
	want = []Source{
		{RepoURL: repoURL, Repository: "acme/gitops", Path: "apps/blog", TargetRevision: "deploy/blog", ValueFiles: []string{"$values/apps/blog/values.yaml"}, Revision: pinSHA},
		{RepoURL: repoURL, Repository: "acme/gitops", TargetRevision: "deploy/blog", Ref: "values", Revision: pinSHA},
		{RepoURL: chartURL, Chart: "blog", TargetRevision: "1.2.3", Revision: "1.2.3"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Sources(multi) = %+v, %v; want %+v", got, err, want)
	}

	if _, err := f.watcher.Sources(t.Context(), core.Target{App: "x", Environment: "x"}); !errors.Is(err, core.ErrSyncTargetNotFound) {
		t.Errorf("Sources(unknown) error = %v", err)
	}
}

func TestAssessDeployBranchNeedsTheExactRevision(t *testing.T) {
	t.Parallel()

	target := Application{Namespace: "argocd", Name: "blog", Repository: repository, DeployBranch: "deploy/blog"}
	onBranch := func(revision string) argocdtest.Application {
		return with(synced(revision), func(a *argocdtest.Application) { a.TargetRevision = "deploy/blog" })
	}
	everything := func(string) bool { return true }
	multi := with(synced(pinSHA), func(a *argocdtest.Application) {
		a.SourceSpecs = []argocdtest.Source{
			{RepoURL: repoURL, Path: "apps/blog", TargetRevision: "deploy/blog"},
			{RepoURL: repoURL, Path: "apps/baseline", TargetRevision: "deploy/blog"},
		}
		a.Revisions = []string{pinSHA, pinSHA}
		a.Operation.Revisions = []string{pinSHA, pinSHA}
	})
	tests := []struct {
		name  string
		app   argocdtest.Application
		ready bool
	}{
		{name: "promotion commit", app: onBranch(pinSHA), ready: true},
		{name: "later commit", app: onBranch(laterSHA)},
		{name: "still on main", app: synced(pinSHA)},
		{name: "every source at the promotion commit", app: multi, ready: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			status := assessFor(decode(t, tt.app), target, pinSHA, everything, nil, time.Now())
			if status.Ready() != tt.ready {
				t.Errorf("Ready() = %v, want %v (status %+v)", status.Ready(), tt.ready, status)
			}
		})
	}
}
