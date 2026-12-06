package argocd

import (
	"errors"
	"reflect"
	"testing"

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
