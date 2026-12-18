package promote

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

const homelab = "example-user/homelab"

var (
	shaA = strings.Repeat("a", 40)
	shaB = strings.Repeat("b", 40)
	shaC = strings.Repeat("c", 40)
	shaD = strings.Repeat("d", 40)

	ntfy = core.AppTarget("ntfy")
)

type fakeBranches struct {
	mu      sync.Mutex
	heads   map[string]gitops.DeployHead
	created map[string]string
	tracked []core.Commit
	err     error
}

func (f *fakeBranches) Head(_ context.Context, b gitops.DeployBranch) (gitops.DeployHead, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return gitops.DeployHead{}, f.err
	}
	head, ok := f.heads[b.Name()]
	if !ok {
		return gitops.DeployHead{}, gitops.ErrNoDeployBranch
	}
	return head, nil
}

func (f *fakeBranches) CreateDeployBranch(_ context.Context, b gitops.DeployBranch, sha string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created[b.Name()] = sha
	return nil
}

func (f *fakeBranches) Track(_ context.Context, _ gitops.DeployBranch, main core.Commit) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tracked = append(f.tracked, main)
	return true, nil
}

type fakeApplications struct {
	sources []argocd.Source
	err     error
}

func (f fakeApplications) Sources(context.Context, core.Target) ([]argocd.Source, error) {
	return f.sources, f.err
}

type fakeGit struct {
	main      string
	ancestors map[[2]string]bool
}

func (f fakeGit) BranchHead(context.Context, string, string) (string, error) {
	return f.main, nil
}

func (f fakeGit) Contains(_ context.Context, _, ancestor, descendant string) (bool, error) {
	return ancestor == descendant || f.ancestors[[2]string{ancestor, descendant}], nil
}

type fakeCompare struct {
	files     map[[2]string][]github.ChangedFile
	truncated bool
	err       error
	calls     int
}

func (f *fakeCompare) compare(_ context.Context, _, base, head string) (github.FileComparison, error) {
	f.calls++
	if f.err != nil {
		return github.FileComparison{}, f.err
	}
	return github.FileComparison{Files: f.files[[2]string{base, head}], Truncated: f.truncated}, nil
}

func ntfyApp() App {
	return App{
		Target:      ntfy,
		Branch:      gitops.DeployBranch{App: "ntfy", Repository: homelab, Main: "main"},
		Paths:       []string{"kubernetes/apps/ntfy", "kubernetes/app-baseline"},
		IgnorePaths: []string{"**/*.md"},
	}
}

func source(revision, synced string) argocd.Source {
	return argocd.Source{RepoURL: "https://github.com/" + homelab + ".git", Repository: homelab, Path: "kubernetes/apps/ntfy", TargetRevision: revision, Revision: synced}
}

type fixture struct {
	branches *fakeBranches
	apps     *fakeApplications
	compare  *fakeCompare
	git      *fakeGit
}

func newService(t *testing.T, f *fixture) *Service {
	t.Helper()
	if f.branches == nil {
		f.branches = &fakeBranches{heads: map[string]gitops.DeployHead{}}
	}
	f.branches.created = map[string]string{}
	if f.apps == nil {
		f.apps = &fakeApplications{}
	}
	if f.compare == nil {
		f.compare = &fakeCompare{}
	}
	if f.git == nil {
		f.git = &fakeGit{}
	}
	s, err := New(Options{Apps: []App{ntfyApp()}, Branches: f.branches, Applications: f.apps, Git: f.git, Compare: f.compare.compare})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func carrying(sha string) gitops.DeployHead {
	return gitops.DeployHead{SHA: shaD, Carries: core.Commit{Repository: homelab, SHA: sha}, Doorstep: true}
}

func TestCandidate(t *testing.T) {
	t.Parallel()

	changed := func(paths ...string) map[[2]string][]github.ChangedFile {
		var files []github.ChangedFile
		for _, p := range paths {
			files = append(files, github.ChangedFile{Path: p})
		}
		return map[[2]string][]github.ChangedFile{{shaA, shaB}: files}
	}
	tests := []struct {
		name    string
		heads   map[string]gitops.DeployHead
		sources []argocd.Source
		compare fakeCompare
		sha     string
		want    bool
	}{
		{name: "path changed", compare: fakeCompare{files: changed("README.md", "kubernetes/apps/ntfy/values.yaml")}, sha: shaB, want: true},
		{name: "shared path changed", compare: fakeCompare{files: changed("kubernetes/app-baseline/limits.yaml")}, sha: shaB, want: true},
		{name: "renamed out of the paths", compare: fakeCompare{files: map[[2]string][]github.ChangedFile{{shaA, shaB}: {{Path: "old/ntfy.yaml", PreviousPath: "kubernetes/apps/ntfy/ntfy.yaml"}}}}, sha: shaB, want: true},
		{name: "other paths only", compare: fakeCompare{files: changed("kubernetes/apps/grafana/values.yaml", "kubernetes/apps/ntfy-other/x.yaml")}, sha: shaB},
		{name: "ignored file in the paths", compare: fakeCompare{files: changed("kubernetes/apps/ntfy/README.md")}, sha: shaB},
		{name: "already carried", sha: shaA},
		{name: "truncated", compare: fakeCompare{truncated: true}, sha: shaB, want: true},
		{name: "compare error", compare: fakeCompare{err: errors.New("boom")}, sha: shaB, want: true},
		{name: "application still on main", sources: []argocd.Source{source("main", shaA)}, compare: fakeCompare{files: changed("kubernetes/apps/ntfy/values.yaml")}, sha: shaB},
		{name: "one source still on main", sources: []argocd.Source{source("deploy/ntfy", shaD), source("main", shaA)}, compare: fakeCompare{files: changed("kubernetes/apps/ntfy/values.yaml")}, sha: shaB},
		{name: "no deploy branch", heads: map[string]gitops.DeployHead{}, compare: fakeCompare{files: changed("kubernetes/apps/ntfy/values.yaml")}, sha: shaB},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			heads := tt.heads
			if heads == nil {
				heads = map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaA)}
			}
			sources := tt.sources
			if sources == nil {
				sources = []argocd.Source{source("deploy/ntfy", shaD), {RepoURL: "https://charts.example.com", Chart: "x"}}
			}
			compare := tt.compare
			s := newService(t, &fixture{branches: &fakeBranches{heads: heads}, apps: &fakeApplications{sources: sources}, compare: &compare})
			got, err := s.Candidate(t.Context(), ntfy, tt.sha)
			if err != nil {
				t.Fatalf("Candidate: %v", err)
			}
			if got != tt.want {
				t.Errorf("Candidate() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCandidateErrors(t *testing.T) {
	t.Parallel()

	s := newService(t, &fixture{branches: &fakeBranches{err: errors.New("github down")}})
	if _, err := s.Candidate(t.Context(), ntfy, shaB); err == nil {
		t.Error("Candidate() with a failing deploy branch read = nil error")
	}
	s = newService(t, &fixture{
		branches: &fakeBranches{heads: map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaA)}},
		apps:     &fakeApplications{err: errors.New("forbidden")},
	})
	if _, err := s.Candidate(t.Context(), ntfy, shaB); err == nil {
		t.Error("Candidate() with a failing Application read = nil error")
	}
	if _, err := s.Candidate(t.Context(), core.AppTarget("blog"), shaB); err == nil {
		t.Error("Candidate() for an image app = nil error")
	}
}

func TestCarried(t *testing.T) {
	t.Parallel()

	t.Run("the commit the deploy branch carries", func(t *testing.T) {
		t.Parallel()
		s := newService(t, &fixture{branches: &fakeBranches{heads: map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaA)}}})
		got, err := s.Carried(t.Context(), ntfy)
		if err != nil {
			t.Fatalf("Carried: %v", err)
		}
		if want := (core.Commit{Repository: homelab, SHA: shaA}); got != want {
			t.Errorf("Carried() = %+v, want %+v", got, want)
		}
	})
	t.Run("no deploy branch yet", func(t *testing.T) {
		t.Parallel()
		s := newService(t, &fixture{})
		if _, err := s.Carried(t.Context(), ntfy); !errors.Is(err, gitops.ErrNoDeployBranch) {
			t.Errorf("Carried() error = %v, want ErrNoDeployBranch", err)
		}
	})
	t.Run("a failing deploy branch read", func(t *testing.T) {
		t.Parallel()
		errGitHubDown := errors.New("github down")
		s := newService(t, &fixture{branches: &fakeBranches{err: errGitHubDown}})
		if _, err := s.Carried(t.Context(), ntfy); !errors.Is(err, errGitHubDown) {
			t.Errorf("Carried() error = %v, want %v", err, errGitHubDown)
		}
	})
	t.Run("an app that is not promoted", func(t *testing.T) {
		t.Parallel()
		s := newService(t, &fixture{})
		blog := core.AppTarget("blog")
		_, err := s.Carried(t.Context(), blog)
		if err == nil || !strings.Contains(err.Error(), blog.String()) || errors.Is(err, gitops.ErrNoDeployBranch) {
			t.Errorf("Carried() for an app that is not promoted error = %v, want one naming %s", err, blog)
		}
	})
}

func TestOnboard(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		heads       map[string]gitops.DeployHead
		sources     []argocd.Source
		ancestors   map[[2]string]bool
		wantCreated string
		wantTracked []string
	}{
		{name: "created at the synced main commit", sources: []argocd.Source{source("main", shaB)}, ancestors: map[[2]string]bool{{shaB, shaC}: true}, wantCreated: shaB},
		{name: "created at main when the synced commit is not on main", sources: []argocd.Source{source("main", shaB)}, wantCreated: shaC},
		{name: "created at main without a synced commit", sources: []argocd.Source{source("main", "")}, wantCreated: shaC},
		{
			name:        "tracks a newer synced commit",
			heads:       map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaA)},
			sources:     []argocd.Source{source("main", shaB)},
			ancestors:   map[[2]string]bool{{shaA, shaB}: true},
			wantTracked: []string{shaB},
		},
		{
			name:        "tracks from someone else's commit on main",
			heads:       map[string]gitops.DeployHead{"deploy/ntfy": {SHA: shaA, Carries: core.Commit{Repository: homelab, SHA: shaA}}},
			sources:     []argocd.Source{source("main", shaB)},
			ancestors:   map[[2]string]bool{{shaA, shaB}: true},
			wantTracked: []string{shaB},
		},
		{
			name:    "ignores an older synced commit",
			heads:   map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaB)},
			sources: []argocd.Source{source("main", shaA)},
		},
		{
			name:    "level already",
			heads:   map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaB)},
			sources: []argocd.Source{source("main", shaB)},
		},
		{
			name:        "partly switched reads only sources on main",
			heads:       map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaA)},
			sources:     []argocd.Source{source("deploy/ntfy", shaD), source("main", shaB)},
			ancestors:   map[[2]string]bool{{shaA, shaD}: true, {shaA, shaB}: true},
			wantTracked: []string{shaB},
		},
		{
			name:      "switched to the deploy branch",
			heads:     map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaA)},
			sources:   []argocd.Source{source("deploy/ntfy", shaD)},
			ancestors: map[[2]string]bool{{shaA, shaD}: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			heads := tt.heads
			if heads == nil {
				heads = map[string]gitops.DeployHead{}
			}
			f := &fixture{
				branches: &fakeBranches{heads: heads},
				apps:     &fakeApplications{sources: tt.sources},
				git:      &fakeGit{main: shaC, ancestors: tt.ancestors},
			}
			s := newService(t, f)
			if err := s.Onboard(t.Context()); err != nil {
				t.Fatalf("Onboard: %v", err)
			}
			if got := f.branches.created["deploy/ntfy"]; got != tt.wantCreated {
				t.Errorf("created at %q, want %q", got, tt.wantCreated)
			}
			var tracked []string
			for _, c := range f.branches.tracked {
				tracked = append(tracked, c.SHA)
			}
			if !slices.Equal(tracked, tt.wantTracked) {
				t.Errorf("tracked %v, want %v", tracked, tt.wantTracked)
			}
		})
	}
}

func TestOnboardHandsTheHeadInOnceSwitched(t *testing.T) {
	t.Parallel()

	f := &fixture{
		branches: &fakeBranches{heads: map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaA)}},
		apps:     &fakeApplications{sources: []argocd.Source{source("main", shaA)}},
		git:      &fakeGit{main: shaC},
	}
	s := newService(t, f)
	var handed []string
	s.HandHeadsTo(func(_ context.Context, repository, branch, sha string) error {
		handed = append(handed, repository+" "+branch+" "+sha)
		return nil
	})
	if err := s.Onboard(t.Context()); err != nil || len(handed) != 0 {
		t.Fatalf("Onboard() before the switch = %v, handed %v; want nothing handed in", err, handed)
	}
	f.apps.sources = []argocd.Source{source("deploy/ntfy", shaA)}
	if err := s.Onboard(t.Context()); err != nil {
		t.Fatalf("Onboard: %v", err)
	}
	if want := []string{homelab + " main " + shaC}; !slices.Equal(handed, want) {
		t.Errorf("handed %v, want %v", handed, want)
	}
}

func TestCheckSyncedAppNeedsNoApplication(t *testing.T) {
	t.Parallel()

	datastore := App{
		Target:      core.AppTarget("datastore"),
		Branch:      gitops.DeployBranch{App: "datastore", Repository: homelab, Main: "main"},
		Paths:       []string{"compose/datastore"},
		CheckSynced: true,
	}
	branches := &fakeBranches{heads: map[string]gitops.DeployHead{}, created: map[string]string{}}
	compare := &fakeCompare{files: map[[2]string][]github.ChangedFile{{shaC, shaB}: {{Path: "compose/datastore/compose.yml"}}}}
	s, err := New(Options{
		Apps:         []App{datastore},
		Branches:     branches,
		Applications: fakeApplications{err: errors.New("no Argo CD Application datastore")},
		Git:          fakeGit{main: shaC},
		Compare:      compare.compare,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var handed []string
	s.HandHeadsTo(func(_ context.Context, repository, branch, sha string) error {
		handed = append(handed, repository+" "+branch+" "+sha)
		return nil
	})

	if err := s.Onboard(t.Context()); err != nil {
		t.Fatalf("Onboard: %v", err)
	}
	if got := branches.created["deploy/datastore"]; got != shaC {
		t.Fatalf("created deploy/datastore at %q, want the head of main %s", got, shaC)
	}
	if len(handed) != 0 {
		t.Errorf("handed %v while creating the branch, want nothing", handed)
	}

	branches.heads["deploy/datastore"] = gitops.DeployHead{SHA: shaC, Carries: core.Commit{Repository: homelab, SHA: shaC}}
	if err := s.Onboard(t.Context()); err != nil {
		t.Fatalf("Onboard: %v", err)
	}
	if want := []string{homelab + " main " + shaC}; !slices.Equal(handed, want) {
		t.Errorf("handed %v, want %v: a check-synced app queues from the start", handed, want)
	}
	if len(branches.tracked) != 0 {
		t.Errorf("tracked %v, want nothing: there is no tracking window", branches.tracked)
	}

	baseline, err := s.Baseline(t.Context(), datastore.Target)
	if err != nil || !baseline.Ready {
		t.Errorf("Baseline = %+v, %v; want ready", baseline, err)
	}
	candidate, err := s.Candidate(t.Context(), datastore.Target, shaB)
	if err != nil || !candidate {
		t.Errorf("Candidate = %t, %v; want a candidate", candidate, err)
	}
	if err := s.CheckApplication(t.Context(), datastore.Target); err != nil {
		t.Errorf("CheckApplication = %v, want nil", err)
	}
}
