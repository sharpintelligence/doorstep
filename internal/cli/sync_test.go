package cli

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/argocd/argocdtest"
	"github.com/sharpintelligence/doorstep/internal/checksync"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/promote"
)

const checkSyncedCatalog = `
apps:
  - name: exporter
    source:
      repo: example-org/gitops
    promote:
      paths: [kubernetes/apps/exporter]
  - name: datastore
    source:
      repo: example-org/gitops
    promote:
      paths: [compose/datastore]
      sync:
        check: converge / apply
        timeout: 25m
  - name: cache
    source:
      repo: example-org/gitops
    promote:
      paths: [compose/cache]
      sync:
        check: converge / apply
`

type fakeCheckRuns struct {
	runs []github.CheckRun
}

func (f fakeCheckRuns) CheckRuns(context.Context, string, string, string) ([]github.CheckRun, error) {
	return f.runs, nil
}

func TestCheckSyncedAppWiring(t *testing.T) {
	t.Parallel()

	catalog := loadCatalog(t, checkSyncedCatalog)
	apps := newCatalogApps(catalog)
	datastore, exporter := core.AppTarget("datastore"), core.AppTarget("exporter")

	if got := syncApplications(catalog); len(got) != 1 || got[exporter].Name != "exporter" {
		t.Errorf("syncApplications() = %+v, want only the Argo CD-synced app", got)
	}
	want := map[core.Target]checksync.App{
		datastore:               {Repository: "example-org/gitops", Check: "converge / apply"},
		core.AppTarget("cache"): {Repository: "example-org/gitops", Check: "converge / apply"},
	}
	if got := checkSyncApps(catalog); !reflect.DeepEqual(got, want) {
		t.Errorf("checkSyncApps() = %+v, want %+v", got, want)
	}
	if got, ok := apps.SyncTimeout(datastore); !ok || got != 25*time.Minute {
		t.Errorf("SyncTimeout(datastore) = %s, %t, want promote.sync.timeout", got, ok)
	}
	if got, ok := apps.SyncTimeout(core.AppTarget("cache")); !ok || got != core.DefaultSyncTimeout {
		t.Errorf("SyncTimeout(cache) = %s, %t, want the default", got, ok)
	}
	for _, app := range []string{"datastore", "cache"} {
		if application, peers := apps.SharedApplication(app); application != "" || peers != nil {
			t.Errorf("SharedApplication(%s) = %q, %v; want none", app, application, peers)
		}
	}
	if got := apps["datastore"].promote(); !got.CheckSynced || apps["exporter"].promote().CheckSynced {
		t.Errorf("promote() = %+v, want CheckSynced only for apps with promote.sync", got)
	}
	if got := promotedApps(catalog); len(got) != 3 || !reflect.DeepEqual(got[1], promote.App{
		Target:      datastore,
		Branch:      apps["datastore"].deployBranch(),
		Paths:       []string{"compose/datastore"},
		IgnorePaths: catalog.Apps[1].Source.IgnorePatterns(),
		Statuses:    true,
		CheckSynced: true,
	}) {
		t.Errorf("promotedApps() = %+v", got)
	}
}

func TestSyncWatchersChooseTheWatcherOfEachApp(t *testing.T) {
	t.Parallel()

	catalog := loadCatalog(t, checkSyncedCatalog)
	argo := argocdtest.NewServer(t)
	argo.Set(argocdtest.Synced("argocd", "exporter", "https://github.com/example-org/gitops.git", strings.Repeat("e", 40)))
	client, err := newKubeClient(config.Kubernetes{Kubeconfig: argo.Kubeconfig(t)}, envFrom(nil), os.ReadFile)
	if err != nil {
		t.Fatalf("newKubeClient: %v", err)
	}
	watcher, err := argocd.New(argocd.Options{Client: client, Applications: syncApplications(catalog)})
	if err != nil {
		t.Fatalf("argocd.New: %v", err)
	}
	started := time.Now().UTC()
	runs := fakeCheckRuns{runs: []github.CheckRun{{
		ID: 1, Name: "converge / apply", Status: "completed", Conclusion: "success",
		StartedAt: started.Format(time.RFC3339), App: github.AppRef{Slug: checksync.ActionsApp},
	}}}
	sync, err := newSyncWatchers(catalog, watcher, runs, nil)
	if err != nil {
		t.Fatalf("newSyncWatchers: %v", err)
	}

	commit := strings.Repeat("d", 40)
	status, err := sync.Check(t.Context(), engine.SyncRequest{Target: core.AppTarget("datastore"), Revision: commit, Since: started})
	if err != nil || !status.Ready() || status.Revision != "" {
		t.Errorf("Check(datastore) = %+v, %v; want ready from its check run", status, err)
	}
	if _, err := sync.Health(t.Context(), core.AppTarget("datastore")); !errors.Is(err, core.ErrSyncTargetNotFound) {
		t.Errorf("Health(datastore) = %v, want no Application", err)
	}
	status, err = sync.Check(t.Context(), engine.SyncRequest{Target: core.AppTarget("exporter"), Revision: strings.Repeat("e", 40)})
	if err != nil || status.Revision != strings.Repeat("e", 40) {
		t.Errorf("Check(exporter) = %+v, %v; want the reading of its Argo CD Application", status, err)
	}
	if health, err := sync.Health(t.Context(), core.AppTarget("exporter")); err != nil || health.Status != core.HealthHealthy {
		t.Errorf("Health(exporter) = %+v, %v", health, err)
	}
}
