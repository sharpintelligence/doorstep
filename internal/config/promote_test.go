package config

import (
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

func promotedApp() App {
	return App{
		Name:    "ntfy",
		Source:  Source{Repo: "example-user/homelab", RequiredChecks: []string{"lint"}},
		Promote: &Promote{Paths: []string{"kubernetes/apps/ntfy", "kubernetes/app-baseline/"}},
	}
}

func promotedCatalog(mutate func(*App), others ...App) Catalog {
	app := promotedApp()
	if mutate != nil {
		mutate(&app)
	}
	return File{Apps: append([]App{app}, others...)}.Catalog()
}

func TestCatalogValidatePromotedApps(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		catalog Catalog
		wantErr []string
	}{
		{name: "valid", catalog: promotedCatalog(nil)},
		{
			name: "migrations",
			catalog: promotedCatalog(func(a *App) {
				a.Migrations = &Migrations{Labels: []string{"crd-upgrade"}, Paths: []string{"kubernetes/apps/ntfy/Chart.lock"}}
			}),
		},
		{
			name:    "paths required",
			catalog: promotedCatalog(func(a *App) { a.Promote.Paths = nil }),
			wantErr: []string{"apps[0] (ntfy): promote.paths: is required"},
		},
		{
			name:    "root",
			catalog: promotedCatalog(func(a *App) { a.Promote.Paths = []string{"."} }),
			wantErr: []string{"promote.paths[0]: must name a directory or file below the repository root"},
		},
		{
			name:    "workflows",
			catalog: promotedCatalog(func(a *App) { a.Promote.Paths = []string{".github"} }),
			wantErr: []string{`promote.paths[0]: ".github" must not include .github/workflows`},
		},
		{
			name:    "inside workflows",
			catalog: promotedCatalog(func(a *App) { a.Promote.Paths = []string{".github/workflows/ci.yaml"} }),
			wantErr: []string{"promote.paths[0]:", "must not include .github/workflows"},
		},
		{
			name:    "parent directory",
			catalog: promotedCatalog(func(a *App) { a.Promote.Paths = []string{"../other"} }),
			wantErr: []string{"promote.paths[0]: must not contain '..'"},
		},
		{
			name:    "duplicate after cleaning",
			catalog: promotedCatalog(func(a *App) { a.Promote.Paths = []string{"kubernetes/apps/ntfy", "kubernetes/apps/ntfy/"} }),
			wantErr: []string{"promote.paths[1]: duplicate of promote.paths[0]"},
		},
		{
			name: "image fields",
			catalog: promotedCatalog(func(a *App) {
				a.Image.Repository = "ghcr.io/example-user/ntfy"
				a.GitOps = GitOps{Repo: "example-user/homelab", Path: "apps/ntfy"}
				a.Pin = Pin{Kustomize: &KustomizePin{}}
				a.Deploy.Mode = DeployPullRequest
			}),
			wantErr: []string{
				"image.repository: not allowed with promote",
				"gitops.repo: not allowed with promote",
				"gitops.path: not allowed with promote",
				"pin: not allowed with promote",
				"deploy.mode: not allowed with promote",
			},
		},
		{
			name:    "pin source ref",
			catalog: promotedCatalog(func(a *App) { a.GitOps.PinSourceRef = true }),
			wantErr: []string{"gitops.pin_source_ref: not allowed with promote"},
		},
		{
			name: "pin file inside promoted paths",
			catalog: promotedCatalog(nil, App{
				Name:   "blog",
				Source: Source{Repo: "example-user/blog"},
				Image:  Image{Repository: "ghcr.io/example-user/blog"},
				GitOps: GitOps{Repo: "Example-User/homelab", Path: "kubernetes/apps/ntfy/blog"},
			}),
			wantErr: []string{"apps[1] (blog): pin: writes kubernetes/apps/ntfy/blog/kustomization.yaml, inside the promote.paths of apps[0] (ntfy)"},
		},
		{
			name: "pin file on another branch",
			catalog: promotedCatalog(nil, App{
				Name:   "blog",
				Source: Source{Repo: "example-user/blog"},
				Image:  Image{Repository: "ghcr.io/example-user/blog"},
				GitOps: GitOps{Repo: "example-user/homelab", Branch: "staging", Path: "kubernetes/apps/ntfy/blog"},
			}),
		},
		{
			name: "shares an Application with an image app",
			catalog: promotedCatalog(nil, App{
				Name:   "blog",
				Source: Source{Repo: "example-user/blog"},
				Image:  Image{Repository: "ghcr.io/example-user/blog"},
				GitOps: GitOps{Repo: "example-user/homelab", Path: "apps/blog"},
				ArgoCD: ArgoCD{Application: "ntfy"},
			}),
			wantErr: []string{
				"apps[0] (ntfy): argocd.application: argocd/ntfy is also the Application of apps[1] (blog); a promoted app must have an Application of its own",
				"apps[1] (blog): argocd.application: argocd/ntfy is also the Application of apps[0] (ntfy)",
			},
		},
		{
			name: "promoted apps share an Application",
			catalog: promotedCatalog(nil, App{
				Name:    "traefik",
				Source:  Source{Repo: "example-user/homelab"},
				Promote: &Promote{Paths: []string{"kubernetes/apps/traefik"}},
				ArgoCD:  ArgoCD{Application: "ntfy"},
			}),
			wantErr: []string{"apps[1] (traefik): argocd.application: argocd/ntfy is also the Application of apps[0] (ntfy)"},
		},
		{
			name: "promoted apps share paths",
			catalog: promotedCatalog(nil, App{
				Name:    "traefik",
				Source:  Source{Repo: "example-user/homelab"},
				Promote: &Promote{Paths: []string{"kubernetes/app-baseline"}},
			}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.catalog.Validate()
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil, want %q", tt.wantErr)
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Validate() = %v, want it to contain %q", err, want)
				}
			}
		})
	}
}

func TestPromotedAppDefaults(t *testing.T) {
	t.Parallel()

	app := promotedCatalog(nil).Apps[0]
	if app.Pin.Kustomize != nil || app.Pin.YAML != nil || app.Deploy.Mode != "" || app.GitOps.Branch != "" {
		t.Errorf("promoted app got image defaults: pin %+v, mode %q, gitops %+v", app.Pin, app.Deploy.Mode, app.GitOps)
	}
	if got, want := app.Promote.Paths[1], "kubernetes/app-baseline"; got != want {
		t.Errorf("Paths[1] = %q, want %q", got, want)
	}
	for _, p := range []string{"kubernetes/apps/ntfy", "kubernetes/apps/ntfy/values.yaml"} {
		if !app.PathCovered(p) {
			t.Errorf("PathCovered(%q) = false, want true", p)
		}
	}
	for _, p := range []string{"kubernetes/apps/ntfy-other/values.yaml", "kubernetes"} {
		if app.PathCovered(p) {
			t.Errorf("PathCovered(%q) = true, want false", p)
		}
	}
}

func checkSyncedApp(mutate func(*App)) App {
	app := App{
		Name:    "datastore",
		Source:  Source{Repo: "example-org/gitops", RequiredChecks: []string{"lint"}},
		Promote: &Promote{Paths: []string{"compose/datastore"}, Sync: &PromoteSync{Check: "converge / apply"}},
	}
	if mutate != nil {
		mutate(&app)
	}
	return app
}

func TestCatalogValidateCheckSyncedApps(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		app     App
		others  []App
		wantErr []string
	}{
		{name: "valid", app: checkSyncedApp(nil)},
		{
			name: "external after gates, before gates and migrations",
			app: checkSyncedApp(func(a *App) {
				a.Promote.Sync.Timeout = new(Duration(20 * time.Minute))
				a.Gates = Gates{
					Before: []Gate{{Type: GateChecks}, scheduleGate(), {Type: GateLock}, {Type: GateExternal, Name: "approval", Timeout: new(Duration(time.Hour))}},
					After:  []Gate{{Type: GateExternal, Name: "probe", Timeout: new(Duration(time.Hour))}},
				}
				a.Migrations = &Migrations{Paths: []string{"compose/datastore/compose.yml"}}
				a.AutoRollback = true
			}),
		},
		{
			name:   "two check-synced apps have no Application to share",
			app:    checkSyncedApp(nil),
			others: []App{checkSyncedApp(func(a *App) { a.Name = "exporter"; a.Promote.Paths = []string{"compose/exporter"} })},
		},
		{
			name:   "an Argo CD app of the same name",
			app:    checkSyncedApp(nil),
			others: []App{{Name: "argo-datastore", Source: Source{Repo: "example-org/gitops"}, Promote: &Promote{Paths: []string{"kubernetes/datastore"}}, ArgoCD: ArgoCD{Application: "datastore"}}},
		},
		{
			name:    "check required",
			app:     checkSyncedApp(func(a *App) { a.Promote.Sync.Check = " " }),
			wantErr: []string{"apps[0] (datastore): promote.sync.check: is required"},
		},
		{
			name:    "check with control characters",
			app:     checkSyncedApp(func(a *App) { a.Promote.Sync.Check = "converge\n/ apply" }),
			wantErr: []string{"promote.sync.check: must not contain control characters"},
		},
		{
			name:    "check padded",
			app:     checkSyncedApp(func(a *App) { a.Promote.Sync.Check = "converge / apply " }),
			wantErr: []string{"promote.sync.check:", "must not start or end with spaces"},
		},
		{
			name:    "timeout",
			app:     checkSyncedApp(func(a *App) { a.Promote.Sync.Timeout = new(Duration(-time.Minute)) }),
			wantErr: []string{"promote.sync.timeout: must be positive"},
		},
		{
			name: "argocd settings",
			app: checkSyncedApp(func(a *App) {
				a.ArgoCD = ArgoCD{Application: "datastore", Namespace: "argocd", SyncTimeout: new(Duration(time.Minute))}
			}),
			wantErr: []string{
				"argocd.application: not allowed with promote.sync",
				"argocd.namespace: not allowed with promote.sync",
				"argocd.sync_timeout: not allowed with promote.sync; set promote.sync.timeout",
			},
		},
		{
			name: "health, soak and job gates",
			app: checkSyncedApp(func(a *App) {
				a.Gates.After = []Gate{{Type: GateHealth}, {Type: GateSoak, Duration: Duration(time.Minute)}, jobGate()}
			}),
			wantErr: []string{
				"gates.after[0].type: health gates read an Argo CD Application or Kubernetes objects",
				"gates.after[1].type: soak gates read",
				"gates.after[2].type: job gates read",
			},
		},
		{
			name: "staging",
			app: checkSyncedApp(func(a *App) {
				a.Staging = Staging{Enabled: true, Path: "compose/staging/datastore"}
			}),
			wantErr: []string{"staging.enabled: not allowed with promote.sync", "gates.staging[0].type: health gates read"},
		},
		{
			name:    "retry",
			app:     checkSyncedApp(func(a *App) { a.Retry = &Retry{MaxAttempts: new(2)} }),
			wantErr: []string{"retry: not allowed with promote.sync; a sync by a check run is never retried"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := File{Apps: append([]App{tt.app}, tt.others...)}.Catalog().Validate()
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil, want %q", tt.wantErr)
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Validate() = %v, want it to contain %q", err, want)
				}
			}
		})
	}
}

func TestCheckSyncedAppDefaults(t *testing.T) {
	t.Parallel()

	app := File{Apps: []App{checkSyncedApp(nil)}}.Catalog().Apps[0]
	if !app.CheckSynced() {
		t.Fatal("CheckSynced() = false, want true")
	}
	if app.ArgoCD != (ArgoCD{}) {
		t.Errorf("ArgoCD = %+v, want no Application", app.ArgoCD)
	}
	if len(app.Gates.After) != 0 {
		t.Errorf("after gates = %+v, want none by default", app.Gates.After)
	}
	if len(app.Gates.Before) != 1 || app.Gates.Before[0].Type != GateChecks {
		t.Errorf("before gates = %+v, want the checks gate", app.Gates.Before)
	}
	if got := app.SyncTimeout(); got != core.DefaultSyncTimeout {
		t.Errorf("SyncTimeout() = %s, want %s", got, core.DefaultSyncTimeout)
	}
	set := File{Apps: []App{checkSyncedApp(func(a *App) { a.Promote.Sync.Timeout = new(Duration(25 * time.Minute)) })}}.Catalog().Apps[0]
	if got := set.SyncTimeout(); got != 25*time.Minute {
		t.Errorf("SyncTimeout() = %s, want 25m", got)
	}
	argo := promotedCatalog(nil).Apps[0]
	if argo.CheckSynced() || argo.SyncTimeout() != core.DefaultSyncTimeout || argo.ArgoCD.Application != "ntfy" {
		t.Errorf("an Argo CD-synced app = %+v", argo)
	}
}
