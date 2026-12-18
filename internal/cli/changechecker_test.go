package cli

import (
	"context"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

type releasedBaseline struct{}

func (releasedBaseline) DeployBaseline(context.Context, core.Target) (core.Deployment, bool, error) {
	return core.Deployment{ID: 7, Commit: core.Commit{Repository: "acme/web", SHA: "base"}}, true, nil
}

func TestChangeCheckerNeverSkipsAMigrationPathThatIsAlsoIgnored(t *testing.T) {
	t.Parallel()

	apps := catalogApps{"web": appWiring{app: config.App{
		Name:       "web",
		Source:     config.Source{IgnorePaths: []string{"db/**/*.md"}},
		Migrations: &config.Migrations{Paths: []string{"db/migrations/**"}},
	}}}
	checker := changeChecker{
		baselines:      releasedBaseline{},
		ignorePaths:    apps.IgnorePaths,
		migrationPaths: apps.MigrationPaths,
		compare: func(context.Context, string, string, string) (github.FileComparison, error) {
			return github.FileComparison{Status: github.ComparisonAhead, Files: []github.ChangedFile{{Path: "db/migrations/notes.md"}}}, nil
		},
	}
	d := core.Deployment{Target: core.AppTarget("web"), Image: core.ImageRef{Repository: "ghcr.io/acme/web", Tag: "head"}, Commit: core.Commit{Repository: "acme/web", SHA: "head"}}

	if _, skipped := checker.NothingDeployable(t.Context(), d, nil); skipped {
		t.Fatal("skipped a commit that changes a migration path")
	}

	checker.migrationPaths = func(core.Target) []string { return nil }
	if _, skipped := checker.NothingDeployable(t.Context(), d, nil); !skipped {
		t.Fatal("control: want the same change skipped without migration paths")
	}
}
