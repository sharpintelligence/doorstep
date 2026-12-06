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
	err        error
	calls      int
}

func (f *fakeCandidates) Candidate(_ context.Context, _ core.Target, sha string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.candidates[sha], f.err
}

func promotedApp() intake.App {
	return intake.App{
		Target:         core.AppTarget("ntfy"),
		Repository:     "example-user/blog",
		Branch:         "main",
		RequiredChecks: []string{"lint"},
		IgnorePaths:    []string{"**/*.md"},
		Promoted:       true,
	}
}

func newPromotedHarness(t *testing.T, candidates *fakeCandidates, apps ...intake.App) *harness {
	t.Helper()
	h := &harness{commits: newFakeCommits(), checks: newFakeChecks(), branches: newFakeBranches()}
	svc, err := intake.New(intake.Options{
		Apps:       append([]intake.App{promotedApp()}, apps...),
		Commits:    h.commits,
		Checks:     h.checks,
		Branches:   h.branches,
		Candidates: candidates,
		Now:        newTickingClock().Now,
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
	if _, err := h.svc.TracksHead(t.Context(), "example-user/blog", "main", shaC); err == nil {
		t.Error("TracksHead with a failing candidacy check = nil error")
	}
	if _, err := h.svc.HandlePush(t.Context(), push(shaC)); err == nil {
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
		{name: "no candidates", app: promotedApp(), want: "a promoted app needs candidates"},
		{name: "image", app: func() intake.App { a := promotedApp(); a.ImageRepository = "ghcr.io/x/y"; return a }(), candidates: &fakeCandidates{}, want: "no image repository"},
		{name: "migrations", app: func() intake.App { a := promotedApp(); a.Migrations = &intake.MigrationPolicy{Trailer: true}; return a }(), candidates: &fakeCandidates{}, want: "no migration detection"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := intake.New(intake.Options{Apps: []intake.App{tt.app}, Commits: newFakeCommits(), Checks: newFakeChecks(), Branches: newFakeBranches(), Candidates: tt.candidates})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("New() error = %v, want %q", err, tt.want)
			}
		})
	}
}
