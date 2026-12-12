package promote

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest/apptest"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

type callsFixture struct {
	srv  *githubtest.Server
	repo *githubtest.Repo
	git  githubGit
	svc  *Service
	apps []App

	mu         sync.Mutex
	candidates []string
}

func newCallsFixture(t *testing.T, n int) *callsFixture {
	t.Helper()
	srv := githubtest.NewServer(t)
	f := &callsFixture{srv: srv, repo: srv.AddRepo("example-user", "homelab", 1)}
	files := map[string]string{}
	for i := range n {
		name := fmt.Sprintf("app%d", i)
		files["kubernetes/apps/"+name+"/app.yaml"] = "tag: v1\n"
		f.apps = append(f.apps, App{
			Target:      core.AppTarget(name),
			Branch:      gitops.DeployBranch{App: name, Repository: homelab, Main: "main"},
			Paths:       []string{"kubernetes/apps/" + name},
			Statuses:    true,
			CheckSynced: true,
		})
	}
	f.repo.Commit("main", "seed", files)
	client := apptest.New(t, srv)
	writer := gitops.New(client, gitops.Options{})
	gh := repoGitHub{app: client}
	f.git = githubGit{repoGitHub: gh}
	var err error
	f.svc, err = New(Options{
		Apps:         f.apps,
		Branches:     writer,
		Trees:        writer,
		Applications: fakeApplications{},
		Git:          f.git,
		Compare:      gh.CompareFiles,
		PullStatuses: gh,
		Blocks:       &fakeContentBlocks{},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	f.svc.HandHeadsTo(f.tracksHead)
	return f
}

func (f *callsFixture) tracksHead(ctx context.Context, _, _, sha string) error {
	var candidates []string
	for _, app := range f.apps {
		candidate, err := f.svc.Candidate(ctx, app.Target, sha)
		if err != nil {
			return err
		}
		if candidate {
			candidates = append(candidates, app.Target.App)
		}
	}
	f.mu.Lock()
	f.candidates = candidates
	f.mu.Unlock()
	return nil
}

func (f *callsFixture) round(t *testing.T) {
	t.Helper()
	if onboard, mark := f.svc.round(t.Context()); onboard != nil || mark != nil {
		t.Fatalf("round: onboard %v, mark %v", onboard, mark)
	}
}

func (f *callsFixture) poll(t *testing.T) []string {
	t.Helper()
	ctx := github.ShareReads(t.Context())
	head, err := f.git.BranchHead(ctx, homelab, "main")
	if err != nil {
		t.Fatalf("BranchHead: %v", err)
	}
	if err := f.tracksHead(ctx, homelab, "main", head); err != nil {
		t.Fatalf("tracksHead: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.candidates
}

func (f *callsFixture) steadyUsage(t *testing.T) githubtest.Usage {
	t.Helper()
	f.round(t)
	f.repo.Commit("renovate/app0", "bump app0", map[string]string{"kubernetes/apps/app0/app.yaml": "tag: v2\n"})
	f.repo.AddPull(githubtest.PullRequest{Title: "bump app0", Head: "renovate/app0", Base: "main"})
	f.repo.Commit("docs", "docs", map[string]string{"README.md": "# homelab\n"})
	f.repo.AddPull(githubtest.PullRequest{Title: "docs", Head: "docs", Base: "main"})
	f.round(t)
	f.round(t)
	f.poll(t)
	f.srv.ResetUsage(1)
	f.round(t)
	if got := f.poll(t); len(got) != 0 {
		t.Fatalf("candidates = %v, want none while main is unchanged", got)
	}
	return f.srv.Usage(1)
}

func TestSharedReadsDoNotGrowWithTheAppsOfARepository(t *testing.T) {
	t.Parallel()

	few := newCallsFixture(t, 3).steadyUsage(t)
	many := newCallsFixture(t, 60).steadyUsage(t)
	t.Logf("one onboard round and one poll cycle: 3 apps %+v, 60 apps %+v", few, many)
	if many != few {
		t.Errorf("60 apps used %+v, want what 3 apps use: %+v", many, few)
	}
	if many.Requests > 5 {
		t.Errorf("requests = %d, want at most 5: the deploy branches, main, open pull requests, once per round and poll", many.Requests)
	}
	if many.Charged != 0 {
		t.Errorf("charged = %d, want 0: every unchanged read is a conditional request GitHub answers 304", many.Charged)
	}
}

func TestSharedReadsSeeAMergeOnTheNextPoll(t *testing.T) {
	t.Parallel()

	f := newCallsFixture(t, 4)
	f.steadyUsage(t)
	f.repo.Commit("main", "bump app2", map[string]string{"kubernetes/apps/app2/app.yaml": "tag: v2\n"})
	if got := f.poll(t); !slices.Equal(got, []string{"app2"}) {
		t.Errorf("candidates = %v, want app2 on the poll after its merge", got)
	}
	f.srv.ResetUsage(1)
	f.round(t)
	if got := f.srv.Usage(1); got.Charged == 0 {
		t.Errorf("usage = %+v, want the moved main and its new content read in full", got)
	}
}
