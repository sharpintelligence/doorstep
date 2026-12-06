package promote

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/gitops"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

type fakeContentBlocks struct {
	mu     sync.Mutex
	blocks []core.Block
	err    error
}

func (f *fakeContentBlocks) set(blocks ...core.Block) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocks = blocks
}

func (f *fakeContentBlocks) ActiveContentBlocks(context.Context, core.Target) ([]core.Block, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.blocks, f.err
}

type pullFixture struct {
	srv    *githubtest.Server
	repo   *githubtest.Repo
	blocks *fakeContentBlocks
	svc    *Service
}

func newPullFixture(t *testing.T, apps ...App) *pullFixture {
	t.Helper()
	srv := githubtest.NewServer(t)
	repo := srv.AddRepo("example-user", "homelab", 1)
	client, err := github.New(github.Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	writer := gitops.New(client, gitops.Options{})
	gh := intake.GitHub{Clients: client}
	blocks := &fakeContentBlocks{}
	svc, err := New(Options{
		Apps:         apps,
		Branches:     writer,
		Trees:        writer,
		Applications: fakeApplications{},
		Git:          fakeGit{},
		Compare:      gh.CompareFiles,
		PullStatuses: gh,
		Blocks:       blocks,
		AppURL:       func(app string) string { return "https://doorstep.example/apps/" + app },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &pullFixture{srv: srv, repo: repo, blocks: blocks, svc: svc}
}

func (f *pullFixture) statuses(sha string) []githubtest.Status {
	return f.srv.PostedStatuses("example-user", "homelab", sha)
}

func (f *pullFixture) open(branch string, files map[string]string) string {
	head := f.repo.Commit(branch, "change "+branch, files)
	f.repo.AddPull(githubtest.PullRequest{Title: branch, Head: branch, Base: "main"})
	return head
}

func (f *pullFixture) mark(t *testing.T) {
	t.Helper()
	if err := f.svc.MarkPullRequests(t.Context()); err != nil {
		t.Fatalf("MarkPullRequests: %v", err)
	}
}

func statusApp() App {
	app := ntfyApp()
	app.Statuses = true
	return app
}

func TestMarkPullRequestsThatCarryABlockedChange(t *testing.T) {
	t.Parallel()

	f := newPullFixture(t, statusApp())
	good := f.repo.Commit("main", "ntfy v1", map[string]string{
		"kubernetes/apps/ntfy/app.yaml":    "tag: v1\n",
		"kubernetes/apps/ntfy/values.yaml": "replicas: 1\n",
	})
	bad := f.repo.Commit("main", "ntfy v2", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v2\n"})
	kept, err := f.svc.Content(t.Context(), ntfy, good)
	if err != nil {
		t.Fatalf("Content: %v", err)
	}
	blocked, err := f.svc.Content(t.Context(), ntfy, bad)
	if err != nil {
		t.Fatalf("Content: %v", err)
	}
	block := core.Block{ID: 7, Target: ntfy, Commit: core.Commit{Repository: homelab, SHA: bad}, Files: core.ContentChange(kept, blocked)}
	f.blocks.set(block)

	values := f.open("values", map[string]string{"kubernetes/apps/ntfy/values.yaml": "replicas: 2\n"})
	fix := f.open("fix", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v3\n"})
	grafana := f.open("grafana", map[string]string{"kubernetes/apps/grafana/values.yaml": "tag: 13\n"})
	docs := f.open("docs", map[string]string{"kubernetes/apps/ntfy/README.md": "# ntfy\n"})
	f.mark(t)

	held := githubtest.Status{
		Context:     "doorstep/ntfy/blocked",
		State:       "failure",
		Description: "Block 7 holds the change of " + bad[:12] + "; ntfy will not promote this until a blocked file changes or the block is cleared",
		TargetURL:   "https://doorstep.example/apps/ntfy",
	}
	free := githubtest.Status{Context: "doorstep/ntfy/blocked", State: "success", Description: "No doorstep block holds this change", TargetURL: "https://doorstep.example/apps/ntfy"}
	if got := f.statuses(values); len(got) != 1 || got[0] != held {
		t.Errorf("statuses of the values change = %+v, want %+v", got, held)
	}
	if got := f.statuses(fix); len(got) != 1 || got[0] != free {
		t.Errorf("statuses of the fix = %+v, want %+v", got, free)
	}
	if got := append(f.statuses(grafana), f.statuses(docs)...); len(got) != 0 {
		t.Errorf("statuses of pull requests that leave the app's paths alone = %+v", got)
	}

	calls := f.srv.StatusCalls()
	f.mark(t)
	if f.srv.StatusCalls() != calls {
		t.Errorf("posted %d statuses again for unchanged pull requests", f.srv.StatusCalls()-calls)
	}

	f.blocks.set()
	f.mark(t)
	if got := f.statuses(values); len(got) != 2 || got[1] != free {
		t.Errorf("statuses of the values change after the block cleared = %+v, want success last", got)
	}
	if got := f.statuses(fix); len(got) != 1 {
		t.Errorf("statuses of the fix after the block cleared = %+v, want it left alone", got)
	}

	f.blocks.set(block)
	pushed := f.repo.Commit("values", "fix too", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v3\n"})
	f.mark(t)
	if got := f.statuses(pushed); len(got) != 1 || got[0] != free {
		t.Errorf("statuses of the values change after it changed app.yaml = %+v, want %+v", got, free)
	}
}

func TestMarkPullRequestsSkipsAppsWithoutStatuses(t *testing.T) {
	t.Parallel()

	f := newPullFixture(t, ntfyApp())
	f.repo.Commit("main", "ntfy v1", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v1\n"})
	head := f.open("bump", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v2\n"})
	f.mark(t)
	if got := f.statuses(head); len(got) != 0 {
		t.Errorf("statuses with source.statuses off = %+v", got)
	}
}

func TestMarkPullRequestsReportsFailuresAndKeepsGoing(t *testing.T) {
	t.Parallel()

	f := newPullFixture(t, statusApp())
	f.repo.Commit("main", "ntfy v1", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v1\n"})
	first := f.open("first", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v2\n"})
	second := f.open("second", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v3\n"})
	var rejected atomic.Bool
	rejected.Store(true)
	f.srv.OnCreateStatus(func(r *http.Request, _ githubtest.Status) *githubtest.StatusReply {
		if rejected.Load() && strings.HasSuffix(r.URL.Path, first) {
			return &githubtest.StatusReply{Code: http.StatusForbidden, Message: "Resource not accessible by integration"}
		}
		return nil
	})
	if err := f.svc.MarkPullRequests(t.Context()); err == nil || !strings.Contains(err.Error(), "pull request #1") {
		t.Fatalf("MarkPullRequests error = %v, want one naming pull request #1", err)
	}
	if got := f.statuses(second); len(got) != 1 {
		t.Errorf("statuses of the second pull request = %+v, want one", got)
	}
	rejected.Store(false)
	f.mark(t)
	if got := f.statuses(first); len(got) != 1 {
		t.Errorf("statuses of the first pull request after a retry = %+v, want one", got)
	}

	f.blocks.mu.Lock()
	f.blocks.err = errors.New("database down")
	f.blocks.mu.Unlock()
	if err := f.svc.MarkPullRequests(t.Context()); err == nil || !strings.Contains(err.Error(), "database down") {
		t.Errorf("MarkPullRequests error = %v, want the blocks error", err)
	}
}
