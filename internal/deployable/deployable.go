package deployable

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/pathglob"
)

const shortSHALength = 7

type Baselines interface {
	DeployBaseline(ctx context.Context, t core.Target) (core.Deployment, bool, error)
}

type Compare func(ctx context.Context, repository, base, head string) (github.FileComparison, error)

type Request struct {
	Target      core.Target
	Commit      core.Commit
	IgnorePaths []string
	Baselines   Baselines
	Compare     Compare
	Logger      *slog.Logger
}

type Skip struct {
	Baseline core.Deployment
	Files    int
}

func (s Skip) Reason() string {
	return core.CleanSkipReason(fmt.Sprintf("only ignored paths changed since %s (%d files)", shortSHA(s.Baseline.Commit.SHA), s.Files))
}

func shortSHA(sha string) string {
	return sha[:min(len(sha), shortSHALength)]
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
	if !onlyIgnored(r.IgnorePaths, cmp.Files) {
		return Skip{}, false
	}
	return Skip{Baseline: baseline, Files: len(cmp.Files)}, true
}

func onlyIgnored(patterns []string, files []github.ChangedFile) bool {
	for _, f := range files {
		if !pathglob.MatchAny(patterns, f.Path) || (f.PreviousPath != "" && !pathglob.MatchAny(patterns, f.PreviousPath)) {
			return false
		}
	}
	return true
}
