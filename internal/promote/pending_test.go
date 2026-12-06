package promote

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

type fakePulls struct {
	mu    sync.Mutex
	pulls map[string][]github.CommitPullRequest
	err   error
	calls int
}

func (f *fakePulls) PullRequests(_ context.Context, _, sha string) ([]github.CommitPullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.pulls[sha], f.err
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newPendingService(t *testing.T, branches *fakeBranches, git *fakeGit, compare *fakeCompare, pulls *fakePulls, clock *fakeClock) *Service {
	t.Helper()
	opts := Options{Apps: []App{ntfyApp()}, Branches: branches, Applications: &fakeApplications{}, Git: git, Compare: compare.compare, Now: clock.Now}
	if pulls != nil {
		opts.PullRequests = pulls
	}
	s, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func changedPaths(paths ...string) []github.ChangedFile {
	var files []github.ChangedFile
	for _, p := range paths {
		files = append(files, github.ChangedFile{Path: p})
	}
	return files
}

func TestPending(t *testing.T) {
	t.Parallel()

	many := make([]string, MaxPendingFiles+1)
	for i := range many {
		many[i] = "kubernetes/apps/ntfy/f" + strconv.Itoa(i) + ".yaml"
	}
	tests := []struct {
		name    string
		heads   map[string]gitops.DeployHead
		main    string
		compare fakeCompare
		want    Pending
	}{
		{
			name:  "no deploy branch",
			heads: map[string]gitops.DeployHead{},
			main:  shaB,
			want:  Pending{Branch: "deploy/ntfy", Main: "main"},
		},
		{
			name:  "foreign head",
			heads: map[string]gitops.DeployHead{"deploy/ntfy": {SHA: shaD, Carries: core.Commit{Repository: homelab, SHA: shaD}, Foreign: true}},
			main:  shaB,
			want:  Pending{Branch: "deploy/ntfy", Main: "main", Head: shaD, MainHead: shaB},
		},
		{
			name:    "someone else's head on main",
			heads:   map[string]gitops.DeployHead{"deploy/ntfy": {SHA: shaA, Carries: core.Commit{Repository: homelab, SHA: shaA}}},
			main:    shaB,
			compare: fakeCompare{files: map[[2]string][]github.ChangedFile{{shaA, shaB}: changedPaths("kubernetes/apps/ntfy/app.yaml")}},
			want: Pending{
				Branch: "deploy/ntfy", Main: "main", Head: shaA, Carries: core.Commit{Repository: homelab, SHA: shaA}, MainHead: shaB,
				Files: []string{"kubernetes/apps/ntfy/app.yaml"},
			},
		},
		{
			name: "level with main",
			main: shaA,
			want: Pending{Branch: "deploy/ntfy", Main: "main", Head: shaD, Carries: core.Commit{Repository: homelab, SHA: shaA}, MainHead: shaA},
		},
		{
			name: "only the app's counted files",
			main: shaB,
			compare: fakeCompare{files: map[[2]string][]github.ChangedFile{{shaA, shaB}: append(
				changedPaths("kubernetes/apps/grafana/values.yaml", "kubernetes/apps/ntfy/README.md", "kubernetes/apps/ntfy/app.yaml"),
				github.ChangedFile{Path: "old/limits.yaml", PreviousPath: "kubernetes/app-baseline/limits.yaml"},
			)}},
			want: Pending{
				Branch: "deploy/ntfy", Main: "main", Head: shaD, Carries: core.Commit{Repository: homelab, SHA: shaA}, MainHead: shaB,
				Files: []string{"kubernetes/apps/ntfy/app.yaml", "kubernetes/app-baseline/limits.yaml"},
			},
		},
		{
			name:    "compare truncated",
			main:    shaB,
			compare: fakeCompare{truncated: true},
			want:    Pending{Branch: "deploy/ntfy", Main: "main", Head: shaD, Carries: core.Commit{Repository: homelab, SHA: shaA}, MainHead: shaB, Truncated: true},
		},
		{
			name:    "bounded list",
			main:    shaB,
			compare: fakeCompare{files: map[[2]string][]github.ChangedFile{{shaA, shaB}: changedPaths(many...)}},
			want: Pending{
				Branch: "deploy/ntfy", Main: "main", Head: shaD, Carries: core.Commit{Repository: homelab, SHA: shaA}, MainHead: shaB,
				Files: many[:MaxPendingFiles], Truncated: true,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			heads := tt.heads
			if heads == nil {
				heads = map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaA)}
			}
			compare := tt.compare
			s := newPendingService(t, &fakeBranches{heads: heads}, &fakeGit{main: tt.main}, &compare, nil, &fakeClock{})
			got, err := s.Pending(t.Context(), ntfy)
			if err != nil {
				t.Fatalf("Pending: %v", err)
			}
			if got.Branch != tt.want.Branch || got.Main != tt.want.Main || got.Head != tt.want.Head || got.Carries != tt.want.Carries ||
				got.MainHead != tt.want.MainHead || !slices.Equal(got.Files, tt.want.Files) || got.Truncated != tt.want.Truncated {
				t.Errorf("Pending() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPendingErrorsAndCache(t *testing.T) {
	t.Parallel()

	if _, err := newPendingService(t, &fakeBranches{}, &fakeGit{}, &fakeCompare{}, nil, &fakeClock{}).Pending(t.Context(), core.AppTarget("blog")); !errors.Is(err, ErrNotPromoted) {
		t.Errorf("Pending() of an image app error = %v, want ErrNotPromoted", err)
	}

	branches := &fakeBranches{heads: map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaA)}}
	compare := &fakeCompare{err: errors.New("github down")}
	clock := &fakeClock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newPendingService(t, branches, &fakeGit{main: shaB}, compare, nil, clock)
	if _, err := s.Pending(t.Context(), ntfy); err == nil {
		t.Fatal("Pending() with a failing compare = nil error")
	}
	compare.err = nil
	compare.files = map[[2]string][]github.ChangedFile{{shaA, shaB}: changedPaths("kubernetes/apps/ntfy/app.yaml")}
	if _, err := s.Pending(t.Context(), ntfy); err == nil || compare.calls != 1 {
		t.Errorf("Pending() within the cache period = %v after %d compares, want the cached error", err, compare.calls)
	}
	clock.advance(LookupTTL)
	got, err := s.Pending(t.Context(), ntfy)
	if err != nil || !slices.Equal(got.Files, []string{"kubernetes/apps/ntfy/app.yaml"}) {
		t.Fatalf("Pending() after the cache period = %+v, %v", got, err)
	}
	branches.err = errors.New("github down")
	if again, err := s.Pending(t.Context(), ntfy); err != nil || !slices.Equal(again.Files, got.Files) {
		t.Errorf("Pending() within the cache period = %+v, %v; want the cached result", again, err)
	}
	clock.advance(LookupTTL)
	if stale, err := s.Pending(t.Context(), ntfy); err != nil || !slices.Equal(stale.Files, got.Files) {
		t.Errorf("Pending() with GitHub down after a good read = %+v, %v; want the last good result", stale, err)
	}
}

func TestMergedPullRequest(t *testing.T) {
	t.Parallel()

	deployment := func(sha string) core.Deployment {
		return core.Deployment{ID: 7, Target: ntfy, Commit: core.Commit{Repository: "Example-User/Homelab", SHA: sha}}
	}
	pulls := &fakePulls{pulls: map[string][]github.CommitPullRequest{
		shaA: {{Number: 3, BaseRef: "main"}, {Number: 4, URL: "https://github.com/example-user/homelab/pull/4", Merged: true, BaseRef: "release"}, {Number: 5, URL: "https://github.com/example-user/homelab/pull/5", Merged: true, BaseRef: "main"}},
		shaB: {{Number: 6, Merged: true, BaseRef: "release"}},
	}}
	clock := &fakeClock{now: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	s := newPendingService(t, &fakeBranches{}, &fakeGit{}, &fakeCompare{}, pulls, clock)

	pr, ok, err := s.MergedPullRequest(t.Context(), deployment(shaA))
	if err != nil || !ok || pr != (PullRequest{Number: 5, URL: "https://github.com/example-user/homelab/pull/5"}) {
		t.Fatalf("MergedPullRequest() = %+v, %v, %v; want #5", pr, ok, err)
	}
	if _, ok, err := s.MergedPullRequest(t.Context(), deployment(shaB)); ok || err != nil {
		t.Errorf("MergedPullRequest() of a commit merged elsewhere = %v, %v; want none", ok, err)
	}
	pulls.mu.Lock()
	pulls.pulls[shaB] = []github.CommitPullRequest{{Number: 8, Merged: true, BaseRef: "main"}}
	pulls.mu.Unlock()
	clock.advance(LookupTTL)
	for range 2 {
		if pr, ok, err := s.MergedPullRequest(t.Context(), deployment(shaB)); !ok || err != nil || pr.Number != 8 {
			t.Errorf("MergedPullRequest() after the cache period = %+v, %v, %v; want #8", pr, ok, err)
		}
	}
	clock.advance(time.Hour)
	if pr, ok, err := s.MergedPullRequest(t.Context(), deployment(shaA)); !ok || err != nil || pr.Number != 5 || pulls.calls != 3 {
		t.Errorf("GitHub was asked %d times, want found pull requests remembered", pulls.calls)
	}

	for name, d := range map[string]core.Deployment{
		"image app":    {Target: core.AppTarget("blog"), Commit: core.Commit{Repository: homelab, SHA: shaA}},
		"another repo": {Target: ntfy, Commit: core.Commit{Repository: "example-user/other", SHA: shaA}},
		"not a sha":    {Target: ntfy, Commit: core.Commit{Repository: homelab, SHA: "main"}},
	} {
		if _, ok, err := s.MergedPullRequest(t.Context(), d); ok || err != nil {
			t.Errorf("MergedPullRequest() of %s = %v, %v; want none", name, ok, err)
		}
	}
	if pulls.calls != 3 {
		t.Errorf("GitHub was asked %d times, want no lookup for deployments that are not promotions", pulls.calls)
	}

	pulls.err = errors.New("github down")
	if _, ok, err := s.MergedPullRequest(t.Context(), deployment(shaC)); ok || err == nil {
		t.Errorf("MergedPullRequest() with GitHub down = %v, %v; want an error", ok, err)
	}
	if _, ok, err := newPendingService(t, &fakeBranches{}, &fakeGit{}, &fakeCompare{}, nil, clock).MergedPullRequest(t.Context(), deployment(shaA)); ok || err != nil {
		t.Errorf("MergedPullRequest() without a pull request source = %v, %v; want none", ok, err)
	}
}
