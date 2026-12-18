package deployable

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/pathglob"
)

var BuiltinIgnorePaths = []string{
	"**/*.md",
	"**/*.markdown",
	"docs/**",
	"LICENSE",
	"LICENSE.*",
	"NOTICE",
	"CODEOWNERS",
	".github/CODEOWNERS",
	".github/ISSUE_TEMPLATE/**",
	".github/PULL_REQUEST_TEMPLATE*",
	".gitignore",
	".gitattributes",
	".editorconfig",
}

type Baselines interface {
	DeployBaseline(ctx context.Context, t core.Target) (core.Deployment, bool, error)
}

type Compare func(ctx context.Context, repository, base, head string) (github.FileComparison, error)

type Request struct {
	Target         core.Target
	Commit         core.Commit
	IgnorePaths    []string
	MigrationPaths []string
	Baselines      Baselines
	Compare        Compare
	Logger         *slog.Logger
}

type Skip struct {
	Baseline core.Deployment
	Paths    []string
	Builtin  bool
}

func (s Skip) Files() int {
	return len(s.Paths)
}

func (s Skip) Reason() string {
	return Reason(s.Baseline.Number, s.Paths, s.Builtin)
}

func Check(ctx context.Context, r Request) (Skip, bool) {
	if len(r.IgnorePaths) == 0 {
		return Skip{}, false
	}
	log := r.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	baseline, found, err := r.Baselines.DeployBaseline(ctx, r.Target)
	if err != nil {
		log.WarnContext(ctx, "reading the deploy baseline failed; deploying", "error", err)
		return Skip{}, false
	}
	if !found || baseline.Commit.SHA == r.Commit.SHA || !strings.EqualFold(baseline.Commit.Repository, r.Commit.Repository) {
		return Skip{}, false
	}
	cmp, err := r.Compare(ctx, r.Commit.Repository, baseline.Commit.SHA, r.Commit.SHA)
	if err != nil {
		log.WarnContext(ctx, "comparing with the deploy baseline failed; deploying", "baseline", baseline.Commit.SHA, "error", err)
		return Skip{}, false
	}
	if cmp.Status != github.ComparisonAhead || cmp.Truncated || len(cmp.Files) == 0 {
		log.DebugContext(ctx, "deploying: the change since the deploy baseline cannot be skipped",
			"baseline", baseline.Commit.SHA, "comparison", string(cmp.Status), "files", len(cmp.Files), "truncated", cmp.Truncated)
		return Skip{}, false
	}
	if touchesAny(r.MigrationPaths, cmp.Files) || !onlyIgnored(r.IgnorePaths, cmp.Files) {
		return Skip{}, false
	}
	paths := make([]string, 0, len(cmp.Files))
	for _, f := range cmp.Files {
		paths = append(paths, f.Path)
	}
	builtin := containsAll(r.IgnorePaths, BuiltinIgnorePaths) && onlyIgnored(BuiltinIgnorePaths, cmp.Files)
	return Skip{Baseline: baseline, Paths: paths, Builtin: builtin}, true
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

func touchesAny(patterns []string, files []github.ChangedFile) bool {
	for _, f := range files {
		if pathglob.MatchAny(patterns, f.Path) || (f.PreviousPath != "" && pathglob.MatchAny(patterns, f.PreviousPath)) {
			return true
		}
	}
	return false
}

func onlyIgnored(patterns []string, files []github.ChangedFile) bool {
	for _, f := range files {
		if !pathglob.MatchAny(patterns, f.Path) || (f.PreviousPath != "" && !pathglob.MatchAny(patterns, f.PreviousPath)) {
			return false
		}
	}
	return true
}
