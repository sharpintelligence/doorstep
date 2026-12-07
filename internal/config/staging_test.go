package config

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func stagedApp(mutate func(*App)) Catalog {
	app := minimalApp()
	app.Staging = Staging{Enabled: true, Path: "apps/blog-staging"}
	if mutate != nil {
		mutate(&app)
	}
	return File{Apps: []App{app}}.Catalog()
}

func TestStagingDefaults(t *testing.T) {
	t.Parallel()

	got := stagedApp(nil).Apps[0]
	want := Staging{Enabled: true, Branch: DefaultStagingBranch, Path: "apps/blog-staging", Timeout: durPtr(DefaultStagingTimeout)}
	if !reflect.DeepEqual(got.Staging, want) {
		t.Errorf("Staging = %+v, want %+v", got.Staging, want)
	}
	wantGates := []Gate{{Type: GateHealth, Name: StagingHealthGate}}
	if !reflect.DeepEqual(got.Gates.Staging, wantGates) {
		t.Errorf("Gates.Staging = %+v, want %+v", got.Gates.Staging, wantGates)
	}
	if got.Gates.After[0].Name != "health" {
		t.Errorf("after gates = %+v, want the health default", got.Gates.After)
	}

	explicit := stagedApp(func(a *App) {
		a.Staging.Timeout = durPtr(time.Hour)
		a.Gates.Staging = []Gate{
			{Type: GateSoak, Name: "staging-soak", Duration: Duration(5 * time.Minute)},
			{Type: GateHealth, Name: "staging-health", Timeout: durPtr(2 * time.Minute)},
		}
	}).Apps[0]
	if explicit.Staging.TimeoutOrDefault() != time.Hour {
		t.Errorf("timeout = %s", explicit.Staging.TimeoutOrDefault())
	}
	if explicit.Gates.Staging[0].Timeout != nil {
		t.Errorf("staging soak gate got a default timeout %s; staging gates without one run until staging.timeout", explicit.Gates.Staging[0].Timeout)
	}
	if explicit.Gates.Staging[1].Timeout == nil || *explicit.Gates.Staging[1].Timeout != Duration(2*time.Minute) {
		t.Errorf("explicit staging gate timeout = %v", explicit.Gates.Staging[1].Timeout)
	}

	disabled := File{Apps: []App{minimalApp()}}.Catalog().Apps[0]
	if disabled.Gates.Staging != nil {
		t.Errorf("an app without staging has staging gates %+v", disabled.Gates.Staging)
	}
}

func TestStagingValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*App)
		wantErr []string
	}{
		{name: "valid"},
		{
			name: "valid with every staging gate type",
			mutate: func(a *App) {
				a.Gates.Staging = []Gate{stagingJob(), {Type: GateSoak, Name: "staging-soak", Duration: Duration(time.Minute)}, {Type: GateExternal, Name: "staging-e2e"}}
			},
		},
		{
			name:    "path required",
			mutate:  func(a *App) { a.Staging.Path = "" },
			wantErr: []string{"staging.path: is required when staging is enabled"},
		},
		{
			name:    "path not the production path",
			mutate:  func(a *App) { a.Staging.Path = "apps/blog/" },
			wantErr: []string{"staging.path: must differ from gitops.path"},
		},
		{
			name:    "path relative",
			mutate:  func(a *App) { a.Staging.Path = "../blog" },
			wantErr: []string{"staging.path:"},
		},
		{
			name:    "branch not the gitops branch",
			mutate:  func(a *App) { a.Staging.Branch = "main" },
			wantErr: []string{"staging.branch: must differ from gitops.branch (main)"},
		},
		{
			name:    "branch not under deploy",
			mutate:  func(a *App) { a.Staging.Branch = "deploy/blog" },
			wantErr: []string{`staging.branch: "deploy/blog" is under deploy/`},
		},
		{
			name:    "branch not deploy itself",
			mutate:  func(a *App) { a.Staging.Branch = "deploy" },
			wantErr: []string{`staging.branch: "deploy" is under deploy/`},
		},
		{
			name:    "branch not a pin pull request branch",
			mutate:  func(a *App) { a.Staging.Branch = "doorstep" },
			wantErr: []string{`staging.branch: "doorstep" is under doorstep/`},
		},
		{
			name:    "branch not under the pin pull request prefix",
			mutate:  func(a *App) { a.Staging.Branch = "doorstep/staging" },
			wantErr: []string{`staging.branch: "doorstep/staging" is under doorstep/`},
		},
		{
			name:    "branch valid",
			mutate:  func(a *App) { a.Staging.Branch = "bad..branch" },
			wantErr: []string{"staging.branch:"},
		},
		{
			name:    "timeout positive",
			mutate:  func(a *App) { a.Staging.Timeout = durPtr(-time.Second) },
			wantErr: []string{"staging.timeout: must be positive"},
		},
		{
			name:    "app name leaves room for the environment name",
			mutate:  func(a *App) { a.Name = strings.Repeat("b", 38) },
			wantErr: []string{"staging.enabled: app name", "longer than 37 characters"},
		},
		{
			name: "staging gates need staging",
			mutate: func(a *App) {
				a.Staging.Enabled = false
				a.Gates.Staging = []Gate{{Type: GateHealth, Name: "staging-health"}}
			},
			wantErr: []string{"gates.staging: needs staging.enabled"},
		},
		{
			name:    "lock is not a staging gate",
			mutate:  func(a *App) { a.Gates.Staging = []Gate{{Type: GateLock, Name: "freeze"}} },
			wantErr: []string{"gates.staging[0].type: lock gates run only in gates.before"},
		},
		{
			name: "prometheus is not a staging gate",
			mutate: func(a *App) {
				a.Gates.Staging = []Gate{{Type: GatePrometheus, Name: "errors", Query: "up", Condition: "result > 0"}}
			},
			wantErr: []string{"gates.staging[0].type: prometheus gates run only in gates.after"},
		},
		{
			name:    "checks is not a staging gate",
			mutate:  func(a *App) { a.Gates.Staging = []Gate{{Type: GateChecks, Name: "ci", Timeout: durPtr(time.Minute)}} },
			wantErr: []string{"gates.staging[0].type: checks gates run only in gates.before"},
		},
		{
			name:    "staging-lock is reserved",
			mutate:  func(a *App) { a.Gates.Staging = []Gate{{Type: GateHealth, Name: StagingLockGate}} },
			wantErr: []string{"gates.staging[0].name: staging-lock is reserved"},
		},
		{
			name:    "staging-lock is reserved in every phase",
			mutate:  func(a *App) { a.Gates.Before = []Gate{{Type: GateLock, Name: StagingLockGate}} },
			wantErr: []string{"gates.before[0].name: staging-lock is reserved"},
		},
		{
			name:    "names unique across phases",
			mutate:  func(a *App) { a.Gates.Staging = []Gate{{Type: GateHealth, Name: "health"}} },
			wantErr: []string{"gates.after[0].name: duplicate of gates.staging[0]"},
		},
		{
			name:    "explicit staging timeout positive",
			mutate:  func(a *App) { a.Gates.Staging = []Gate{{Type: GateHealth, Name: "staging-health", Timeout: durPtr(0)}} },
			wantErr: []string{"gates.staging[0].timeout: must be positive"},
		},
		{
			name: "after job gates still need a namespace",
			mutate: func(a *App) {
				g := stagingJob()
				g.Name = "smoke"
				a.Gates.After = append(a.Gates.After, g)
			},
			wantErr: []string{"gates.after[0].job.namespace: is required"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := stagedApp(tt.mutate).Validate()
			assertErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestStagingBranchIsNotAnotherAppsGitOpsBranch(t *testing.T) {
	t.Parallel()

	staged := minimalApp()
	staged.Staging = Staging{Enabled: true, Path: "apps/blog-staging", Branch: "release"}
	other := minimalApp()
	other.Name = "api"
	other.GitOps.Path = "apps/api"
	other.GitOps.Branch = "release"
	err := File{Apps: []App{staged, other}}.Catalog().Validate()
	assertErrorContains(t, err, []string{"apps[0] (blog): staging.branch: release is the gitops.branch of apps[1] (api) in example-user/homelab"})

	other.GitOps.Repo = "example-user/elsewhere"
	if err := (File{Apps: []App{staged, other}}).Catalog().Validate(); err != nil {
		t.Errorf("a branch of the same name in another repository was refused: %v", err)
	}
}

func TestStagingForPromotedApps(t *testing.T) {
	t.Parallel()

	staged := func(mutate func(*Staging)) func(*App) {
		return func(a *App) {
			a.Staging = Staging{Enabled: true, Path: "kubernetes/staging/ntfy"}
			if mutate != nil {
				mutate(&a.Staging)
			}
		}
	}
	if err := promotedCatalog(staged(nil)).Validate(); err != nil {
		t.Fatalf("a promoted app with staging was refused: %v", err)
	}
	if got := promotedCatalog(staged(nil)).Apps[0].Gates.Staging; len(got) != 1 || got[0].Name != StagingHealthGate {
		t.Errorf("staging gates = %+v, want the staging-health default", got)
	}
	if got := promotedCatalog(staged(nil)).Apps[0].Staging.Branch; got != PromotedStagingBranch {
		t.Errorf("staging.branch = %q, want %q", got, PromotedStagingBranch)
	}
	if err := promotedCatalog(staged(func(s *Staging) { s.Path = "kubernetes/apps/ntfy-staging" })).Validate(); err != nil {
		t.Errorf("a staging path that only shares a prefix with a promoted path was refused: %v", err)
	}
	tests := []struct {
		name    string
		catalog Catalog
		wantErr string
	}{
		{
			name:    "staging branch is the main branch",
			catalog: promotedCatalog(staged(func(s *Staging) { s.Branch = "main" })),
			wantErr: "apps[0] (ntfy): staging.branch: must differ from source.branch (main)",
		},
		{
			name:    "staging branch under deploy/",
			catalog: promotedCatalog(staged(func(s *Staging) { s.Branch = "deploy/ntfy" })),
			wantErr: "apps[0] (ntfy): staging.branch: \"deploy/ntfy\" is under deploy/",
		},
		{
			name:    "staging path is a promoted path",
			catalog: promotedCatalog(staged(func(s *Staging) { s.Path = "kubernetes/app-baseline/" })),
			wantErr: "apps[0] (ntfy): staging.path: must not be or lie under any of promote.paths",
		},
		{
			name:    "staging path under a promoted path",
			catalog: promotedCatalog(staged(func(s *Staging) { s.Path = "kubernetes/apps/ntfy/staging" })),
			wantErr: "apps[0] (ntfy): staging.path: must not be or lie under any of promote.paths",
		},
		{
			name:    "staging path required",
			catalog: promotedCatalog(staged(func(s *Staging) { s.Path = "" })),
			wantErr: "apps[0] (ntfy): staging.path: is required when staging is enabled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assertErrorContains(t, tt.catalog.Validate(), []string{tt.wantErr})
		})
	}
}

func TestStagingBranchIsNotAPromotedAppsSourceBranch(t *testing.T) {
	t.Parallel()

	image := minimalApp()
	image.Staging = Staging{Enabled: true, Path: "apps/blog-staging", Branch: "release"}
	promoted := promotedApp()
	promoted.Source.Branch = "release"
	err := File{Apps: []App{image, promoted}}.Catalog().Validate()
	assertErrorContains(t, err, []string{"apps[0] (blog): staging.branch: release is the source.branch of apps[1] (ntfy) in example-user/homelab"})

	staged := promotedApp()
	staged.Staging = Staging{Enabled: true, Path: "kubernetes/staging/ntfy"}
	other := minimalApp()
	other.GitOps.Branch = PromotedStagingBranch
	err = File{Apps: []App{staged, other}}.Catalog().Validate()
	assertErrorContains(t, err, []string{"apps[0] (ntfy): staging.branch: doorstep-staging-promoted is the gitops.branch of apps[1] (blog) in example-user/homelab"})
}

func stagingJob() Gate {
	return Gate{Type: GateJob, Name: "staging-smoke", Job: &JobGate{Name: "smoke-test"}}
}

func TestParseStaging(t *testing.T) {
	t.Parallel()

	got, err := Parse(strings.NewReader(`
apps:
  - name: blog
    source: {repo: example-user/blog}
    image: {repository: ghcr.io/example-user/blog}
    gitops: {repo: example-user/homelab, path: apps/blog}
    staging:
      enabled: true
      branch: blog-staging
      path: apps/blog-staging
      timeout: 45m
    gates:
      staging:
        - {type: job, name: smoke, job: {name: smoke-test}}
`))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	app := got.Apps[0]
	want := Staging{Enabled: true, Branch: "blog-staging", Path: "apps/blog-staging", Timeout: durPtr(45 * time.Minute)}
	if !reflect.DeepEqual(app.Staging, want) {
		t.Errorf("Staging = %+v, want %+v", app.Staging, want)
	}
	if len(app.Gates.Staging) != 1 || app.Gates.Staging[0].Job.Name != "smoke-test" || app.Gates.Staging[0].Job.Namespace != "" {
		t.Errorf("Gates.Staging = %+v", app.Gates.Staging)
	}
	if err := got.Catalog().Validate(); err != nil {
		t.Errorf("Validate() = %v", err)
	}
}
