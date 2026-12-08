package intake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

func (s *Service) Inspect(ctx context.Context, t core.Target, commit core.Commit) (MigrationFlag, core.Change, error) {
	app, ok := s.targets[t]
	if !ok {
		return MigrationFlag{}, core.Change{}, fmt.Errorf("inspect release: intake does not follow %s", t)
	}
	reader := newMigrationReader(s.migrations, newChangeReader(s.changes))
	var flag MigrationFlag
	if app.Migrations != nil {
		var err error
		if flag, err = s.migration(ctx, reader, app, commit); err != nil {
			return MigrationFlag{}, core.Change{}, err
		}
	}
	return flag, s.describe(ctx, reader, app, commit, s.logger), nil
}

func (s *Service) describe(ctx context.Context, reader *migrationReader, app App, commit core.Commit, log *slog.Logger) core.Change {
	change, err := reader.describe(ctx, app.Branch, commit)
	if err != nil {
		log.WarnContext(ctx, "reading what the commit changes failed; the deployment shows only its hash",
			"app", app.Target.String(), "sha", commit.SHA, "error", err)
	}
	return change
}

func (r *migrationReader) describe(ctx context.Context, branch string, commit core.Commit) (core.Change, error) {
	if r.source == nil {
		return core.Change{}, nil
	}
	var (
		errs   []error
		number int
		title  string
	)
	pulls := r.pullRequests(ctx, commit.Repository, commit.SHA)
	errs = append(errs, pulls.err)
	if pr, ok := mergedInto(pulls.pulls, branch, commit.SHA); ok {
		number, title = pr.Number, pr.Title
	}
	message, known := r.message(commit)
	if !known && number == 0 {
		read := r.headOnly(ctx, commit.Repository, commit.SHA)
		errs = append(errs, read.err)
		if read.err == nil {
			message = read.commits[0].Message
		}
	}
	return core.NewChange(message, number, title), errors.Join(errs...)
}

func (r *migrationReader) message(commit core.Commit) (string, bool) {
	repository := strings.ToLower(commit.Repository)
	reads := []rangeRead{r.commits[commitKey{repository, commit.SHA}]}
	for key, read := range r.ranges {
		if key.repository == repository && key.head == commit.SHA {
			reads = append(reads, read)
		}
	}
	for key, read := range r.paths {
		if key.repository == repository && key.ref == commit.SHA {
			reads = append(reads, read)
		}
	}
	for _, read := range reads {
		for _, c := range read.commits {
			if c.SHA == commit.SHA {
				return c.Message, true
			}
		}
	}
	return "", false
}

func mergedInto(pulls []github.CommitPullRequest, branch, sha string) (github.CommitPullRequest, bool) {
	var found *github.CommitPullRequest
	for i, pr := range pulls {
		switch {
		case !pr.Merged || pr.BaseRef != branch:
		case strings.EqualFold(pr.MergeCommitSHA, sha):
			return pr, true
		case found == nil:
			found = &pulls[i]
		}
	}
	if found == nil {
		return github.CommitPullRequest{}, false
	}
	return *found, true
}
