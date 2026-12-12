package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func orderedApp(name string, after ...string) App {
	return App{
		Name:    name,
		Source:  Source{Repo: "example-user/homelab"},
		Promote: &Promote{Paths: []string{"kubernetes/apps/" + name}, After: after},
	}
}

func withSource(a App, repo RepoName, branch string) App {
	a.Source.Repo, a.Source.Branch = repo, branch
	return a
}

func withAfterTimeout(a App, d time.Duration) App {
	a.Promote.AfterTimeout = new(Duration(d))
	return a
}

func TestCatalogValidatePromoteAfter(t *testing.T) {
	t.Parallel()

	tooMany := []App{orderedApp("workers")}
	for i := range MaxPromoteAfter + 1 {
		name := fmt.Sprintf("controller-%d", i)
		tooMany[0].Promote.After = append(tooMany[0].Promote.After, name)
		tooMany = append(tooMany, orderedApp(name))
	}
	tests := []struct {
		name    string
		apps    []App
		wantErr []string
	}{
		{name: "valid", apps: []App{orderedApp("workers", "controller"), orderedApp("controller"), orderedApp("frontend", "workers", "controller")}},
		{
			name:    "unknown app",
			apps:    []App{orderedApp("workers", "controller")},
			wantErr: []string{`apps[0] (workers): promote.after[0]: names no app: "controller"`},
		},
		{
			name: "image app",
			apps: []App{orderedApp("workers", "controller"), {
				Name:   "controller",
				Source: Source{Repo: "example-user/controller"},
				Image:  Image{Repository: "ghcr.io/example-user/controller"},
				GitOps: GitOps{Repo: "example-user/homelab", Path: "apps/controller"},
			}},
			wantErr: []string{"apps[0] (workers): promote.after[0]: apps[1] (controller) is not a promoted app"},
		},
		{
			name:    "another repository",
			apps:    []App{orderedApp("workers", "controller"), withSource(orderedApp("controller"), "example-user/other", "")},
			wantErr: []string{"apps[0] (workers): promote.after[0]: apps[1] (controller) promotes merges to example-user/other branch main, not example-user/homelab branch main"},
		},
		{
			name:    "another branch",
			apps:    []App{orderedApp("workers", "controller"), withSource(orderedApp("controller"), "example-user/homelab", "release")},
			wantErr: []string{"promotes merges to example-user/homelab branch release"},
		},
		{
			name: "repository case differs",
			apps: []App{orderedApp("workers", "controller"), withSource(orderedApp("controller"), "Example-User/homelab", "")},
		},
		{
			name:    "itself",
			apps:    []App{orderedApp("workers", "workers")},
			wantErr: []string{"apps[0] (workers): promote.after[0]: names the app itself"},
		},
		{
			name:    "duplicate",
			apps:    []App{orderedApp("workers", "controller", "controller"), orderedApp("controller")},
			wantErr: []string{"apps[0] (workers): promote.after[1]: duplicate of promote.after[0]"},
		},
		{
			name: "cycle",
			apps: []App{orderedApp("workers", "controller"), orderedApp("controller", "frontend"), orderedApp("frontend", "workers")},
			wantErr: []string{
				"apps[0] (workers): promote.after: waits for itself: workers -> controller -> frontend -> workers",
				"apps[1] (controller): promote.after: waits for itself: controller -> frontend -> workers -> controller",
				"apps[2] (frontend): promote.after: waits for itself: frontend -> workers -> controller -> frontend",
			},
		},
		{
			name:    "too many",
			apps:    tooMany,
			wantErr: []string{"apps[0] (workers): promote.after: names 11 apps, more than the limit of 10"},
		},
		{
			name:    "timeout without after",
			apps:    []App{withAfterTimeout(orderedApp("workers"), time.Hour)},
			wantErr: []string{"apps[0] (workers): promote.after_timeout: only applies with promote.after"},
		},
		{
			name:    "zero timeout",
			apps:    []App{withAfterTimeout(orderedApp("workers", "controller"), 0), orderedApp("controller")},
			wantErr: []string{"apps[0] (workers): promote.after_timeout: must be positive"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := File{Apps: tt.apps}.Catalog().Validate()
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

func TestPromoteAfterDefaults(t *testing.T) {
	t.Parallel()

	apps := File{Apps: []App{orderedApp("workers", "controller"), withAfterTimeout(orderedApp("jobs", "controller"), 10*time.Minute), orderedApp("controller")}}.Catalog().Apps
	if got := apps[0].Promote.AfterTimeout; got == nil || got.Std() != DefaultPromoteAfterTimeout {
		t.Errorf("after_timeout = %v, want %s", got, DefaultPromoteAfterTimeout)
	}
	if got := apps[1].Promote.AfterTimeoutOrDefault(); got != 10*time.Minute {
		t.Errorf("after_timeout = %s, want 10m", got)
	}
	if got := apps[2].Promote.AfterTimeout; got != nil {
		t.Errorf("after_timeout without after = %v, want unset", got)
	}
}
