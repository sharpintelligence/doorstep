package intake

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/pathglob"
)

const (
	MaxMigrationRange  = 50
	maxMigrationLabels = 10
	maxMigrationPaths  = 50
	maxReasonsListed   = 3
	shortSHALength     = 7
)

var trailerPattern = regexp.MustCompile(`(?im)^[ \t*>-]*doorstep-migration[ \t]*:[ \t]*(true|yes)[ \t.\r]*$`)

type MigrationPolicy struct {
	Labels  []string
	Trailer bool
	Paths   []string
}

func (p MigrationPolicy) validate() error {
	var errs []error
	if len(p.Labels) == 0 && !p.Trailer && len(p.Paths) == 0 {
		errs = append(errs, errors.New("migration policy needs at least one label, path or the trailer"))
	}
	if len(p.Labels) > maxMigrationLabels {
		errs = append(errs, fmt.Errorf("migration policy has %d labels, more than %d", len(p.Labels), maxMigrationLabels))
	}
	for i, label := range p.Labels {
		if strings.TrimSpace(label) == "" {
			errs = append(errs, fmt.Errorf("migration label %d must not be empty", i))
		}
	}
	if len(p.Paths) > maxMigrationPaths {
		errs = append(errs, fmt.Errorf("migration policy has %d paths, more than %d", len(p.Paths), maxMigrationPaths))
	}
	for i, path := range p.Paths {
		if err := pathglob.Validate(path); err != nil {
			errs = append(errs, fmt.Errorf("migration path %d: %w", i, err))
		}
	}
	return errors.Join(errs...)
}

func (p MigrationPolicy) clone() *MigrationPolicy {
	p.Labels = append([]string(nil), p.Labels...)
	p.Paths = append([]string(nil), p.Paths...)
	return &p
}

func (p MigrationPolicy) readsCommits() bool {
	return p.Trailer || len(p.Labels) > 0
}

func (p MigrationPolicy) label(labels []string) (string, bool) {
	for _, have := range labels {
		for _, want := range p.Labels {
			if strings.EqualFold(have, want) {
				return have, true
			}
		}
	}
	return "", false
}

type MigrationFlag struct {
	Flagged bool
	Reason  string
}

func (f MigrationFlag) carrying(unreleased []core.DeploymentID) MigrationFlag {
	if len(unreleased) == 0 {
		return f
	}
	ids := make([]string, 0, min(len(unreleased), maxReasonsListed))
	for _, id := range unreleased[:min(len(unreleased), maxReasonsListed)] {
		ids = append(ids, strconv.FormatInt(int64(id), 10))
	}
	noun := "deployment "
	if len(unreleased) > 1 {
		noun = "deployments "
	}
	reason := "unreleased migration in " + noun + strings.Join(ids, ", ")
	if extra := len(unreleased) - maxReasonsListed; extra > 0 {
		reason += " +" + strconv.Itoa(extra) + " more"
	}
	if f.Reason != "" {
		reason += "; " + f.Reason
	}
	return MigrationFlag{Flagged: true, Reason: core.CleanMigrationReason(reason)}
}

func HasMigrationTrailer(message string) bool {
	return trailerPattern.MatchString(message)
}

func commitReasons(policy MigrationPolicy, branch string, commits []github.CommitInfo, pulls map[string][]github.CommitPullRequest) []string {
	var reasons []string
	for _, c := range commits {
		for _, pr := range pulls[c.SHA] {
			if !pr.Merged || pr.BaseRef != branch {
				continue
			}
			if label, ok := policy.label(pr.Labels); ok {
				reasons = append(reasons, "label "+label+" on #"+strconv.Itoa(pr.Number)+" ("+shortSHA(c.SHA)+")")
			}
		}
		if policy.Trailer && HasMigrationTrailer(c.Message) {
			reasons = append(reasons, "trailer Doorstep-Migration in "+shortSHA(c.SHA))
		}
	}
	return reasons
}

func flagFor(reasons []string) MigrationFlag {
	if len(reasons) == 0 {
		return MigrationFlag{}
	}
	reason := strings.Join(reasons[:min(len(reasons), maxReasonsListed)], "; ")
	if extra := len(reasons) - maxReasonsListed; extra > 0 {
		reason += "; +" + strconv.Itoa(extra) + " more"
	}
	return MigrationFlag{Flagged: true, Reason: core.CleanMigrationReason(reason)}
}

func tooManyCommits(total int) string {
	return strconv.Itoa(total) + " commits since the last release, too many to inspect"
}

func pathReasons(patterns []string, base string, cmp github.FileComparison) []string {
	switch cmp.Status {
	case github.ComparisonBehind, github.ComparisonIdentical:
		return nil
	case github.ComparisonAhead, github.ComparisonDiverged:
	}
	if cmp.Truncated {
		return []string{"at least " + strconv.Itoa(len(cmp.Files)) + " files changed since " + shortSHA(base) + ", too many to inspect"}
	}
	var reasons []string
	for _, f := range cmp.Files {
		switch {
		case pathglob.MatchAny(patterns, f.Path):
			reasons = append(reasons, "changed "+f.Path)
		case f.PreviousPath != "" && pathglob.MatchAny(patterns, f.PreviousPath):
			reasons = append(reasons, "changed "+f.PreviousPath)
		}
	}
	return reasons
}

func shortSHA(sha string) string {
	return sha[:min(len(sha), shortSHALength)]
}

type rangeKey struct {
	repository string
	base       string
	head       string
}

type commitKey struct {
	repository string
	sha        string
}

type rangeRead struct {
	commits []github.CommitInfo
	reason  string
	err     error
}

type pullsRead struct {
	pulls []github.CommitPullRequest
	err   error
}

type migrationReader struct {
	source  MigrationSource
	changes *changeReader
	ranges  map[rangeKey]rangeRead
	pulls   map[commitKey]pullsRead
	commits map[commitKey]rangeRead
}

func newMigrationReader(source MigrationSource, changes *changeReader) *migrationReader {
	return &migrationReader{
		source:  source,
		changes: changes,
		ranges:  map[rangeKey]rangeRead{},
		pulls:   map[commitKey]pullsRead{},
		commits: map[commitKey]rangeRead{},
	}
}

func (s *Service) migration(ctx context.Context, reader *migrationReader, app App, commit core.Commit) (MigrationFlag, error) {
	unreleased, err := s.baselines.UnreleasedMigrations(ctx, app.Target)
	if err != nil {
		return MigrationFlag{}, fmt.Errorf("read the unreleased migrations of %s: %w", app.Target, err)
	}
	flag, err := s.detect(ctx, reader, app, commit)
	if err != nil {
		return MigrationFlag{}, err
	}
	return flag.carrying(unreleased), nil
}

func (s *Service) detect(ctx context.Context, reader *migrationReader, app App, commit core.Commit) (MigrationFlag, error) {
	baseline, found, err := s.baselines.LastDeployCommit(ctx, app.Target)
	if err != nil {
		return MigrationFlag{}, fmt.Errorf("read the last enqueued deploy of %s: %w", app.Target, err)
	}
	comparable := found && strings.EqualFold(baseline.Repository, commit.Repository)
	var base string
	if comparable && baseline.SHA != commit.SHA {
		base = baseline.SHA
	}
	var reasons []string
	if len(app.Migrations.Paths) > 0 {
		paths, err := s.changedMigrationPaths(ctx, reader, app, commit, base, comparable)
		if err != nil {
			return MigrationFlag{}, err
		}
		reasons = append(reasons, paths...)
	}
	if app.Migrations.readsCommits() {
		commits, err := s.commitMigrations(ctx, reader, app, commit, base)
		if err != nil {
			return MigrationFlag{}, err
		}
		reasons = append(reasons, commits...)
	}
	return flagFor(reasons), nil
}

func (s *Service) changedMigrationPaths(ctx context.Context, reader *migrationReader, app App, commit core.Commit, base string, comparable bool) ([]string, error) {
	switch {
	case !comparable:
		return []string{"no earlier deploy from " + commit.Repository + " to compare changed files with"}, nil
	case base == "":
		return nil, nil
	}
	cmp, err := reader.changes.files(ctx, commit.Repository, base, commit.SHA)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		s.logger.WarnContext(ctx, "reading the changed files failed; flagging the release as a migration",
			"app", app.Target.String(), "repository", commit.Repository, "base", base, "sha", commit.SHA, "error", err)
		return []string{"changed files since " + shortSHA(base) + " unreadable"}, nil
	}
	return pathReasons(app.Migrations.Paths, base, cmp), nil
}

func (s *Service) commitMigrations(ctx context.Context, reader *migrationReader, app App, commit core.Commit, base string) ([]string, error) {
	read := reader.commitsSince(ctx, commit.Repository, base, commit.SHA)
	if read.err != nil {
		return nil, read.err
	}
	if read.reason != "" {
		return []string{read.reason}, nil
	}
	pulls := map[string][]github.CommitPullRequest{}
	if len(app.Migrations.Labels) > 0 {
		for _, c := range read.commits {
			p := reader.pullRequests(ctx, commit.Repository, c.SHA)
			if p.err != nil {
				return nil, p.err
			}
			pulls[c.SHA] = p.pulls
		}
	}
	return commitReasons(*app.Migrations, app.Branch, read.commits, pulls), nil
}

func (r *migrationReader) commitsSince(ctx context.Context, repository, base, head string) rangeRead {
	if base == "" {
		return r.headOnly(ctx, repository, head)
	}
	key := rangeKey{strings.ToLower(repository), base, head}
	if read, ok := r.ranges[key]; ok {
		return read
	}
	read := r.readRange(ctx, repository, base, head)
	r.ranges[key] = read
	return read
}

func (r *migrationReader) readRange(ctx context.Context, repository, base, head string) rangeRead {
	commits, err := r.source.Range(ctx, repository, base, head, MaxMigrationRange)
	switch {
	case errors.Is(err, github.ErrCommitNotFound):
		return r.headOnly(ctx, repository, head)
	case err != nil:
		return rangeRead{err: fmt.Errorf("compare %s...%s in %s: %w", base, head, repository, err)}
	}
	switch commits.Status {
	case github.ComparisonBehind, github.ComparisonIdentical:
		return r.headOnly(ctx, repository, head)
	case github.ComparisonAhead, github.ComparisonDiverged:
	}
	if commits.Total > MaxMigrationRange {
		return rangeRead{reason: tooManyCommits(commits.Total)}
	}
	if len(commits.Commits) == 0 {
		return r.headOnly(ctx, repository, head)
	}
	return rangeRead{commits: commits.Commits}
}

func (r *migrationReader) headOnly(ctx context.Context, repository, head string) rangeRead {
	key := commitKey{strings.ToLower(repository), head}
	if read, ok := r.commits[key]; ok {
		return read
	}
	c, err := r.source.Commit(ctx, repository, head)
	read := rangeRead{commits: []github.CommitInfo{c}}
	if err != nil {
		read = rangeRead{err: fmt.Errorf("read commit %s in %s: %w", head, repository, err)}
	}
	r.commits[key] = read
	return read
}

func (r *migrationReader) pullRequests(ctx context.Context, repository, sha string) pullsRead {
	key := commitKey{strings.ToLower(repository), sha}
	if read, ok := r.pulls[key]; ok {
		return read
	}
	pulls, err := r.source.PullRequests(ctx, repository, sha)
	read := pullsRead{pulls: pulls}
	if err != nil {
		read = pullsRead{err: fmt.Errorf("read pull requests of %s in %s: %w", sha, repository, err)}
	}
	r.pulls[key] = read
	return read
}

func (s *Service) MigrationFlag(ctx context.Context, t core.Target, commit core.Commit) (MigrationFlag, error) {
	app, ok := s.targets[t]
	if !ok {
		return MigrationFlag{}, fmt.Errorf("migration flag: intake does not follow %s", t)
	}
	if app.Migrations == nil {
		return MigrationFlag{}, nil
	}
	return s.migration(ctx, newMigrationReader(s.migrations, newChangeReader(s.changes)), app, commit)
}
