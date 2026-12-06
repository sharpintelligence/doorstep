package promote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

const (
	MaxPendingFiles = 100
	LookupTTL       = 30 * time.Second
	LookupTimeout   = 10 * time.Second
	lookupLimit     = 1024
)

var ErrNotPromoted = errors.New("not a promoted app")

type PullRequests interface {
	PullRequests(ctx context.Context, repository, sha string) ([]github.CommitPullRequest, error)
}

type Pending struct {
	Branch    string
	Main      string
	Head      string
	Carries   core.Commit
	MainHead  string
	Files     []string
	Truncated bool
}

type PullRequest struct {
	Number int
	URL    string
}

type lookups struct {
	pending *lookupCache[core.Target, Pending]
	pulls   *lookupCache[string, *PullRequest]
}

func newLookups(now func() time.Time, logger *slog.Logger) *lookups {
	stale := func(what string) func(string, error) {
		return func(key string, err error) {
			logger.Warn("GitHub could not be read; serving the last "+what, slog.String("key", key), slog.String("error", err.Error()))
		}
	}
	pendingStale := stale("pending change")
	return &lookups{
		pending: newLookupCache[core.Target, Pending](lookupLimit, LookupTimeout, LookupTTL, now, func(t core.Target, err error) { pendingStale(t.String(), err) }),
		pulls:   newLookupCache[string, *PullRequest](lookupLimit, LookupTimeout, LookupTTL, now, stale("pull request lookup")),
	}
}

func (s *Service) Pending(ctx context.Context, t core.Target) (Pending, error) {
	app, ok := s.apps[t]
	if !ok {
		return Pending{}, fmt.Errorf("%w: %s", ErrNotPromoted, t)
	}
	return s.cache.pending.get(ctx, t, func(ctx context.Context) (Pending, time.Duration, error) {
		p, err := s.pending(ctx, app)
		return p, LookupTTL, err
	})
}

func (s *Service) pending(ctx context.Context, app App) (Pending, error) {
	p := Pending{Branch: app.Branch.Name(), Main: app.Branch.Main}
	head, err := s.branches.Head(ctx, app.Branch)
	switch {
	case errors.Is(err, gitops.ErrNoDeployBranch):
		return p, nil
	case err != nil:
		return Pending{}, err
	}
	p.Head = head.SHA
	if !head.Foreign {
		p.Carries = head.Carries
	}
	if p.MainHead, err = s.git.BranchHead(ctx, app.Branch.Repository, app.Branch.Main); err != nil {
		return Pending{}, err
	}
	if p.Carries.SHA == "" || p.MainHead == "" || p.Carries.SHA == p.MainHead {
		return p, nil
	}
	files, truncated, err := s.changedFiles(ctx, app, p.Carries.SHA, p.MainHead)
	if err != nil {
		return Pending{}, err
	}
	p.Files = files[:min(len(files), MaxPendingFiles)]
	p.Truncated = truncated || len(files) > MaxPendingFiles
	return p, nil
}

func (s *Service) MergedPullRequest(ctx context.Context, d core.Deployment) (PullRequest, bool, error) {
	app, ok := s.apps[d.Target]
	validSHA := core.ValidateCommitSHA(d.Commit.SHA) == nil
	if !ok || !validSHA || s.pullRequests == nil || !strings.EqualFold(d.Commit.Repository, app.Branch.Repository) {
		return PullRequest{}, false, nil
	}
	pr, err := s.cache.pulls.get(ctx, app.repository()+"@"+d.Commit.SHA, func(ctx context.Context) (*PullRequest, time.Duration, error) {
		return s.mergedPullRequest(ctx, app, d.Commit.SHA)
	})
	if err != nil || pr == nil {
		return PullRequest{}, false, err
	}
	return *pr, true, nil
}

func (s *Service) mergedPullRequest(ctx context.Context, app App, sha string) (*PullRequest, time.Duration, error) {
	pulls, err := s.pullRequests.PullRequests(ctx, app.Branch.Repository, sha)
	if err != nil {
		return nil, 0, err
	}
	for _, p := range pulls {
		if p.Merged && p.BaseRef == app.Branch.Main {
			return &PullRequest{Number: p.Number, URL: p.URL}, 0, nil
		}
	}
	return nil, LookupTTL, nil
}
