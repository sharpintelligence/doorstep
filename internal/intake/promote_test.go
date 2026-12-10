package intake_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

type fakeCandidates struct {
	mu         sync.Mutex
	candidates map[string]bool
	contents   map[string]core.Content
	contentErr error
	err        error
	calls      int
}

func (f *fakeCandidates) Content(_ context.Context, _ core.Target, sha string) (core.Content, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.contentErr != nil {
		return nil, f.contentErr
	}
	return f.contents[sha], nil
}

func (f *fakeCandidates) Candidate(_ context.Context, _ core.Target, sha string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.candidates[sha], f.err
}

type fakeDeployments struct {
	mu         sync.Mutex
	unfinished bool
}

func (f *fakeDeployments) Unfinished(context.Context, core.Target) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unfinished, nil
}

func promotedApp() intake.App {
	return intake.App{
		Target:         core.AppTarget("ntfy"),
		Repository:     "example-user/blog",
		Branch:         "main",
		RequiredChecks: []string{"lint"},
		IgnorePaths:    []string{"**/*.md"},
		Promoted:       true,
		PromotePaths:   []string{"apps/ntfy"},
	}
}

func newPromotedHarness(t *testing.T, candidates *fakeCandidates, apps ...intake.App) *harness {
	t.Helper()
	return newPromotedHarnessWith(t, candidates, &fakeDeployments{}, apps...)
}

func newPromotedHarnessWith(t *testing.T, candidates *fakeCandidates, deployments *fakeDeployments, apps ...intake.App) *harness {
	t.Helper()
	h := &harness{commits: newFakeCommits(), checks: newFakeChecks(), branches: newFakeBranches()}
	svc, err := intake.New(intake.Options{
		Apps:        append([]intake.App{promotedApp()}, apps...),
		Commits:     h.commits,
		Checks:      h.checks,
		Branches:    h.branches,
		Candidates:  candidates,
		Deployments: deployments,
		Now:         newTickingClock().Now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h.svc = svc
	return h
}

func TestPromotedAppTracksOnlyCandidates(t *testing.T) {
	t.Parallel()

	candidates := &fakeCandidates{candidates: map[string]bool{shaB: true}}
	h := newPromotedHarness(t, candidates, blogApp("prod"))
	h.checks.set("example-user/blog", shaA, green("lint"))
	h.checks.set("example-user/blog", shaB, green("lint"))

	results := h.push(t, push(shaA))
	if len(results) != 1 || results[0].Commit.Target != blogApp("prod").Target {
		t.Fatalf("HandlePush(non-candidate) = %+v, want only the image app's commit", results)
	}

	results = h.push(t, push(shaB))
	var promoted *intake.Result
	for i := range results {
		if results[i].Commit.Target == core.AppTarget("ntfy") {
			promoted = &results[i]
		}
	}
	if promoted == nil || !promoted.Enqueued || promoted.Skipped {
		t.Fatalf("HandlePush(candidate) = %+v, want the promoted app's commit enqueued", results)
	}
	var queued core.Deployment
	for _, d := range h.commits.queue.all() {
		if d.Target == core.AppTarget("ntfy") {
			queued = d
		}
	}
	if !queued.Promoted() || queued.Commit.SHA != shaB || queued.Kind != core.KindDeploy {
		t.Errorf("queued promoted deployment = %+v", queued)
	}
}

func TestPromotedAppTracksHeadsByCandidacy(t *testing.T) {
	t.Parallel()

	candidates := &fakeCandidates{candidates: map[string]bool{shaB: true}}
	h := newPromotedHarness(t, candidates)
	tracked, err := h.svc.TracksHead(t.Context(), "example-user/blog", "main", shaA)
	if err != nil || !tracked {
		t.Errorf("TracksHead(non-candidate) = %v, %v; want tracked", tracked, err)
	}
	tracked, err = h.svc.TracksHead(t.Context(), "example-user/blog", "main", shaB)
	if err != nil || tracked {
		t.Errorf("TracksHead(candidate) = %v, %v; want untracked", tracked, err)
	}
	h.checks.set("example-user/blog", shaB, intake.Snapshot{})
	h.push(t, push(shaB))
	calls := candidates.calls
	tracked, err = h.svc.TracksHead(t.Context(), "example-user/blog", "main", shaB)
	if err != nil || !tracked || candidates.calls != calls {
		t.Errorf("TracksHead(tracked candidate) = %v, %v with %d more candidacy checks; want tracked without one", tracked, err, candidates.calls-calls)
	}

	candidates.err = errors.New("github down")
	if tracked, err := h.svc.TracksHead(t.Context(), "example-user/blog", "main", shaC); err != nil || tracked {
		t.Errorf("TracksHead with a failing candidacy check = %v, %v; want untracked so HandlePush reports it per app", tracked, err)
	}
	fresh := newPromotedHarness(t, &fakeCandidates{err: errors.New("github down")})
	if _, err := fresh.svc.HandlePush(t.Context(), push(shaC)); err == nil {
		t.Error("HandlePush with a failing candidacy check = nil error")
	}
}

func TestPromotedAppValidation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		app        intake.App
		candidates intake.Candidates
		want       string
	}{
		{name: "no candidates", app: promotedApp(), want: "intake: apps[0] (ntfy/default): a promoted app needs candidates and deployments"},
		{name: "image", app: func() intake.App { a := promotedApp(); a.ImageRepository = "ghcr.io/x/y"; return a }(), candidates: &fakeCandidates{}, want: "intake: apps[0] (ntfy/default): a promoted app has no image repository"},
		{name: "no promote paths", app: func() intake.App { a := promotedApp(); a.PromotePaths = nil; return a }(), candidates: &fakeCandidates{}, want: "intake: apps[0] (ntfy/default): a promoted app needs its promote paths"},
		{name: "promote paths on an image app", app: func() intake.App { a := blogApp("prod"); a.PromotePaths = []string{"apps/blog"}; return a }(), candidates: &fakeCandidates{}, want: "intake: apps[0] (blog-prod/prod): only a promoted app has promote paths"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := intake.Options{Apps: []intake.App{tt.app}, Commits: newFakeCommits(), Checks: newFakeChecks(), Branches: newFakeBranches(), Deployments: &fakeDeployments{}}
			if tt.candidates != nil {
				opts.Candidates = tt.candidates
			}
			_, err := intake.New(opts)
			if err == nil || err.Error() != tt.want {
				t.Errorf("New() error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestPromotedAppRevertSupersedesTheWaitingChange(t *testing.T) {
	t.Parallel()

	candidates := &fakeCandidates{candidates: map[string]bool{shaB: true}}
	h := newPromotedHarness(t, candidates)
	h.checks.set("example-user/blog", shaB, intake.Snapshot{})
	h.push(t, push(shaB))

	h.checks.set("example-user/blog", shaC, green("lint"))
	results := h.push(t, push(shaC))
	if len(results) != 1 || results[0].Commit.Commit.SHA != shaC || !results[0].Enqueued {
		t.Fatalf("HandlePush(revert) = %+v, want the revert tracked and enqueued", results)
	}
	h.checks.set("example-user/blog", shaB, green("lint"))
	h.poll(t)
	queued := h.commits.queue.all()
	if len(queued) != 1 || queued[0].Commit.SHA != shaC {
		t.Errorf("queued %+v, want only the revert, which the claim-time check ends as skipped", queued)
	}
	tracked, err := h.svc.TracksHead(t.Context(), "example-user/blog", "main", shaC)
	if err != nil || !tracked {
		t.Errorf("TracksHead(revert) = %v, %v; want tracked so the poller stops handing it in", tracked, err)
	}
}

func TestPromotedAppHeadIsACandidateWhileADeployIsUnfinished(t *testing.T) {
	t.Parallel()

	deployments := &fakeDeployments{unfinished: true}
	h := newPromotedHarnessWith(t, &fakeCandidates{}, deployments)
	h.checks.set("example-user/blog", shaC, intake.Snapshot{})
	if results := h.push(t, push(shaC)); len(results) != 1 {
		t.Fatalf("HandlePush during an unfinished deploy = %+v, want the head tracked", results)
	}
}

func TestPromotedAppHoldsACandidateWithBlockedContent(t *testing.T) {
	t.Parallel()

	chart, values := "kubernetes/apps/ntfy/Chart.yaml", "kubernetes/apps/ntfy/values.yaml"
	bad, other := strings.Repeat("9", 40), strings.Repeat("8", 40)
	tests := []struct {
		name       string
		content    core.Content
		contentErr error
		wantHeld   bool
	}{
		{name: "the blocked change beside another", content: core.Content{chart: bad, values: other}, wantHeld: true},
		{name: "the blocked file changed", content: core.Content{chart: other, values: other}},
		{name: "content unreadable", contentErr: errors.New("github is down")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			candidates := &fakeCandidates{candidates: map[string]bool{shaB: true}, contents: map[string]core.Content{shaB: tt.content}, contentErr: tt.contentErr}
			h := newPromotedHarness(t, candidates)
			block := core.Block{
				ID: 7, Target: core.AppTarget("ntfy"), Commit: core.Commit{Repository: "example-user/blog", SHA: shaA}, CreatedBy: "system:doorstep",
				Files: []core.BlockFile{{Path: chart, Blob: bad}},
			}
			h.commits.blocks.content = []core.Block{block}
			h.checks.set("example-user/blog", shaB, green("lint"))
			results := h.push(t, push(shaB))
			if len(results) != 1 {
				t.Fatalf("HandlePush = %+v, want one result", results)
			}
			r := results[0]
			if held := r.Blocked != nil && r.Blocked.ID == block.ID; held != tt.wantHeld || r.Enqueued == tt.wantHeld || r.Commit.Open() != tt.wantHeld {
				t.Errorf("result = blocked %+v enqueued %v open %v, want held %v", r.Blocked, r.Enqueued, r.Commit.Open(), tt.wantHeld)
			}
		})
	}
}
