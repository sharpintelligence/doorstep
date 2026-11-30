package intake

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/pathglob"
)

type skipDecision struct {
	baseline string
	files    int
}

func (d skipDecision) reason() string {
	return core.CleanSkipReason(fmt.Sprintf("only ignored paths changed since %s (%d files)", shortSHA(d.baseline), d.files))
}

type filesRead struct {
	comparison github.FileComparison
	err        error
}

type changeReader struct {
	source ChangeSource
	reads  map[rangeKey]filesRead
}

func newChangeReader(source ChangeSource) *changeReader {
	return &changeReader{source: source, reads: map[rangeKey]filesRead{}}
}

func (r *changeReader) files(ctx context.Context, repository, base, head string) filesRead {
	key := rangeKey{strings.ToLower(repository), base, head}
	if read, ok := r.reads[key]; ok {
		return read
	}
	comparison, err := r.source.CompareFiles(ctx, repository, base, head)
	read := filesRead{comparison: comparison}
	if err != nil {
		read = filesRead{err: fmt.Errorf("compare %s...%s in %s: %w", base, head, repository, err)}
	}
	r.reads[key] = read
	return read
}

func (s *Service) skipCheck(ctx context.Context, reader *changeReader, app App, commit core.Commit, log *slog.Logger) *skipDecision {
	if len(app.IgnorePaths) == 0 {
		return nil
	}
	baseline, found, err := s.baselines.DeployBaseline(ctx, app.Target)
	if err != nil {
		log.WarnContext(ctx, "reading the deploy baseline failed; deploying", "error", err)
		return nil
	}
	if !found || baseline.SHA == commit.SHA || !strings.EqualFold(baseline.Repository, commit.Repository) {
		return nil
	}
	read := reader.files(ctx, commit.Repository, baseline.SHA, commit.SHA)
	if read.err != nil {
		log.WarnContext(ctx, "comparing with the deploy baseline failed; deploying", "baseline", baseline.SHA, "error", read.err)
		return nil
	}
	cmp := read.comparison
	if cmp.Status != github.ComparisonAhead || cmp.Truncated || len(cmp.Files) == 0 {
		log.DebugContext(ctx, "deploying: the change since the deploy baseline cannot be skipped",
			"baseline", baseline.SHA, "comparison", string(cmp.Status), "files", len(cmp.Files), "truncated", cmp.Truncated)
		return nil
	}
	for _, f := range cmp.Files {
		if !pathglob.MatchAny(app.IgnorePaths, f.Path) || (f.PreviousPath != "" && !pathglob.MatchAny(app.IgnorePaths, f.PreviousPath)) {
			return nil
		}
	}
	return &skipDecision{baseline: baseline.SHA, files: len(cmp.Files)}
}
