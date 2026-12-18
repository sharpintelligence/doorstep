package intake_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

type fakeChanges struct {
	mu          sync.Mutex
	comparisons map[string]github.FileComparison
	err         error
	calls       []string
}

func newFakeChanges() *fakeChanges {
	return &fakeChanges{comparisons: map[string]github.FileComparison{}}
}

func (f *fakeChanges) CompareFiles(_ context.Context, repository, base, head string) (github.FileComparison, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.ToLower(repository)+" "+base[:4]+"..."+head[:4])
	if f.err != nil {
		return github.FileComparison{}, f.err
	}
	c, ok := f.comparisons[base+"..."+head]
	if !ok {
		return github.FileComparison{}, github.ErrCommitNotFound
	}
	return c, nil
}

func (f *fakeChanges) set(base, head string, status github.Comparison, files ...github.ChangedFile) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.comparisons[base+"..."+head] = github.FileComparison{Status: status, Files: files}
}

func (f *fakeChanges) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func changed(paths ...string) []github.ChangedFile {
	files := make([]github.ChangedFile, 0, len(paths))
	for _, p := range paths {
		files = append(files, github.ChangedFile{Path: p})
	}
	return files
}

func skippingApp(env string, patterns ...string) intake.App {
	app := blogApp(env)
	app.IgnorePaths = patterns
	return app
}

type skipHarness struct {
	*harness
	changes    *fakeChanges
	baselines  *fakeBaselines
	migrations *fakeMigrations
	observer   *fakeObserver
}

func newSkipHarness(t *testing.T, apps ...intake.App) *skipHarness {
	t.Helper()
	h := &skipHarness{
		harness:    &harness{commits: newFakeCommits(), checks: newFakeChecks(), branches: newFakeBranches()},
		changes:    newFakeChanges(),
		baselines:  &fakeBaselines{deployed: map[core.Target]core.Commit{}},
		migrations: newFakeMigrations(),
		observer:   &fakeObserver{},
	}
	svc, err := intake.New(intake.Options{
		Apps: apps, Commits: h.commits, Checks: h.checks, Branches: h.branches,
		Migrations: h.migrations, Changes: h.changes, Baselines: h.baselines, Observer: h.observer, Now: newTickingClock().Now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h.svc = svc
	return h
}

func (h *skipHarness) deployed(t core.Target, sha string) {
	h.baselines.mu.Lock()
	defer h.baselines.mu.Unlock()
	h.baselines.deployed[t] = core.Commit{Repository: "Example-User/blog", SHA: sha}
}

func defaultIgnoreApp(env string) intake.App {
	return skippingApp(env, config.BuiltinIgnorePaths...)
}

func TestSkipDecision(t *testing.T) {
	t.Parallel()

	app := defaultIgnoreApp("prod")
	tests := []struct {
		name         string
		setup        func(h *skipHarness)
		wantSkipped  bool
		wantCompares int
	}{
		{
			name: "docs only",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("README.md", "docs/guide/setup.md", "LICENSE", ".github/ISSUE_TEMPLATE/bug.yml")...)
			},
			wantSkipped: true, wantCompares: 1,
		},
		{
			name: "mixed change",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("README.md", "main.go")...)
			},
			wantCompares: 1,
		},
		{
			name: "workflow change",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("README.md", ".github/workflows/ci.yml")...)
			},
			wantCompares: 1,
		},
		{name: "no baseline", setup: func(*skipHarness) {}},
		{name: "baseline is the head", setup: func(h *skipHarness) { h.deployed(app.Target, shaA) }},
		{
			name: "baseline from another repository",
			setup: func(h *skipHarness) {
				h.baselines.deployed[app.Target] = core.Commit{Repository: "example-user/old-blog", SHA: shaBase}
			},
		},
		{
			name:  "baseline lookup fails",
			setup: func(h *skipHarness) { h.baselines.deployedErr = errBoom },
		},
		{
			name: "compare fails",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.err = errBoom
			},
			wantCompares: 1,
		},
		{
			name:         "baseline commit not found",
			setup:        func(h *skipHarness) { h.deployed(app.Target, shaBase) },
			wantCompares: 1,
		},
		{
			name: "rename out of an ignored path",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.set(shaBase, shaA, github.ComparisonAhead, github.ChangedFile{Path: "scripts/build.sh", PreviousPath: "docs/build.sh"})
			},
			wantCompares: 1,
		},
		{
			name: "rename into an ignored path",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.set(shaBase, shaA, github.ComparisonAhead, github.ChangedFile{Path: "docs/main.go", PreviousPath: "cmd/main.go"})
			},
			wantCompares: 1,
		},
		{
			name: "rename within ignored paths",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.set(shaBase, shaA, github.ComparisonAhead, github.ChangedFile{Path: "docs/new.md", PreviousPath: "old.md"})
			},
			wantSkipped: true, wantCompares: 1,
		},
		{
			name: "behind",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.set(shaBase, shaA, github.ComparisonBehind, changed("README.md")...)
			},
			wantCompares: 1,
		},
		{
			name: "diverged",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.set(shaBase, shaA, github.ComparisonDiverged, changed("README.md")...)
			},
			wantCompares: 1,
		},
		{
			name: "identical",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.set(shaBase, shaA, github.ComparisonIdentical)
			},
			wantCompares: 1,
		},
		{
			name: "no changed files",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.set(shaBase, shaA, github.ComparisonAhead)
			},
			wantCompares: 1,
		},
		{
			name: "truncated file list",
			setup: func(h *skipHarness) {
				h.deployed(app.Target, shaBase)
				h.changes.comparisons[shaBase+"..."+shaA] = github.FileComparison{Status: github.ComparisonAhead, Files: changed("README.md"), Truncated: true}
			},
			wantCompares: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newSkipHarness(t, app)
			h.checks.set("example-user/blog", shaA, green("test"))
			tt.setup(h)

			results := h.push(t, push(shaA))
			if len(results) != 1 {
				t.Fatalf("HandlePush = %+v, want one result", results)
			}
			r := results[0]
			if r.Skipped != tt.wantSkipped || r.Enqueued == tt.wantSkipped {
				t.Fatalf("result = %+v, want skipped %v", r, tt.wantSkipped)
			}
			if got := h.changes.callCount(); got != tt.wantCompares {
				t.Errorf("compared %d times, want %d", got, tt.wantCompares)
			}
			if got := len(h.commits.queue.all()); got != boolCount(!tt.wantSkipped) {
				t.Errorf("enqueued %d deployments, want %d", got, boolCount(!tt.wantSkipped))
			}
			row := h.commits.get(1)
			if (row.SkippedAt != nil) != tt.wantSkipped || row.Open() {
				t.Errorf("tracked commit = %+v, want skipped %v and closed", row, tt.wantSkipped)
			}
			if tt.wantSkipped && !strings.HasPrefix(row.SkipReason, "No code changes since #7, which is already running. ") {
				t.Errorf("skip reason = %q", row.SkipReason)
			}
			if tt.wantSkipped {
				skipped := h.commits.skipped()
				want := core.Deployment{
					Target: app.Target, Kind: core.KindDeploy, Source: core.SourceWebhook, RequestedBy: row.PushedBy,
					Commit: row.Commit, Change: core.Change{Subject: "plain commit"}, Image: core.ImageRef{Repository: app.ImageRepository, Tag: shaA},
				}
				if len(skipped) != 1 || !reflect.DeepEqual(skipped[0], want) || row.DeploymentID == nil || row.EnqueuedAt == nil {
					t.Errorf("skipped deployments = %+v, tracked commit = %+v, want %+v linked", skipped, row, want)
				}
			}
			if got := h.observer.skipped(); len(got) != boolCount(tt.wantSkipped) {
				t.Errorf("observed skips %v, want %d", got, boolCount(tt.wantSkipped))
			}
		})
	}
}

func TestSkippedCommitIsNotReevaluated(t *testing.T) {
	t.Parallel()

	app := defaultIgnoreApp("prod")
	h := newSkipHarness(t, app)
	h.deployed(app.Target, shaBase)
	h.checks.set("example-user/blog", shaA, green("test"))
	h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("README.md")...)

	if r := h.push(t, push(shaA)); len(r) != 1 || !r[0].Skipped {
		t.Fatalf("HandlePush = %+v, want the commit skipped", r)
	}
	if open, err := h.svc.Open(t.Context(), 10); err != nil || len(open) != 0 {
		t.Fatalf("Open = %+v, %v, want no open commits", open, err)
	}
	if r := h.reevaluate(t, shaA); len(r) != 0 {
		t.Errorf("Reevaluate of a skipped commit = %+v, want nothing", r)
	}
	if r := h.deliver(t, push(shaA)); len(r) != 1 || r[0].Enqueued || r[0].Commit.SkippedAt == nil {
		t.Errorf("redelivered push of a skipped commit = %+v, want it left skipped", r)
	}
	if tracks, err := h.svc.TracksHead(t.Context(), "example-user/blog", "main", shaA); err != nil || !tracks {
		t.Errorf("TracksHead = %v, %v, want the skipped head tracked", tracks, err)
	}
	if h.changes.callCount() != 1 || len(h.commits.queue.all()) != 0 {
		t.Errorf("compared %d times and enqueued %d, want 1 and 0", h.changes.callCount(), len(h.commits.queue.all()))
	}

	h.checks.set("example-user/blog", shaB, green("test"))
	h.changes.set(shaBase, shaB, github.ComparisonAhead, changed("README.md", "main.go")...)
	if r := h.push(t, push(shaB)); len(r) != 1 || !r[0].Enqueued {
		t.Fatalf("HandlePush of a code change after a skip = %+v, want it enqueued", r)
	}
	if row := h.commits.get(1); row.SupersededByID != nil || row.SkippedAt == nil {
		t.Errorf("skipped commit after a newer push = %+v, want it skipped and not superseded", row)
	}
}

func TestBlockBeatsSkip(t *testing.T) {
	t.Parallel()

	app := defaultIgnoreApp("prod")
	h := newSkipHarness(t, app)
	h.deployed(app.Target, shaBase)
	h.checks.set("example-user/blog", shaA, green("test"))
	h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("README.md")...)
	h.commits.blocks.block(core.Block{ID: 4, Target: app.Target, Commit: core.Commit{SHA: shaA}, CreatedBy: "user:alice"})

	r := h.push(t, push(shaA))
	if len(r) != 1 || r[0].Skipped || r[0].Enqueued || r[0].Blocked == nil {
		t.Fatalf("HandlePush = %+v, want the commit blocked and not skipped", r)
	}
	if row := h.commits.get(1); !row.Open() || row.SkippedAt != nil {
		t.Errorf("tracked commit = %+v, want it open and not skipped", row)
	}
	if got := h.observer.skipped(); len(got) != 0 {
		t.Errorf("observed skips %v, want none", got)
	}

	h.commits.blocks.unblock(app.Target, shaA)
	if r := h.reevaluate(t, shaA); len(r) != 1 || !r[0].Skipped {
		t.Errorf("Reevaluate once unblocked = %+v, want the commit skipped", r)
	}
}

func TestSkipDoesNotDetectMigrations(t *testing.T) {
	t.Parallel()

	app := defaultIgnoreApp("prod")
	app.Migrations = &intake.MigrationPolicy{Trailer: true}
	h := newSkipHarness(t, app)
	h.deployed(app.Target, shaBase)
	h.checks.set("example-user/blog", shaA, green("test"))
	h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("docs/index.md")...)

	if r := h.push(t, push(shaA)); len(r) != 1 || !r[0].Skipped {
		t.Fatalf("HandlePush = %+v, want the commit skipped", r)
	}
	if ranges, commits, pulls := h.migrations.counts(); ranges != 0 || commits != 1 || pulls != 1 {
		t.Errorf("a skipped commit read %d ranges, %d commits and %d pull lists; want only its own commit and pull requests to describe it", ranges, commits, pulls)
	}
}

func TestChangeToMigrationPathIsNeverSkipped(t *testing.T) {
	t.Parallel()

	app := defaultIgnoreApp("prod")
	app.Migrations = &intake.MigrationPolicy{Paths: []string{"db/migrations/**"}}
	h := newSkipHarness(t, app)
	h.deployed(app.Target, shaBase)
	h.checks.set("example-user/blog", shaA, green("test"))
	h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("db/migrations/README.md")...)

	r := h.push(t, push(shaA))
	if len(r) != 1 || r[0].Skipped || !r[0].Enqueued {
		t.Fatalf("HandlePush = %+v, want the commit enqueued", r)
	}
}

func TestAppsWithoutIgnorePathsNeverCompare(t *testing.T) {
	t.Parallel()

	app := blogApp("prod")
	h := newSkipHarness(t, app)
	h.deployed(app.Target, shaBase)
	h.checks.set("example-user/blog", shaA, green("test"))
	h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("README.md")...)

	if r := h.push(t, push(shaA)); len(r) != 1 || !r[0].Enqueued {
		t.Fatalf("HandlePush = %+v, want the commit enqueued", r)
	}
	if h.changes.callCount() != 0 {
		t.Errorf("compared %d times, want 0", h.changes.callCount())
	}
}

func TestAppsSharingABaselineCompareOnce(t *testing.T) {
	t.Parallel()

	staging, prod := defaultIgnoreApp("staging"), defaultIgnoreApp("prod")
	h := newSkipHarness(t, staging, prod)
	h.deployed(staging.Target, shaBase)
	h.deployed(prod.Target, shaBase)
	h.checks.set("example-user/blog", shaA, green("test"))
	h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("README.md")...)

	r := h.push(t, push(shaA))
	if len(r) != 2 || !r[0].Skipped || !r[1].Skipped {
		t.Fatalf("HandlePush = %+v, want both apps skipped", r)
	}
	if h.changes.callCount() != 1 {
		t.Errorf("compared %d times, want 1", h.changes.callCount())
	}
	if got := h.observer.skipped(); !slices.Equal(got, []string{"blog-staging", "blog-prod"}) {
		t.Errorf("observed skips %v", got)
	}
}

func TestGitHubSkipEndToEnd(t *testing.T) {
	t.Parallel()

	srv, gh := newGitHub(t)
	repo := srv.AddRepo("example-user", "blog", 7)
	base := repo.Seed("main", "main.go", "1")
	docs := repo.Commit("main", "docs", map[string]string{"README.md": "hello", "docs/setup.md": "steps"})
	code := repo.Commit("main", "code", map[string]string{"main.go": "2"})

	app := defaultIgnoreApp("prod")
	app.Repository = "example-user/blog"
	commits := newFakeCommits()
	checks := newFakeChecks()
	branches := newFakeBranches()
	baselines := &fakeBaselines{deployed: map[core.Target]core.Commit{app.Target: {Repository: "example-user/blog", SHA: base}}}
	svc, err := intake.New(intake.Options{Apps: []intake.App{app}, Commits: commits, Checks: checks, Branches: branches, Changes: gh, Baselines: baselines})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, step := range []struct {
		sha         string
		wantSkipped bool
	}{{docs, true}, {code, false}} {
		checks.set("example-user/blog", step.sha, green("test"))
		branches.set("example-user/blog", "main", step.sha)
		results, err := svc.HandlePush(t.Context(), intake.Push{Repository: "example-user/blog", Branch: "main", SHA: step.sha, Source: core.SourceWebhook, PushedBy: "octocat"})
		if err != nil || len(results) != 1 || results[0].Skipped != step.wantSkipped || results[0].Enqueued == step.wantSkipped {
			t.Fatalf("HandlePush(%s) = %+v, %v, want skipped %v", step.sha[:7], results, err, step.wantSkipped)
		}
	}
}
