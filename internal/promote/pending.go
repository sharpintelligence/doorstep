package promote

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

const (
	MaxPendingFiles = 100
	LookupTTL       = 30 * time.Second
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

type lookup[T any] struct {
	value T
	err   error
	until time.Time
}

func (l lookup[T]) fresh(now time.Time) bool {
	return l.until.IsZero() || now.Before(l.until)
}

type lookups struct {
	mu      sync.Mutex
	pending map[core.Target]lookup[Pending]
	pulls   map[string]lookup[*PullRequest]
}

func newLookups() *lookups {
	return &lookups{pending: map[core.Target]lookup[Pending]{}, pulls: map[string]lookup[*PullRequest]{}}
}

func remember[K comparable, T any](mu *sync.Mutex, m map[K]lookup[T], key K, l lookup[T]) {
	mu.Lock()
	defer mu.Unlock()
	if len(m) >= lookupLimit {
		clear(m)
	}
	m[key] = l
}

func recall[K comparable, T any](mu *sync.Mutex, m map[K]lookup[T], key K, now time.Time) (lookup[T], bool) {
	mu.Lock()
	defer mu.Unlock()
	l, ok := m[key]
	return l, ok && l.fresh(now)
}

func (s *Service) Pending(ctx context.Context, t core.Target) (Pending, error) {
	app, ok := s.apps[t]
	if !ok {
		return Pending{}, fmt.Errorf("%w: %s", ErrNotPromoted, t)
	}
	now := s.now()
	if hit, ok := recall(&s.cache.mu, s.cache.pending, t, now); ok {
		return hit.value, hit.err
	}
	p, err := s.pending(ctx, app)
	remember(&s.cache.mu, s.cache.pending, t, lookup[Pending]{value: p, err: err, until: now.Add(LookupTTL)})
	return p, err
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
	p.Head, p.Carries = head.SHA, head.Carries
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
	key := app.repository() + "@" + d.Commit.SHA
	now := s.now()
	hit, ok := recall(&s.cache.mu, s.cache.pulls, key, now)
	if !ok {
		hit = s.mergedPullRequest(ctx, app, d.Commit.SHA, now)
		remember(&s.cache.mu, s.cache.pulls, key, hit)
	}
	if hit.err != nil || hit.value == nil {
		return PullRequest{}, false, hit.err
	}
	return *hit.value, true, nil
}

func (s *Service) mergedPullRequest(ctx context.Context, app App, sha string, now time.Time) lookup[*PullRequest] {
	pulls, err := s.pullRequests.PullRequests(ctx, app.Branch.Repository, sha)
	if err != nil {
		return lookup[*PullRequest]{err: err, until: now.Add(LookupTTL)}
	}
	for _, p := range pulls {
		if p.Merged && p.BaseRef == app.Branch.Main {
			return lookup[*PullRequest]{value: &PullRequest{Number: p.Number, URL: p.URL}}
		}
	}
	return lookup[*PullRequest]{until: now.Add(LookupTTL)}
}
