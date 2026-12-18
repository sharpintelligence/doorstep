package deployable_test

import (
	"context"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deployable"
	"github.com/sharpintelligence/doorstep/internal/github"
)

type fixedBaseline struct{}

func (fixedBaseline) DeployBaseline(context.Context, core.Target) (core.Deployment, bool, error) {
	return core.Deployment{ID: 7, Commit: core.Commit{Repository: "acme/web", SHA: "base"}}, true, nil
}

func TestCheckNeverSkipsAChangeToMigrationPaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		files     []github.ChangedFile
		migration []string
		want      bool
	}{
		{name: "ignored files only", files: []github.ChangedFile{{Path: "docs/a.md"}}, migration: []string{"db/**"}, want: true},
		{name: "migration path that is also ignored", files: []github.ChangedFile{{Path: "db/migrations/README.md"}}, migration: []string{"db/**"}},
		{name: "ignored file beside a migration path", files: []github.ChangedFile{{Path: "docs/a.md"}, {Path: "db/notes.md"}}, migration: []string{"db/**"}},
		{name: "rename out of a migration path", files: []github.ChangedFile{{Path: "docs/old.md", PreviousPath: "db/old.md"}}, migration: []string{"db/**"}},
		{name: "rename out of a migration path into a deployable path", files: []github.ChangedFile{{Path: "main.go", PreviousPath: "db/old.md"}}, migration: []string{"db/**"}},
		{name: "migration path naming a directory", files: []github.ChangedFile{{Path: "db/notes.md"}}, migration: []string{"db"}},
		{name: "no migration paths", files: []github.ChangedFile{{Path: "db/notes.md"}}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, got := deployable.Check(t.Context(), deployable.Request{
				Target:         core.AppTarget("web"),
				Commit:         core.Commit{Repository: "acme/web", SHA: "head"},
				IgnorePaths:    []string{"**/*.md", "docs/**"},
				MigrationPaths: tt.migration,
				Baselines:      fixedBaseline{},
				Compare: func(context.Context, string, string, string) (github.FileComparison, error) {
					return github.FileComparison{Status: github.ComparisonAhead, Files: tt.files}, nil
				},
			})
			if got != tt.want {
				t.Errorf("skipped = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCheckWithoutIgnorePathsNeverSkips(t *testing.T) {
	t.Parallel()

	_, got := deployable.Check(t.Context(), deployable.Request{
		Target:         core.AppTarget("web"),
		Commit:         core.Commit{Repository: "acme/web", SHA: "head"},
		MigrationPaths: []string{"db/**"},
		Baselines:      fixedBaseline{},
		Compare: func(context.Context, string, string, string) (github.FileComparison, error) {
			return github.FileComparison{Status: github.ComparisonAhead, Files: []github.ChangedFile{{Path: "db/a.sql"}}}, nil
		},
	})
	if got {
		t.Error("skipped without ignore paths")
	}
}
