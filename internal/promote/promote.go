package promote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deployable"
	"github.com/sharpintelligence/doorstep/internal/gitops"
	"github.com/sharpintelligence/doorstep/internal/pathglob"
)

const DefaultOnboardInterval = time.Minute

type App struct {
	Target      core.Target
	Branch      gitops.DeployBranch
	Paths       []string
	IgnorePaths []string
	Statuses    bool
	CheckSynced bool
	Images      []Image
}

func (a App) Covers(path string) bool {
	for _, dir := range a.Paths {
		if path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}

func (a App) Counts(path string) bool {
	return path != "" && a.Covers(path) && !pathglob.MatchAny(a.IgnorePaths, path)
}

func (a App) repository() string {
	return strings.ToLower(a.Branch.Repository)
}

type Branches interface {
	Head(ctx context.Context, b gitops.DeployBranch) (gitops.DeployHead, error)
	CreateDeployBranch(ctx context.Context, b gitops.DeployBranch, sha string) error
	Track(ctx context.Context, b gitops.DeployBranch, main core.Commit) (bool, error)
}

type Applications interface {
	Sources(ctx context.Context, t core.Target) ([]argocd.Source, error)
}

type Git interface {
	BranchHead(ctx context.Context, repository, branch string) (string, error)
	Contains(ctx context.Context, repository, ancestor, descendant string) (bool, error)
}

type Options struct {
	Apps         []App
	Branches     Branches
	Trees        Trees
	Applications Applications
	Git          Git
	Compare      deployable.Compare
	PullRequests PullRequests
	PullStatuses PullStatuses
	PullCompare  deployable.Compare
	Blocks       ContentBlocks
	Images       ImageSource
	AppURL       func(app string) string
	Interval     time.Duration
	Now          func() time.Time
	Logger       *slog.Logger
}

type Handoff func(ctx context.Context, repository, branch, sha string) error

type Service struct {
	apps          map[core.Target]App
	order         []core.Target
	branches      Branches
	trees         Trees
	applications  Applications
	git           Git
	compare       deployable.Compare
	pullRequests  PullRequests
	pullStatuses  PullStatuses
	pullCompare   deployable.Compare
	contentBlocks ContentBlocks
	images        ImageSource
	unpinnedIDs   unpinnedCache
	appURL        func(app string) string
	marks         pullMarks
	interval      time.Duration
	now           func() time.Time
	logger        *slog.Logger
	handoff       Handoff
	cache         *lookups
	restorer      BlockRestorer
	mu            sync.Mutex
	restored      map[core.Target]bool
}

func New(opts Options) (*Service, error) {
	switch {
	case opts.Branches == nil:
		return nil, errors.New("promote: deploy branches are required")
	case opts.Applications == nil:
		return nil, errors.New("promote: Argo CD applications are required")
	case opts.Git == nil:
		return nil, errors.New("promote: a git source is required")
	case opts.Compare == nil:
		return nil, errors.New("promote: a compare function is required")
	}
	s := &Service{
		apps:          make(map[core.Target]App, len(opts.Apps)),
		branches:      opts.Branches,
		trees:         opts.Trees,
		applications:  opts.Applications,
		git:           opts.Git,
		compare:       opts.Compare,
		pullRequests:  opts.PullRequests,
		pullStatuses:  opts.PullStatuses,
		pullCompare:   opts.PullCompare,
		contentBlocks: opts.Blocks,
		images:        opts.Images,
		unpinnedIDs:   unpinnedCache{entries: map[string]string{}},
		appURL:        opts.AppURL,
		marks:         pullMarks{apps: map[core.Target]*appMarks{}},
		interval:      opts.Interval,
		now:           opts.Now,
		logger:        opts.Logger,
		restored:      map[core.Target]bool{},
	}
	if s.pullCompare == nil {
		s.pullCompare = s.compare
	}
	if s.interval <= 0 {
		s.interval = DefaultOnboardInterval
	}
	if s.logger == nil {
		s.logger = slog.New(slog.DiscardHandler)
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.cache = newLookups(s.now, s.logger)
	for _, app := range opts.Apps {
		if err := errors.Join(app.Target.Validate(), app.Branch.Validate()); err != nil {
			return nil, fmt.Errorf("promote: %s: %w", app.Target, err)
		}
		if len(app.Paths) == 0 {
			return nil, fmt.Errorf("promote: %s: no paths", app.Target)
		}
		if _, dup := s.apps[app.Target]; dup {
			return nil, fmt.Errorf("promote: duplicate target %s", app.Target)
		}
		s.apps[app.Target] = app
		s.order = append(s.order, app.Target)
	}
	return s, nil
}

func (s *Service) HandHeadsTo(handoff Handoff) {
	s.handoff = handoff
}

func (s *Service) App(t core.Target) (App, bool) {
	app, ok := s.apps[t]
	return app, ok
}

type Baseline struct {
	Head  gitops.DeployHead
	Ready bool
}

func (b Baseline) Carries() core.Commit {
	return b.Head.Carries
}

func (s *Service) Baseline(ctx context.Context, t core.Target) (Baseline, error) {
	app, ok := s.apps[t]
	if !ok {
		return Baseline{}, fmt.Errorf("promote: %s is not a promoted app", t)
	}
	head, err := s.branches.Head(ctx, app.Branch)
	if errors.Is(err, gitops.ErrNoDeployBranch) {
		return Baseline{}, nil
	}
	if err != nil {
		return Baseline{}, err
	}
	sources, err := s.sources(ctx, app)
	if err != nil {
		return Baseline{}, err
	}
	return Baseline{Head: head, Ready: ready(app, sources)}, nil
}

func (s *Service) sources(ctx context.Context, app App) ([]argocd.Source, error) {
	if app.CheckSynced {
		return nil, nil
	}
	return s.applications.Sources(ctx, app.Target)
}

func ready(app App, sources []argocd.Source) bool {
	return app.CheckSynced || tracksBranch(app, sources)
}

type Change struct {
	Files   []string
	Unknown bool
}

func (c Change) Empty() bool {
	return !c.Unknown && len(c.Files) == 0
}

func (s *Service) Change(ctx context.Context, t core.Target, base, head string) Change {
	app, ok := s.apps[t]
	if !ok {
		return Change{Unknown: true}
	}
	if base == head {
		return Change{}
	}
	files, truncated, err := s.changedFiles(ctx, app, base, head)
	if err != nil {
		s.logger.WarnContext(ctx, "compare for a promoted app failed; treating the commit as a candidate",
			slog.String("app", t.App), slog.String("base", base), slog.String("head", head), slog.String("error", err.Error()))
		return Change{Unknown: true}
	}
	return Change{Files: files, Unknown: truncated}
}

func (s *Service) changedFiles(ctx context.Context, app App, base, head string) ([]string, bool, error) {
	comparison, err := s.compare(ctx, app.Branch.Repository, base, head)
	if err != nil {
		return nil, false, err
	}
	var files []string
	for _, f := range comparison.Files {
		switch {
		case app.Counts(f.Path):
			files = append(files, f.Path)
		case app.Counts(f.PreviousPath):
			files = append(files, f.PreviousPath)
		}
	}
	files, err = s.withoutRepins(ctx, app, base, head, files)
	if err != nil {
		return nil, false, err
	}
	return files, comparison.Truncated, nil
}

func (s *Service) withoutRepins(ctx context.Context, app App, base, head string, files []string) ([]string, error) {
	if len(app.Images) == 0 {
		return files, nil
	}
	out := files[:0:0]
	for _, f := range files {
		if len(app.pinTargets(f)) == 0 {
			out = append(out, f)
			continue
		}
		same, err := s.sameUnpinned(ctx, app, f, base, head)
		if err != nil {
			return nil, err
		}
		if !same {
			out = append(out, f)
		}
	}
	return out, nil
}

func (s *Service) sameUnpinned(ctx context.Context, app App, path, base, head string) (bool, error) {
	if s.trees == nil {
		return false, nil
	}
	var ids [2]string
	for i, sha := range []string{base, head} {
		commit, err := s.trees.ReadCommit(ctx, app.Branch, sha)
		if err != nil {
			return false, err
		}
		content, err := s.pathContent(ctx, app, commit.Tree, []string{path})
		if err != nil {
			return false, err
		}
		blob, ok := content[path]
		if !ok {
			return false, nil
		}
		if ids[i], err = s.unpinned(ctx, app, app.pinTargets(path), blob); err != nil {
			return false, err
		}
	}
	return ids[0] == ids[1], nil
}

func (s *Service) Candidate(ctx context.Context, t core.Target, sha string) (bool, error) {
	if app, ok := s.apps[t]; ok {
		if err := s.restore(ctx, app); err != nil {
			return false, err
		}
	}
	baseline, err := s.Baseline(ctx, t)
	if err != nil {
		return false, err
	}
	if !baseline.Ready {
		return false, nil
	}
	return !s.Change(ctx, t, baseline.Carries().SHA, sha).Empty(), nil
}

func tracksBranch(app App, sources []argocd.Source) bool {
	tracked := false
	for _, source := range sources {
		if source.Repository != app.repository() {
			continue
		}
		if source.TargetRevision != app.Branch.Name() {
			return false
		}
		tracked = true
	}
	return tracked
}

func (s *Service) Contains(ctx context.Context, repository, ancestor, descendant string) (bool, error) {
	return s.git.Contains(ctx, repository, ancestor, descendant)
}
