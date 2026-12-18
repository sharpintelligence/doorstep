package promote

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/clocktest"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest/apptest"
	"github.com/sharpintelligence/doorstep/internal/gitops"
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

func (f *fakeContentBlocks) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeContentBlocks) ActiveContentBlocks(context.Context, core.Target) ([]core.Block, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.blocks, f.err
}

type repoGitHub struct {
	app *github.App
}

func (g repoGitHub) client(ctx context.Context, repository string, permissions github.Permissions) (*github.Client, string, string, error) {
	owner, name, _ := strings.Cut(repository, "/")
	client, err := g.app.RepoClient(ctx, owner, name, permissions)
	return client, owner, name, err
}

func (g repoGitHub) CompareFiles(ctx context.Context, repository, base, head string) (github.FileComparison, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return github.FileComparison{}, err
	}
	return client.CompareFiles(ctx, owner, name, base, head)
}

func (g repoGitHub) OpenPullRequests(ctx context.Context, repository, base string, limit int) ([]github.PullRequest, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return nil, err
	}
	return client.OpenPullRequests(ctx, owner, name, base, limit)
}

func (g repoGitHub) CreateCommitStatus(ctx context.Context, repository, sha string, req github.CommitStatusRequest) error {
	client, owner, name, err := g.client(ctx, repository, github.WriteStatuses)
	if err != nil {
		return err
	}
	return client.CreateCommitStatus(ctx, owner, name, sha, req)
}

type githubGit struct {
	repoGitHub
	fakeGit
}

func (g githubGit) BranchHead(ctx context.Context, repository, branch string) (string, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return "", err
	}
	return client.BranchHead(ctx, owner, name, branch)
}

type pullCompare struct {
	compare func(ctx context.Context, repository, base, head string) (github.FileComparison, error)
	mu      sync.Mutex
	fail    map[string]bool
	calls   map[string]int
	rewrite map[string]func(github.FileComparison) github.FileComparison
}

func (c *pullCompare) files(ctx context.Context, repository, base, head string) (github.FileComparison, error) {
	c.mu.Lock()
	c.calls[head]++
	failing := c.fail[head]
	rewrite := c.rewrite[head]
	c.mu.Unlock()
	if failing {
		return github.FileComparison{}, errors.New("no common ancestor")
	}
	comparison, err := c.compare(ctx, repository, base, head)
	if err == nil && rewrite != nil {
		comparison = rewrite(comparison)
	}
	return comparison, err
}

func (c *pullCompare) rewriting(head string, fn func(github.FileComparison) github.FileComparison) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rewrite[head] = fn
}

func (c *pullCompare) failing(head string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fail[head] = true
}

func (c *pullCompare) count(head string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[head]
}

type pullFixture struct {
	srv     *githubtest.Server
	repo    *githubtest.Repo
	blocks  *fakeContentBlocks
	compare *pullCompare
	clock   *clocktest.Clock
	svc     *Service
}

func newPullFixture(t *testing.T, apps ...App) *pullFixture {
	t.Helper()
	srv := githubtest.NewServer(t)
	repo := srv.AddRepo("example-user", "homelab", 1)
	client := apptest.New(t, srv)
	writer := gitops.New(client, gitops.Options{})
	gh := repoGitHub{app: client}
	f := &pullFixture{
		srv:     srv,
		repo:    repo,
		blocks:  &fakeContentBlocks{},
		compare: &pullCompare{compare: gh.CompareFiles, fail: map[string]bool{}, calls: map[string]int{}, rewrite: map[string]func(github.FileComparison) github.FileComparison{}},
	}
	f.clock = clocktest.New(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	var err error
	f.svc, err = New(Options{
		Apps:         apps,
		Branches:     writer,
		Trees:        writer,
		Applications: fakeApplications{},
		Git:          githubGit{repoGitHub: gh},
		Compare:      gh.CompareFiles,
		PullStatuses: gh,
		PullCompare:  f.compare.files,
		Blocks:       f.blocks,
		AppURL:       func(app string) string { return "https://doorstep.example/apps/" + app },
		Now:          f.clock.Now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return f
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

func (f *pullFixture) block(t *testing.T, good, bad string) core.Block {
	t.Helper()
	kept, err := f.svc.Content(t.Context(), ntfy, good)
	if err != nil {
		t.Fatalf("Content: %v", err)
	}
	blocked, err := f.svc.Content(t.Context(), ntfy, bad)
	if err != nil {
		t.Fatalf("Content: %v", err)
	}
	b := core.Block{ID: 7, Target: ntfy, Commit: core.Commit{Repository: homelab, SHA: bad}, Files: core.ContentChange(kept, blocked)}
	f.blocks.set(b)
	return b
}

func statusApp() App {
	app := ntfyApp()
	app.Statuses = true
	return app
}

func heldStatus(bad string) githubtest.Status {
	return githubtest.Status{
		Context:     "doorstep/ntfy/blocked",
		State:       "failure",
		Description: "Block 7 holds the change of " + bad[:12] + "; ntfy will not promote this until a blocked file changes or the block is cleared",
		TargetURL:   "https://doorstep.example/apps/ntfy",
	}
}

var freeStatus = githubtest.Status{Context: "doorstep/ntfy/blocked", State: "success", Description: "No doorstep block holds this change", TargetURL: "https://doorstep.example/apps/ntfy"}

func (f *pullFixture) seed() string {
	return f.repo.Commit("main", "ntfy v1", map[string]string{
		"kubernetes/apps/ntfy/app.yaml":    "tag: v1\n",
		"kubernetes/apps/ntfy/values.yaml": "replicas: 1\n",
	})
}

func TestMarkPullRequestsThatCarryABlockedChange(t *testing.T) {
	t.Parallel()

	f := newPullFixture(t, statusApp())
	good := f.seed()
	bad := f.repo.Commit("main", "ntfy v2", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v2\n"})
	block := f.block(t, good, bad)

	values := f.open("values", map[string]string{"kubernetes/apps/ntfy/values.yaml": "replicas: 2\n"})
	fix := f.open("fix", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v3\n"})
	grafana := f.open("grafana", map[string]string{"kubernetes/apps/grafana/values.yaml": "tag: 13\n"})
	docs := f.open("docs", map[string]string{"kubernetes/apps/ntfy/README.md": "# ntfy\n"})
	f.mark(t)

	if got := f.statuses(values); len(got) != 1 || got[0] != heldStatus(bad) {
		t.Errorf("statuses of the values change = %+v, want %+v", got, heldStatus(bad))
	}
	if got := f.statuses(fix); len(got) != 1 || got[0] != freeStatus {
		t.Errorf("statuses of the fix = %+v, want %+v", got, freeStatus)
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
	if got := f.statuses(values); len(got) != 2 || got[1] != freeStatus {
		t.Errorf("statuses of the values change after the block cleared = %+v, want success last", got)
	}
	if got := f.statuses(fix); len(got) != 1 {
		t.Errorf("statuses of the fix after the block cleared = %+v, want it left alone", got)
	}

	f.blocks.set(block)
	pushed := f.repo.Commit("values", "fix too", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v3\n"})
	f.mark(t)
	if got := f.statuses(pushed); len(got) != 1 || got[0] != freeStatus {
		t.Errorf("statuses of the values change after it changed app.yaml = %+v, want %+v", got, freeStatus)
	}
}

func TestMarkPullRequestsJudgesWhatMainHoldsAfterTheMerge(t *testing.T) {
	t.Parallel()

	f := newPullFixture(t, statusApp())
	good := f.seed()
	early := f.open("early", map[string]string{"kubernetes/apps/ntfy/values.yaml": "replicas: 2\n"})
	bad := f.repo.Commit("main", "ntfy v2", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v2\n"})
	f.block(t, good, bad)
	late := f.open("late", map[string]string{"kubernetes/apps/ntfy/values.yaml": "replicas: 3\n"})
	f.mark(t)

	for name, head := range map[string]string{"branched before the blocked merge": early, "branched after it": late} {
		if got := f.statuses(head); len(got) != 1 || got[0] != heldStatus(bad) {
			t.Errorf("statuses of the pull request %s = %+v, want %+v", name, got, heldStatus(bad))
		}
	}

	f.repo.Commit("main", "ntfy v3", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v3\n"})
	f.mark(t)
	for name, head := range map[string]string{"branched before the blocked merge": early, "branched after it": late} {
		if got := f.statuses(head); len(got) != 2 || got[1] != freeStatus {
			t.Errorf("statuses of the pull request %s once main fixed app.yaml = %+v, want success last", name, got)
		}
	}
}

func TestMarkPullRequestsOverlaysEachKindOfChange(t *testing.T) {
	t.Parallel()

	f := newPullFixture(t, statusApp())
	good := f.repo.Commit("main", "ntfy v1", map[string]string{
		"kubernetes/apps/ntfy/app.yaml":    "tag: v1\n",
		"kubernetes/apps/ntfy/values.yaml": "replicas: 1\n",
		"kubernetes/apps/ntfy/extra.yaml":  "extra: true\n",
	})
	f.repo.Commit("main", "ntfy v2", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v2\n"})
	bad := f.repo.Remove("main", "drop extra", "kubernetes/apps/ntfy/extra.yaml")
	block := f.block(t, good, bad)
	if len(block.Files) != 2 || block.Files[1].Path != "kubernetes/apps/ntfy/extra.yaml" || block.Files[1].Blob != "" {
		t.Fatalf("block files = %+v, want app.yaml and the deleted extra.yaml", block.Files)
	}

	pull := func(branch, head string) string {
		f.repo.AddPull(githubtest.PullRequest{Title: branch, Head: branch, Base: "main"})
		return head
	}
	values := f.open("values", map[string]string{"kubernetes/apps/ntfy/values.yaml": "replicas: 2\n"})
	added := f.open("added", map[string]string{"kubernetes/apps/ntfy/extra.yaml": "extra: false\n"})
	deleted := pull("deleted", f.repo.Remove("deleted", "drop app.yaml", "kubernetes/apps/ntfy/app.yaml"))
	f.repo.Commit("renamed", "copy app.yaml", map[string]string{"kubernetes/apps/ntfy/app-v2.yaml": "tag: v2\n"})
	renamed := pull("renamed", f.repo.Remove("renamed", "rename app.yaml", "kubernetes/apps/ntfy/app.yaml"))
	f.compare.rewriting(renamed, func(c github.FileComparison) github.FileComparison {
		c.Files = []github.ChangedFile{{Path: "kubernetes/apps/ntfy/app-v2.yaml", PreviousPath: "kubernetes/apps/ntfy/app.yaml"}}
		return c
	})
	ignored := f.open("ignored", map[string]string{"kubernetes/apps/ntfy/README.md": "# ntfy\n"})
	outside := f.open("outside", map[string]string{"kubernetes/apps/grafana/values.yaml": "tag: 13\n"})
	truncated := f.open("truncated", map[string]string{"kubernetes/apps/grafana/values.yaml": "tag: 14\n"})
	f.compare.rewriting(truncated, func(c github.FileComparison) github.FileComparison {
		c.Truncated = true
		return c
	})
	f.mark(t)

	tests := []struct {
		name string
		head string
		want string
	}{
		{name: "a changed file beside the blocked ones", head: values, want: "failure"},
		{name: "a file the blocked merge deleted, added back", head: added, want: "success"},
		{name: "a blocked file deleted", head: deleted, want: "success"},
		{name: "a blocked file renamed", head: renamed, want: "success"},
		{name: "an ignored file only", head: ignored},
		{name: "a file outside promote.paths only", head: outside},
		{name: "a truncated compare, judged by the head's content", head: truncated, want: "failure"},
	}
	for _, tt := range tests {
		got := f.statuses(tt.head)
		switch {
		case tt.want == "" && len(got) != 0:
			t.Errorf("%s: statuses = %+v, want none", tt.name, got)
		case tt.want != "" && (len(got) != 1 || got[0].State != tt.want):
			t.Errorf("%s: statuses = %+v, want one %s", tt.name, got, tt.want)
		}
	}
}

func TestMarkPullRequestsSkipsAppsWithoutStatuses(t *testing.T) {
	t.Parallel()

	f := newPullFixture(t, ntfyApp())
	f.seed()
	head := f.open("bump", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v2\n"})
	f.mark(t)
	if got := f.statuses(head); len(got) != 0 {
		t.Errorf("statuses with source.statuses off = %+v", got)
	}
}

func TestMarkPullRequestsReportsFailuresAndKeepsGoing(t *testing.T) {
	t.Parallel()

	f := newPullFixture(t, statusApp())
	f.seed()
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

	f.blocks.fail(errors.New("database down"))
	if err := f.svc.MarkPullRequests(t.Context()); err == nil || !strings.Contains(err.Error(), "database down") {
		t.Errorf("MarkPullRequests error = %v, want the blocks error", err)
	}
}

func TestMarkPullRequestsBacksOffFailedReadsAndForgetsClosedPulls(t *testing.T) {
	t.Parallel()

	f := newPullFixture(t, statusApp())
	f.seed()
	fork := f.open("fork", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v2\n"})
	closed := f.open("closed", map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v3\n"})
	f.compare.failing(fork)
	if err := f.svc.MarkPullRequests(t.Context()); err == nil || !strings.Contains(err.Error(), "pull request #1") {
		t.Fatalf("MarkPullRequests error = %v, want one naming pull request #1", err)
	}
	f.repo.ClosePull(2)
	f.mark(t)
	if got := f.compare.count(fork); got != 1 {
		t.Errorf("compared the failing head %d times within the backoff, want 1", got)
	}
	marks := f.svc.marks.apps[ntfy]
	if _, ok := marks.reads[closed]; ok {
		t.Error("kept the read of a closed pull request")
	}
	if _, ok := marks.posted[closed]; ok {
		t.Error("kept the status of a closed pull request")
	}

	f.clock.Advance(FailedReadBackoff)
	if err := f.svc.MarkPullRequests(t.Context()); err == nil {
		t.Error("MarkPullRequests after the backoff succeeded, want the failing read retried")
	}
	if got := f.compare.count(fork); got != 2 {
		t.Errorf("compared the failing head %d times after the backoff, want 2", got)
	}
}

func TestMarkPullRequestsReadsABoundedNumberOfNewHeadsPerRound(t *testing.T) {
	t.Parallel()

	f := newPullFixture(t, statusApp())
	f.seed()
	var heads []string
	for i := range MaxNewHeadsPerRound + 2 {
		heads = append(heads, f.open("bump-"+strconv.Itoa(i), map[string]string{"kubernetes/apps/ntfy/app.yaml": "tag: v" + strconv.Itoa(i+2) + "\n"}))
	}
	marked := func() int {
		n := 0
		for _, head := range heads {
			n += len(f.statuses(head))
		}
		return n
	}
	f.mark(t)
	if got := marked(); got != MaxNewHeadsPerRound {
		t.Errorf("marked %d pull requests in the first round, want %d", got, MaxNewHeadsPerRound)
	}
	f.mark(t)
	if got := marked(); got != len(heads) {
		t.Errorf("marked %d pull requests after two rounds, want %d", got, len(heads))
	}
}
