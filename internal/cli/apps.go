package cli

import (
	"slices"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/gitops"
	"github.com/sharpintelligence/doorstep/internal/intake"
	"github.com/sharpintelligence/doorstep/internal/promote"
	"github.com/sharpintelligence/doorstep/internal/retry"
)

type appWiring struct {
	app config.App
}

func (w appWiring) target() core.Target {
	return core.AppTarget(w.app.Name)
}

func (w appWiring) intake() intake.App {
	app := intake.App{
		Target:          w.target(),
		Repository:      string(w.app.Source.Repo),
		Branch:          w.app.Source.Branch,
		RequiredChecks:  w.app.Source.RequiredChecks,
		ImageRepository: w.app.ImageRepository(),
		Migrations:      migrationPolicy(w.app.Migrations),
		IgnorePaths:     w.app.Source.IgnorePatterns(),
		Promoted:        w.app.Promoted(),
	}
	if w.app.Promoted() {
		app.PromotePaths = w.app.Promote.VersionPaths()
		app.After = w.app.Promote.After
	}
	return app
}

func (w appWiring) deployBranch() gitops.DeployBranch {
	return gitops.DeployBranch{App: w.app.Name, Repository: string(w.app.Source.Repo), Main: w.app.Source.Branch}
}

func (w appWiring) promote() promote.App {
	return promote.App{
		Target:      w.target(),
		Branch:      w.deployBranch(),
		Paths:       w.app.Promote.VersionPaths(),
		IgnorePaths: w.app.Source.IgnorePatterns(),
		Statuses:    w.app.Source.StatusesEnabled(),
		CheckSynced: w.app.CheckSynced(),
		Images:      w.promotedImages(),
	}
}

func (w appWiring) promotedImages() []promote.Image {
	var out []promote.Image
	for _, img := range w.app.Promote.Images {
		var targets []gitops.Target
		for _, pin := range img.PinList() {
			t := gitops.Target{
				App:             w.app.Name,
				Owner:           w.app.Source.Repo.Owner(),
				Repo:            w.app.Source.Repo.Name(),
				Branch:          w.app.Source.Branch,
				Dir:             pin.Path,
				ImageRepository: img.Repository,
				Mode:            gitops.ModeCommit,
			}
			setPinStrategy(&t, pin.Pin(), img.Repository)
			targets = append(targets, t)
		}
		out = append(out, promote.Image{Repository: img.Repository, Paths: img.Paths, Targets: targets, ResolveTimeout: img.ResolveTimeoutOrDefault()})
	}
	return out
}

func migrationPolicy(m *config.Migrations) *intake.MigrationPolicy {
	if m == nil {
		return nil
	}
	return &intake.MigrationPolicy{Labels: m.Labels, Trailer: m.TrailerEnabled(), Paths: m.Paths}
}

func (w appWiring) gitops(githubHost string) gitops.Target {
	a := w.app
	t := gitops.Target{
		App:             a.Name,
		Owner:           a.GitOps.Repo.Owner(),
		Repo:            a.GitOps.Repo.Name(),
		Branch:          a.GitOps.Branch,
		Dir:             a.GitOps.Path,
		ImageRepository: a.ImageRepository(),
		Mode:            gitops.ModeCommit,
	}
	if a.Deploy.Mode == config.DeployPullRequest {
		t.Mode = gitops.ModePullRequest
	}
	if a.GitOps.PinSourceRef {
		t.SourceRef = &gitops.SourceRef{Host: githubHost, Repository: string(a.Source.Repo)}
	}
	for i, img := range a.ImageList() {
		pin := gitops.Target{}
		setPinStrategy(&pin, img.Pin, img.Repository)
		if i == 0 {
			t.Kustomize, t.YAML = pin.Kustomize, pin.YAML
		} else {
			t.Others = append(t.Others, gitops.ImagePin{ImageRepository: img.Repository, Kustomize: pin.Kustomize, YAML: pin.YAML})
		}
	}
	return t
}

func (w appWiring) images() []string {
	var repositories []string
	for _, img := range w.app.Images {
		repositories = append(repositories, img.Repository)
	}
	return repositories
}

func setPinStrategy(t *gitops.Target, pin config.Pin, repository string) {
	switch {
	case pin.YAML != nil:
		format := gitops.FormatDigest
		if pin.YAML.Format == config.PinFormatReference {
			format = gitops.FormatReference
		}
		t.YAML = &gitops.YAMLValue{File: pin.YAML.File, Path: pin.YAML.Segments(), Format: format}
	case pin.Kustomize != nil && pin.Kustomize.Image != "":
		t.Kustomize = &gitops.KustomizeImage{Name: pin.Kustomize.Image}
	default:
		t.Kustomize = &gitops.KustomizeImage{Name: repository}
	}
}

func (w appWiring) argocd() argocd.Application {
	app := argocd.Application{
		Namespace:   w.app.ArgoCD.Namespace,
		Name:        w.app.ArgoCD.Application,
		Repository:  string(w.app.GitOpsRepo()),
		PinFiles:    w.app.PinFiles(),
		SyncTimeout: w.syncTimeout(),
	}
	if w.app.Promoted() {
		app.DeployBranch = w.deployBranch().Name()
	}
	return app
}

func (w appWiring) syncTimeout() time.Duration {
	return w.app.SyncTimeout()
}

func (w appWiring) retry() retry.Settings {
	p := w.app.RetryPolicy()
	return retry.Settings{Enabled: p.Enabled, MaxAttempts: p.MaxAttempts, Backoff: p.Backoff, MaxBackoff: p.MaxBackoff}
}

type catalogApps map[string]appWiring

func newCatalogApps(catalog config.Catalog) catalogApps {
	apps := make(catalogApps, len(catalog.Apps))
	for _, a := range catalog.Apps {
		apps[a.Name] = appWiring{app: a}
	}
	return apps
}

func (c catalogApps) Known(app string) bool {
	_, ok := c[app]
	return ok
}

func (c catalogApps) MaxBatch(app string) int {
	a, ok := c[app]
	if !ok {
		return 1
	}
	return a.app.Deploy.BatchLimit()
}

func (c catalogApps) SharedApplication(app string) (string, []string) {
	a, ok := c[app]
	if !ok || a.app.CheckSynced() {
		return "", nil
	}
	var peers []string
	for name, other := range c {
		if name != app && !other.app.CheckSynced() && other.app.ArgoCD.Namespace == a.app.ArgoCD.Namespace && other.app.ArgoCD.Application == a.app.ArgoCD.Application {
			peers = append(peers, name)
		}
	}
	slices.Sort(peers)
	return a.app.ArgoCD.Namespace + "/" + a.app.ArgoCD.Application, peers
}

func (c catalogApps) PromoteAfter(app string) ([]string, time.Duration) {
	a, ok := c[app]
	if !ok || !a.app.Promoted() || len(a.app.Promote.After) == 0 {
		return nil, 0
	}
	return a.app.Promote.After, a.app.Promote.AfterTimeoutOrDefault()
}

func (c catalogApps) byTarget(t core.Target) (appWiring, bool) {
	a, ok := c[t.App]
	if !ok || a.target() != t {
		return appWiring{}, false
	}
	return a, true
}

func (c catalogApps) Images(t core.Target) []string {
	a, ok := c.byTarget(t)
	if !ok {
		return nil
	}
	return a.images()
}

func (c catalogApps) PinsSourceRef(t core.Target) bool {
	a, ok := c.byTarget(t)
	return ok && a.app.GitOps.PinSourceRef
}

func (c catalogApps) SyncTimeout(t core.Target) (time.Duration, bool) {
	a, ok := c.byTarget(t)
	if !ok {
		return 0, false
	}
	return a.syncTimeout(), true
}

func (c catalogApps) RetrySettings(t core.Target) (retry.Settings, bool) {
	a, ok := c.byTarget(t)
	if !ok {
		return retry.Settings{}, false
	}
	return a.retry(), true
}

func (c catalogApps) IgnorePaths(t core.Target) []string {
	a, ok := c.byTarget(t)
	if !ok {
		return nil
	}
	return a.app.Source.IgnorePatterns()
}

func (c catalogApps) MigrationPaths(t core.Target) []string {
	a, ok := c.byTarget(t)
	if !ok || a.app.Migrations == nil {
		return nil
	}
	return a.app.Migrations.Paths
}

func (c catalogApps) AutoRollback(t core.Target) bool {
	a, ok := c.byTarget(t)
	return ok && a.app.AutoRollback
}

func intakeApps(catalog config.Catalog) []intake.App {
	apps := make([]intake.App, 0, len(catalog.Apps))
	for _, a := range catalog.Apps {
		apps = append(apps, appWiring{app: a}.intake())
	}
	return apps
}

func promotedApps(catalog config.Catalog) []promote.App {
	var apps []promote.App
	for _, a := range catalog.Apps {
		if a.Promoted() {
			apps = append(apps, appWiring{app: a}.promote())
		}
	}
	writers := map[string]map[core.Target]bool{}
	for _, app := range apps {
		for _, img := range app.Images {
			for _, t := range img.Targets {
				key := t.PinKey()
				if writers[key] == nil {
					writers[key] = map[core.Target]bool{}
				}
				writers[key][app.Target] = true
			}
		}
	}
	for _, app := range apps {
		for i, img := range app.Images {
			for _, t := range img.Targets {
				if len(writers[t.PinKey()]) > 1 {
					app.Images[i].Shared = true
				}
			}
		}
	}
	return apps
}

func syncApplications(catalog config.Catalog) map[core.Target]argocd.Application {
	apps := make(map[core.Target]argocd.Application, len(catalog.Apps))
	for _, a := range catalog.Apps {
		if a.CheckSynced() {
			continue
		}
		w := appWiring{app: a}
		apps[w.target()] = w.argocd()
	}
	return apps
}
