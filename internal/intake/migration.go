package intake

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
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
	reason := "carries the flag of unreleased " + noun + strings.Join(ids, ", ")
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

func tooManyAppCommits(total int) string {
	return strconv.Itoa(total) + " commits changed the app since the last release, too many to inspect"
}

func pathReasons(app App, base string, cmp github.FileComparison) []string {
	switch cmp.Status {
	case github.ComparisonBehind, github.ComparisonIdentical:
		return nil
	case github.ComparisonAhead, github.ComparisonDiverged:
	}
	if cmp.Truncated {
		return []string{"at least " + strconv.Itoa(len(cmp.Files)) + " files changed since " + shortSHA(base) + ", too many to inspect"}
	}
	flagged := func(path string) bool {
		return path != "" && app.runs(path) && pathglob.MatchAny(app.Migrations.Paths, path)
	}
	var reasons []string
	for _, f := range cmp.Files {
		switch {
		case flagged(f.Path):
			reasons = append(reasons, "changed "+f.Path)
		case flagged(f.PreviousPath):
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

type commitFilesRead struct {
	changes github.CommitChanges
	err     error
}

type pathKey struct {
	repository string
	ref        string
	path       string
}

type migrationReader struct {
	source  MigrationSource
	changes *changeReader
	ranges  map[rangeKey]rangeRead
	pulls   map[commitKey]pullsRead
	commits map[commitKey]rangeRead
	files   map[commitKey]commitFilesRead
	paths   map[pathKey]rangeRead
}

func newMigrationReader(source MigrationSource, changes *changeReader) *migrationReader {
	return &migrationReader{
		source:  source,
		changes: changes,
		ranges:  map[rangeKey]rangeRead{},
		pulls:   map[commitKey]pullsRead{},
		commits: map[commitKey]rangeRead{},
		files:   map[commitKey]commitFilesRead{},
		paths:   map[pathKey]rangeRead{},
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
	var commits []string
	if app.Migrations.readsCommits() {
		if commits, err = commitMigrations(ctx, reader, app, commit, base); err != nil {
			return MigrationFlag{}, err
		}
	}
	var paths []string
	if len(app.Migrations.Paths) > 0 {
		if paths, err = changedMigrationPaths(ctx, reader, app, commit, base, comparable); err != nil {
			return MigrationFlag{}, err
		}
	}
	return flagFor(append(paths, commits...)), nil
}

func changedMigrationPaths(ctx context.Context, reader *migrationReader, app App, commit core.Commit, base string, comparable bool) ([]string, error) {
	switch {
	case !comparable:
		return []string{"no earlier deploy from " + commit.Repository + " to compare changed files with"}, nil
	case base == "":
		return nil, nil
	}
	cmp, err := reader.changes.files(ctx, commit.Repository, base, commit.SHA)
	switch {
	case errors.Is(err, github.ErrCommitNotFound), errors.Is(err, github.ErrInvalidCommitSHA):
		return []string{"changed files since " + shortSHA(base) + " unreadable"}, nil
	case err != nil:
		return nil, err
	}
	return pathReasons(app, base, cmp), nil
}

func commitMigrations(ctx context.Context, reader *migrationReader, app App, commit core.Commit, base string) ([]string, error) {
	var read rangeRead
	if app.Promoted {
		read = reader.appCommitsSince(ctx, app, commit.Repository, base, commit.SHA)
	} else {
		read = reader.commitsSince(ctx, commit.Repository, base, commit.SHA)
	}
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
	commits := read.commits
	if app.Promoted {
		var err error
		if commits, err = promotedCommits(ctx, reader, app, commit.Repository, commits, pulls); err != nil {
			return nil, err
		}
	}
	return commitReasons(*app.Migrations, app.Branch, commits, pulls), nil
}

func promotedCommits(ctx context.Context, reader *migrationReader, app App, repository string, commits []github.CommitInfo, pulls map[string][]github.CommitPullRequest) ([]github.CommitInfo, error) {
	var kept []github.CommitInfo
	for _, c := range commits {
		if len(commitReasons(*app.Migrations, app.Branch, []github.CommitInfo{c}, pulls)) == 0 {
			continue
		}
		touches, err := reader.touches(ctx, app, repository, c.SHA)
		if err != nil {
			return nil, err
		}
		if touches {
			kept = append(kept, c)
		}
	}
	return kept, nil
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

func (r *migrationReader) appCommitsSince(ctx context.Context, app App, repository, base, head string) rangeRead {
	if base == "" {
		return r.headOnly(ctx, repository, head)
	}
	seen := map[string]bool{}
	var commits []github.CommitInfo
	for _, dir := range app.PromotePaths {
		since := r.pathCommits(ctx, repository, head, dir)
		if since.err != nil {
			return since
		}
		before := r.pathCommits(ctx, repository, base, dir)
		switch {
		case errors.Is(before.err, github.ErrCommitNotFound), errors.Is(before.err, github.ErrInvalidCommitSHA):
			return r.headOnly(ctx, repository, head)
		case before.err != nil:
			return before
		}
		released := make(map[string]bool, len(before.commits))
		for _, c := range before.commits {
			released[c.SHA] = true
		}
		var fresh []github.CommitInfo
		for _, c := range since.commits {
			if !released[c.SHA] {
				fresh = append(fresh, c)
			}
		}
		if len(since.commits) == github.MaxPathCommits && len(fresh) == len(since.commits) {
			return rangeRead{reason: "at least " + strconv.Itoa(len(fresh)) + " commits changed " + dir + " since the last release, too many to inspect"}
		}
		for _, c := range slices.Backward(fresh) {
			if !seen[c.SHA] {
				seen[c.SHA] = true
				commits = append(commits, c)
			}
		}
	}
	if len(commits) > MaxMigrationRange {
		return rangeRead{reason: tooManyAppCommits(len(commits))}
	}
	return rangeRead{commits: commits}
}

func (r *migrationReader) pathCommits(ctx context.Context, repository, ref, path string) rangeRead {
	key := pathKey{strings.ToLower(repository), ref, path}
	if read, ok := r.paths[key]; ok {
		return read
	}
	commits, err := r.source.PathCommits(ctx, repository, ref, path, github.MaxPathCommits)
	read := rangeRead{commits: commits}
	if err != nil {
		read = rangeRead{err: fmt.Errorf("list the commits that changed %s on %s in %s: %w", path, ref, repository, err)}
	}
	r.paths[key] = read
	return read
}

func (r *migrationReader) readRange(ctx context.Context, repository, base, head string) rangeRead {
	commits, err := r.source.Range(ctx, repository, base, head, MaxMigrationRange)
	switch {
	case errors.Is(err, github.ErrCommitNotFound):
		r.changes.seed(repository, base, head, filesRead{err: err})
		return r.headOnly(ctx, repository, head)
	case err != nil:
		return rangeRead{err: fmt.Errorf("compare %s...%s in %s: %w", base, head, repository, err)}
	}
	r.changes.seed(repository, base, head, filesRead{comparison: commits.Changes()})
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

func (r *migrationReader) touches(ctx context.Context, app App, repository, sha string) (bool, error) {
	key := commitKey{strings.ToLower(repository), sha}
	read, ok := r.files[key]
	if !ok {
		changes, err := r.source.CommitFiles(ctx, repository, sha)
		read = commitFilesRead{changes: changes}
		if err != nil {
			read = commitFilesRead{err: err}
		}
		r.files[key] = read
	}
	switch {
	case errors.Is(read.err, github.ErrCommitNotFound), errors.Is(read.err, github.ErrInvalidCommitSHA):
		return true, nil
	case read.err != nil:
		return false, fmt.Errorf("read the files of %s in %s: %w", sha, repository, read.err)
	case read.changes.Truncated:
		return true, nil
	}
	for _, f := range read.changes.Files {
		if app.changes(f.Path) || app.changes(f.PreviousPath) {
			return true, nil
		}
	}
	return false, nil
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
