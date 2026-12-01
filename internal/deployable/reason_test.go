package deployable

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

func TestReason(t *testing.T) {
	t.Parallel()

	many := make([]string, 51)
	for i := range many {
		many[i] = fmt.Sprintf("docs/page-%d.md", i)
	}
	long := "docs/" + strings.Repeat("deeply-nested/", 12) + "README.md"

	tests := []struct {
		name    string
		paths   []string
		builtin bool
		want    string
	}{
		{
			name:    "one file",
			paths:   []string{"README.md"},
			builtin: true,
			want:    "No code changes since #41, which is already running. 1 file changed: README.md.",
		},
		{
			name:    "three files",
			paths:   []string{"README.md", "docs/setup.md", ".gitignore"},
			builtin: true,
			want:    "No code changes since #41, which is already running. 3 files changed: README.md, docs/setup.md, .gitignore.",
		},
		{
			name:    "51 files with the built-in patterns",
			paths:   many,
			builtin: true,
			want:    "No code changes since #41, which is already running. 51 files changed, all docs or repository files (Markdown, docs/, licence, .gitignore).",
		},
		{
			name:  "51 files with custom patterns",
			paths: many,
			want:  "No code changes since #41, which is already running. 51 files changed, all matching the app's ignore_paths.",
		},
		{
			name:    "long paths are shortened to their names",
			paths:   []string{long, long, "NOTICE"},
			builtin: true,
			want:    "No code changes since #41, which is already running. 3 files changed: .../README.md, .../README.md, NOTICE.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := Reason(41, tt.paths, tt.builtin)
			if got != tt.want {
				t.Errorf("Reason() =\n%q\nwant\n%q", got, tt.want)
			}
			if n := len([]rune(got)); n > core.MaxSkipReasonLength {
				t.Errorf("Reason() is %d characters, more than %d", n, core.MaxSkipReasonLength)
			}
		})
	}
}

func TestReasonFallsBackToASummaryWhenNamesDoNotFit(t *testing.T) {
	t.Parallel()

	name := strings.Repeat("x", 80) + ".md"
	got := Reason(41, []string{name, name, name}, true)
	want := "No code changes since #41, which is already running. 3 files changed, all docs or repository files (Markdown, docs/, licence, .gitignore)."
	if got != want {
		t.Errorf("Reason() = %q, want %q", got, want)
	}
}

func TestLegacyReason(t *testing.T) {
	t.Parallel()

	id := core.DeploymentID(6)
	tests := []struct {
		name     string
		baseline *core.DeploymentID
		files    int
		want     string
	}{
		{name: "matched baseline", baseline: &id, files: 51, want: "No code changes since #6, which is already running. 51 files changed."},
		{name: "one file", baseline: &id, files: 1, want: "No code changes since #6, which is already running. 1 file changed."},
		{name: "unmatched baseline", files: 3, want: "No code changes since the running version. 3 files changed."},
		{name: "no file count", baseline: &id, want: "No code changes since #6, which is already running."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := LegacyReason(tt.baseline, tt.files); got != tt.want {
				t.Errorf("LegacyReason() = %q, want %q", got, tt.want)
			}
		})
	}
}

type oneBaseline struct{ d core.Deployment }

func (b oneBaseline) DeployBaseline(context.Context, core.Target) (core.Deployment, bool, error) {
	return b.d, true, nil
}

func TestCheckDescribesWhichPatternsMatched(t *testing.T) {
	t.Parallel()

	baseline := core.Deployment{ID: 41, Commit: core.Commit{Repository: "acme/blog", SHA: strings.Repeat("a", 40)}}
	head := core.Commit{Repository: "acme/blog", SHA: strings.Repeat("b", 40)}
	compare := func(paths ...string) Compare {
		return func(context.Context, string, string, string) (github.FileComparison, error) {
			files := make([]github.ChangedFile, len(paths))
			for i, p := range paths {
				files[i] = github.ChangedFile{Path: p}
			}
			return github.FileComparison{Status: github.ComparisonAhead, Files: files}, nil
		}
	}
	withExtra := append(append([]string(nil), BuiltinIgnorePaths...), "examples/**")
	tests := []struct {
		name        string
		ignorePaths []string
		paths       []string
		wantBuiltin bool
	}{
		{name: "defaults", ignorePaths: BuiltinIgnorePaths, paths: []string{"README.md"}, wantBuiltin: true},
		{name: "defaults plus an extra pattern that matched", ignorePaths: withExtra, paths: []string{"README.md", "examples/a.yaml"}},
		{name: "defaults plus an extra pattern that did not match", ignorePaths: withExtra, paths: []string{"docs/a.md"}, wantBuiltin: true},
		{name: "defaults off", ignorePaths: []string{"**/*.md"}, paths: []string{"README.md"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			skip, ok := Check(t.Context(), Request{
				Target:      core.AppTarget("blog"),
				Commit:      head,
				IgnorePaths: tt.ignorePaths,
				Baselines:   oneBaseline{baseline},
				Compare:     compare(tt.paths...),
			})
			if !ok {
				t.Fatal("Check() did not skip")
			}
			if skip.Builtin != tt.wantBuiltin || skip.Files() != len(tt.paths) || skip.Baseline.ID != 41 {
				t.Errorf("skip = %+v, want builtin %v", skip, tt.wantBuiltin)
			}
		})
	}
}
