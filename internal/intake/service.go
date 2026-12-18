package intake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deployable"
	"github.com/sharpintelligence/doorstep/internal/github"
)

var zeroSHA = strings.Repeat("0", 40)

type Options struct {
	Apps        []App
	Commits     Commits
	Checks      CheckSource
	Branches    Branches
	Migrations  MigrationSource
	Changes     ChangeSource
	Baselines   Baselines
	Candidates  Candidates
	Deployments Deployments
	Observer    Observer
	Logger      *slog.Logger
	Now         func() time.Time
}

type Push struct {
	Repository string
	Branch     string
	SHA        string
	Source     core.Source
	PushedBy   string
}

type Result struct {
	Commit   core.TrackedCommit
	Enqueued bool
	Skipped  bool
	Blocked  *core.Block
}

type Service struct {
	apps        []App
	targets     map[core.Target]App
	followed    []core.FollowedBranch
	commits     Commits
	checks      CheckSource
	branches    Branches
	migrations  MigrationSource
	changes     ChangeSource
	baselines   Baselines
	candidates  Candidates
	deployments Deployments
	observer    Observer
	logger      *slog.Logger
	now         func() time.Time
}

var errMigrationsUnread = errors.New("migration flags were not read for this evaluation")

func New(opts Options) (*Service, error) {
	if opts.Commits == nil {
		return nil, errors.New("intake: commits store is required")
	}
	if opts.Checks == nil {
		return nil, errors.New("intake: check source is required")
	}
	if opts.Branches == nil {
		return nil, errors.New("intake: branch source is required")
	}
	s := &Service{
		targets:     make(map[core.Target]App, len(opts.Apps)),
		commits:     opts.Commits,
		checks:      opts.Checks,
		branches:    opts.Branches,
		migrations:  opts.Migrations,
		changes:     opts.Changes,
		baselines:   opts.Baselines,
		candidates:  opts.Candidates,
		deployments: opts.Deployments,
		observer:    opts.Observer,
		logger:      opts.Logger,
		now:         opts.Now,
	}
	if s.logger == nil {
		s.logger = slog.New(slog.DiscardHandler)
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.observer == nil {
		s.observer = nopObserver{}
	}
	var errs []error
	for i, app := range opts.Apps {
		if err := app.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("apps[%d] (%s): %w", i, app.Target, err))
			continue
		}
		if _, dup := s.targets[app.Target]; dup {
			errs = append(errs, fmt.Errorf("apps[%d]: duplicate target %s", i, app.Target))
			continue
		}
		app, err := opts.ownApp(app)
		if err != nil {
			errs = append(errs, fmt.Errorf("apps[%d] (%s): %w", i, app.Target, err))
			continue
		}
		s.targets[app.Target] = app
		s.apps = append(s.apps, app)
		s.followed = append(s.followed, core.FollowedBranch{Target: app.Target, Repository: app.Repository, Branch: app.Branch})
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("intake: %w", err)
	}
	s.apps = namedFirst(s.apps)
	return s, nil
}

func namedFirst(apps []App) []App {
	byName := make(map[string]App, len(apps))
	for _, app := range apps {
		byName[app.Target.App] = app
	}
	ordered := make([]App, 0, len(apps))
	placed := make(map[string]bool, len(apps))
	var place func(app App)
	place = func(app App) {
		if placed[app.Target.App] {
			return
		}
		placed[app.Target.App] = true
		for _, name := range app.After {
			if named, ok := byName[name]; ok {
				place(named)
			}
		}
		ordered = append(ordered, app)
	}
	for _, app := range apps {
		place(app)
	}
	return ordered
}

func (opts Options) ownApp(app App) (App, error) {
	if app.Promoted && (opts.Candidates == nil || opts.Deployments == nil) {
		return app, errors.New("a promoted app needs candidates and deployments")
	}
	if app.Migrations != nil {
		if opts.Migrations == nil || opts.Baselines == nil {
			return app, errors.New("migration detection needs a migration source and baselines")
		}
		if len(app.Migrations.Paths) > 0 && opts.Changes == nil {
			return app, errors.New("migration paths need a change source")
		}
		app.Migrations = app.Migrations.clone()
	}
	if len(app.IgnorePaths) > 0 && !app.Promoted {
		if opts.Changes == nil || opts.Baselines == nil {
			return app, errors.New("ignore paths need a change source and baselines")
		}
		app.IgnorePaths = append([]string(nil), app.IgnorePaths...)
	}
	app.RequiredChecks = append([]string(nil), app.RequiredChecks...)
	app.After = append([]string(nil), app.After...)
	return app, nil
}

func (s *Service) HandlePush(ctx context.Context, p Push) ([]Result, error) {
	if p.SHA == zeroSHA {
		return nil, nil
	}
	if err := core.ValidateCommitSHA(p.SHA); err != nil {
		return nil, fmt.Errorf("handle push to %s: %w", p.Repository, err)
	}
	if !p.Source.Valid() {
		return nil, fmt.Errorf("handle push to %s: unknown source %q", p.Repository, p.Source)
	}

	var (
		tracked   []core.TrackedCommit
		errs      []error
		untracked = map[string]bool{}
	)
	for _, app := range s.apps {
		if !app.matches(p.Repository, p.Branch) {
			continue
		}
		if i := slices.IndexFunc(app.After, func(name string) bool { return untracked[name] }); i >= 0 {
			untracked[app.Target.App] = true
			errs = append(errs, fmt.Errorf("%s: not tracking %s before %s has been (promote.after)", app.Target, p.SHA, app.After[i]))
			continue
		}
		c, ok, err := s.trackPush(ctx, app, p)
		if err != nil {
			untracked[app.Target.App] = true
			errs = append(errs, err)
		}
		if ok {
			tracked = append(tracked, c)
		}
	}
	results, err := s.evaluate(ctx, tracked)
	return results, errors.Join(append(errs, err)...)
}

func (s *Service) trackPush(ctx context.Context, app App, p Push) (core.TrackedCommit, bool, error) {
	if app.Promoted {
		candidate, err := s.candidate(ctx, app, p.SHA)
		if err != nil {
			return core.TrackedCommit{}, false, fmt.Errorf("%s: decide whether %s is a candidate: %w", app.Target, p.SHA, err)
		}
		if !candidate {
			s.logger.DebugContext(ctx, "ignoring push that changes nothing the promoted app runs",
				"app", app.Target.String(), "repository", app.Repository, "sha", p.SHA)
			return core.TrackedCommit{}, false, nil
		}
	}
	c, outcome, err := s.commits.Track(ctx, core.TrackedCommit{
		Target:      app.Target,
		Commit:      core.Commit{Repository: app.Repository, SHA: p.SHA},
		Branch:      app.Branch,
		Source:      p.Source,
		PushedBy:    p.PushedBy,
		ChecksState: core.ChecksPending,
	}, s.isHead(app, p.SHA))
	if err != nil {
		return core.TrackedCommit{}, false, fmt.Errorf("%s: %w", app.Target, err)
	}
	log := s.logger.With("app", app.Target.String(), "repository", app.Repository, "sha", p.SHA, "branch", app.Branch)
	switch outcome {
	case core.TrackStale:
		log.InfoContext(ctx, "ignoring push that is no longer the branch head")
		return core.TrackedCommit{}, false, nil
	case core.TrackCreated, core.TrackReopened:
		log.InfoContext(ctx, "tracking commit", "outcome", string(outcome))
	case core.TrackExisting:
		log.DebugContext(ctx, "commit already tracked")
	}
	return c, true, nil
}

func (s *Service) Reevaluate(ctx context.Context, repository, sha string) ([]Result, error) {
	if err := core.ValidateCommitSHA(sha); err != nil {
		return nil, fmt.Errorf("re-evaluate %s: %w", repository, err)
	}
	commits, err := s.commits.Tracked(ctx, repository, sha)
	if err != nil {
		return nil, fmt.Errorf("re-evaluate %s@%s: %w", repository, sha, err)
	}
	var open []core.TrackedCommit
	for _, c := range commits {
		if s.follows(c) {
			open = append(open, c)
		}
	}
	return s.evaluate(ctx, open)
}

func (s *Service) Open(ctx context.Context, limit int) ([]core.TrackedCommit, error) {
	if len(s.followed) == 0 {
		return nil, nil
	}
	return s.commits.Open(ctx, s.followed, limit)
}

func (s *Service) TracksHead(ctx context.Context, repository, branch, sha string) (bool, error) {
	var followed []core.FollowedBranch
	for _, app := range s.apps {
		if app.matches(repository, branch) {
			followed = append(followed, core.FollowedBranch{Target: app.Target, Repository: app.Repository, Branch: app.Branch})
		}
	}
	if len(followed) == 0 {
		return true, nil
	}
	tracked, err := s.commits.Tracked(ctx, repository, sha)
	if err != nil {
		return false, fmt.Errorf("check tracked head %s of %s branch %s: %w", sha, repository, branch, err)
	}
	current := map[core.Target]bool{}
	for _, c := range tracked {
		if c.SupersededByID == nil && c.Branch == branch {
			current[c.Target] = true
		}
	}
	for _, f := range followed {
		if current[f.Target] {
			continue
		}
		if !s.targets[f.Target].Promoted {
			return false, nil
		}
		candidate, err := s.candidate(ctx, s.targets[f.Target], sha)
		if err != nil {
			s.logger.WarnContext(ctx, "deciding whether the head is a candidate failed; handing it in",
				"app", f.Target.String(), "repository", repository, "sha", sha, "error", err)
			return false, nil
		}
		if candidate {
			return false, nil
		}
	}
	open, err := s.commits.Open(ctx, followed, len(followed)+1)
	if err != nil {
		return false, fmt.Errorf("check tracked head %s of %s branch %s: %w", sha, repository, branch, err)
	}
	for _, c := range open {
		if c.Commit.SHA != sha {
			return false, nil
		}
	}
	return true, nil
}

func (s *Service) candidate(ctx context.Context, app App, sha string) (bool, error) {
	waiting, err := s.waiting(ctx, app, sha)
	if err != nil || waiting {
		return waiting, err
	}
	return s.candidates.Candidate(ctx, app.Target, sha)
}

func (s *Service) waiting(ctx context.Context, app App, sha string) (bool, error) {
	open, err := s.commits.Open(ctx, []core.FollowedBranch{{Target: app.Target, Repository: app.Repository, Branch: app.Branch}}, 2)
	if err != nil {
		return false, err
	}
	for _, c := range open {
		if c.Commit.SHA != sha {
			return true, nil
		}
	}
	return s.deployments.Unfinished(ctx, app.Target)
}

func (s *Service) follows(c core.TrackedCommit) bool {
	app, ok := s.targets[c.Target]
	return ok && c.Open() && app.matches(c.Commit.Repository, c.Branch)
}

func (s *Service) isHead(app App, sha string) HeadCheck {
	return func(ctx context.Context) (bool, error) {
		head, err := s.branches.BranchHead(github.FreshReads(ctx), app.Repository, app.Branch)
		if err != nil {
			return false, err
		}
		return head == sha, nil
	}
}

type snapshotKey struct {
	repository string
	sha        string
}

type snapshotQuery struct {
	all   bool
	names []string
}

type readSnapshot struct {
	snapshot Snapshot
	readAt   time.Time
	err      error
}

func (s *Service) evaluate(ctx context.Context, commits []core.TrackedCommit) ([]Result, error) {
	if len(commits) == 0 {
		return nil, nil
	}
	queries := map[snapshotKey]*snapshotQuery{}
	for _, c := range commits {
		if !c.Open() {
			continue
		}
		key := snapshotKey{strings.ToLower(c.Commit.Repository), c.Commit.SHA}
		q := queries[key]
		if q == nil {
			q = &snapshotQuery{}
			queries[key] = q
		}
		required := s.targets[c.Target].RequiredChecks
		q.all = q.all || len(required) == 0
		q.names = append(q.names, required...)
	}

	reads := map[snapshotKey]readSnapshot{}
	changes := newChangeReader(s.changes)
	migrations := newMigrationReader(s.migrations, changes)
	var errs []error
	results := make([]Result, 0, len(commits))
	for _, c := range commits {
		if !c.Open() {
			results = append(results, Result{Commit: c})
			continue
		}
		key := snapshotKey{strings.ToLower(c.Commit.Repository), c.Commit.SHA}
		read, ok := reads[key]
		if !ok {
			read = s.read(ctx, c.Commit, queries[key])
			reads[key] = read
			if read.err != nil {
				errs = append(errs, read.err)
			}
		}
		if read.err != nil {
			results = append(results, Result{Commit: c})
			continue
		}
		result, err := s.settle(ctx, c, read, migrations, changes)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.Target, err))
		}
		results = append(results, result)
	}
	return results, errors.Join(errs...)
}

func deploymentIDOf(c core.TrackedCommit) int64 {
	if c.DeploymentID == nil {
		return 0
	}
	return int64(*c.DeploymentID)
}

func (s *Service) read(ctx context.Context, commit core.Commit, q *snapshotQuery) readSnapshot {
	var names []string
	if !q.all {
		names = uniqueNames(q.names)
	}
	readAt := s.now()
	snapshot, err := s.checks.Checks(ctx, commit.Repository, commit.SHA, names)
	if err != nil {
		s.logger.WarnContext(ctx, "reading checks failed", "repository", commit.Repository, "sha", commit.SHA, "error", err)
		return readSnapshot{err: fmt.Errorf("read checks for %s@%s: %w", commit.Repository, commit.SHA, err)}
	}
	return readSnapshot{snapshot: snapshot, readAt: readAt}
}

func (s *Service) content(ctx context.Context, app App, commit core.Commit, log *slog.Logger) core.Content {
	content, err := s.candidates.Content(ctx, app.Target, commit.SHA)
	if err != nil {
		log.WarnContext(ctx, "reading the promoted content failed; content blocks are checked before promoting instead", "error", err)
		return nil
	}
	return content
}

func blockOf(ctx context.Context, b Blocks, c core.TrackedCommit, content core.Content) (core.Block, bool, error) {
	block, found, err := b.Blocked(ctx, c.Target, c.Commit)
	if err != nil || found || content == nil {
		return block, found, err
	}
	blocks, err := b.ActiveContentBlocks(ctx, c.Target)
	if err != nil {
		return core.Block{}, false, err
	}
	for _, held := range blocks {
		if held.Holds(content) {
			return held, true, nil
		}
	}
	return core.Block{}, false, nil
}

type settleVerdict struct {
	blocked *core.Block
	skipped bool
}

type settleFacts struct {
	flag     MigrationFlag
	detected bool
	skip     *deployable.Skip
	change   core.Change
	content  core.Content
}

func (s *Service) settle(ctx context.Context, c core.TrackedCommit, read readSnapshot, migrations *migrationReader, changes *changeReader) (Result, error) {
	app := s.targets[c.Target]
	state, checks := Evaluate(app.RequiredChecks, read.snapshot)
	eval := core.ChecksEvaluation{State: state, Checks: checks, ReadAt: read.readAt}
	log := s.logger.With("app", c.Target.String(), "repository", c.Commit.Repository, "sha", c.Commit.SHA, "state", string(state))
	var facts settleFacts
	if state == core.ChecksSuccess {
		var err error
		if facts, err = s.gather(ctx, app, c, migrations, changes, log); err != nil {
			return Result{Commit: c}, err
		}
	}
	var verdict settleVerdict
	settled, enqueued, err := s.commits.Settle(ctx, c.ID, eval, func(ctx context.Context, q Queue, b Blocks) (core.DeploymentID, error) {
		verdict = settleVerdict{}
		return s.enqueue(ctx, q, b, app, c, facts, &verdict)
	})
	if err != nil {
		log.WarnContext(ctx, "settling commit checks failed", "error", err)
		return Result{Commit: c}, fmt.Errorf("settle %s: %w", c.Commit.SHA, err)
	}
	result := Result{Commit: settled, Enqueued: enqueued, Skipped: verdict.skipped && settled.SkippedAt != nil, Blocked: verdict.blocked}
	s.logSettled(ctx, log, result, facts.flag, facts.skip)
	return result, nil
}

func (s *Service) gather(ctx context.Context, app App, c core.TrackedCommit, migrations *migrationReader, changes *changeReader, log *slog.Logger) (settleFacts, error) {
	var facts settleFacts
	if !app.Promoted {
		facts.skip = s.skipCheck(ctx, changes, app, c.Commit, log)
	}
	if facts.skip == nil && app.Migrations != nil {
		var err error
		if facts.flag, err = s.migration(ctx, migrations, app, c.Commit); err != nil {
			log.WarnContext(ctx, "reading migration flags failed; not enqueued", "error", err)
			s.observer.MigrationDetectionFailed(c.Target.App)
			return settleFacts{}, fmt.Errorf("detect migrations of %s: %w", c.Commit.SHA, err)
		}
		facts.detected = true
	}
	facts.change = s.describe(ctx, migrations, app, c.Commit, log)
	if app.Promoted {
		facts.content = s.content(ctx, app, c.Commit, log)
	}
	return facts, nil
}

func (s *Service) enqueue(ctx context.Context, q Queue, b Blocks, app App, c core.TrackedCommit, facts settleFacts, verdict *settleVerdict) (core.DeploymentID, error) {
	block, found, err := blockOf(ctx, b, c, facts.content)
	if err != nil {
		return 0, fmt.Errorf("check blocks: %w", err)
	}
	if found {
		verdict.blocked = &block
		return 0, &core.BlockedError{Block: block}
	}
	if facts.skip != nil {
		verdict.skipped = true
		return 0, &core.SkippedError{Reason: facts.skip.Reason(), Deployment: app.deployment(c, facts.change, MigrationFlag{})}
	}
	if app.Migrations != nil && !facts.detected {
		return 0, errMigrationsUnread
	}
	d, err := q.Enqueue(ctx, app.deployment(c, facts.change, facts.flag))
	return d.ID, err
}

func (s *Service) logSettled(ctx context.Context, log *slog.Logger, r Result, flag MigrationFlag, skip *deployable.Skip) {
	switch {
	case r.Enqueued && flag.Flagged:
		log.InfoContext(ctx, "evaluated commit checks", "enqueued", true, "deployment_id", int64(*r.Commit.DeploymentID),
			"migration", true, "migration_reason", flag.Reason)
	case r.Enqueued:
		log.InfoContext(ctx, "evaluated commit checks", "enqueued", true, "deployment_id", int64(*r.Commit.DeploymentID))
	case r.Blocked != nil:
		log.InfoContext(ctx, "commit is blocked; not enqueued",
			"block_id", int64(r.Blocked.ID), "blocked_commit", r.Blocked.Commit.SHA, "files", core.BlockFilePaths(r.Blocked.Files),
			"reason", r.Blocked.Reason, "created_by", r.Blocked.CreatedBy)
	case r.Skipped:
		log.InfoContext(ctx, "commit changes nothing deployable; not enqueued", "baseline", skip.Baseline.Commit.SHA, "files", skip.Files(),
			"deployment_id", deploymentIDOf(r.Commit))
		s.observer.CommitSkipped(r.Commit.Target.App)
	default:
		log.InfoContext(ctx, "evaluated commit checks", "enqueued", false, "saved_state", string(r.Commit.ChecksState))
	}
}
