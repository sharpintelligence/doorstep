package intake

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deployable"
	"github.com/sharpintelligence/doorstep/internal/github"
)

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

func (r *changeReader) files(ctx context.Context, repository, base, head string) (github.FileComparison, error) {
	key := rangeKey{strings.ToLower(repository), base, head}
	if read, ok := r.reads[key]; ok {
		return read.comparison, read.err
	}
	comparison, err := r.source.CompareFiles(ctx, repository, base, head)
	read := filesRead{comparison: comparison}
	if err != nil {
		read = filesRead{err: fmt.Errorf("compare %s...%s in %s: %w", base, head, repository, err)}
	}
	r.reads[key] = read
	return read.comparison, read.err
}

func (r *changeReader) seed(repository, base, head string, read filesRead) {
	key := rangeKey{strings.ToLower(repository), base, head}
	if _, ok := r.reads[key]; !ok {
		r.reads[key] = read
	}
}

func (s *Service) skipCheck(ctx context.Context, reader *changeReader, app App, commit core.Commit, log *slog.Logger) *deployable.Skip {
	skip, ok := deployable.Check(ctx, deployable.Request{
		Target:         app.Target,
		Commit:         commit,
		IgnorePaths:    app.IgnorePaths,
		MigrationPaths: migrationPaths(app),
		Baselines:      s.baselines,
		Compare:        reader.files,
		Logger:         log,
	})
	if !ok {
		return nil
	}
	return &skip
}

func migrationPaths(app App) []string {
	if app.Migrations == nil {
		return nil
	}
	return app.Migrations.Paths
}
