package intake_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

var shaOld = strings.Repeat("9", 40)

func newPromotedMigrationHarness(t *testing.T, policy intake.MigrationPolicy) *migrationHarness {
	t.Helper()
	app := promotedApp()
	app.Migrations = &policy
	h := &migrationHarness{
		harness:   &harness{commits: newFakeCommits(), checks: newFakeChecks(), branches: newFakeBranches()},
		source:    newFakeMigrations(),
		changes:   newFakeChanges(),
		baselines: &fakeBaselines{commits: map[core.Target]core.Commit{}, unreleased: map[core.Target][]core.DeploymentNumber{}},
		observer:  &fakeObserver{},
	}
	svc, err := intake.New(intake.Options{
		Apps: []intake.App{app}, Commits: h.commits, Checks: h.checks, Branches: h.branches,
		Migrations: h.source, Changes: h.changes, Baselines: h.baselines, Observer: h.observer,
		Candidates: &fakeCandidates{candidates: map[string]bool{shaA: true}}, Deployments: &fakeDeployments{},
		Now: newTickingClock().Now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h.svc = svc
	h.checks.set("example-user/blog", shaA, green("lint"))
	return h
}

func TestPromotedMigrationFlagsOnlyTheAppsOwnChanges(t *testing.T) {
	t.Parallel()

	ntfy := core.AppTarget("ntfy")
	since := func(h *migrationHarness, commits ...github.CommitInfo) {
		h.baselines.commits[ntfy] = core.Commit{Repository: "example-user/blog", SHA: shaBase}
		released := []github.CommitInfo{{SHA: shaOld}}
		h.source.paths[shaBase+" apps/ntfy"] = released
		listed := slices.Clone(commits)
		slices.Reverse(listed)
		h.source.paths[shaA+" apps/ntfy"] = append(listed, released...)
	}
	appCommits := func(n int) []github.CommitInfo {
		commits := make([]github.CommitInfo, n)
		for i := range commits {
			commits[i] = github.CommitInfo{SHA: fmt.Sprintf("%040x", i+1)}
		}
		return commits
	}
	touching := func(paths ...string) github.CommitChanges {
		return github.CommitChanges{Files: changed(paths...)}
	}
	tests := []struct {
		name       string
		policy     intake.MigrationPolicy
		setup      func(h *migrationHarness)
		wantReason string
		wantFiles  []string
	}{
		{
			name:   "trailer on a commit that changes the app",
			policy: intake.MigrationPolicy{Trailer: true},
			setup: func(h *migrationHarness) {
				since(h, github.CommitInfo{SHA: shaMid, Message: "bump argo-cd\n\nDoorstep-Migration: true"}, github.CommitInfo{SHA: shaA})
				h.source.files[shaMid] = touching("README.md", "apps/ntfy/Chart.lock")
			},
			wantReason: "trailer Doorstep-Migration in ccccccc",
			wantFiles:  []string{shaMid},
		},
		{
			name:   "trailer on a commit that changes only ignored files of the app",
			policy: intake.MigrationPolicy{Trailer: true},
			setup: func(h *migrationHarness) {
				since(h, github.CommitInfo{SHA: shaMid, Message: "document\n\nDoorstep-Migration: true"}, github.CommitInfo{SHA: shaA})
				h.source.files[shaMid] = touching("apps/ntfy/README.md", "apps/traefik/Chart.lock")
			},
			wantFiles: []string{shaMid},
		},
		{
			name:   "many commits elsewhere in the repository are not inspected",
			policy: intake.MigrationPolicy{Trailer: true},
			setup: func(h *migrationHarness) {
				since(h, github.CommitInfo{SHA: shaA})
				h.source.ranges[shaBase+"..."+shaA] = github.CommitRange{Status: github.ComparisonAhead, Total: 200, Commits: []github.CommitInfo{{SHA: shaA}}}
			},
		},
		{
			name:   "more app commits than the limit",
			policy: intake.MigrationPolicy{Trailer: true},
			setup: func(h *migrationHarness) {
				since(h, appCommits(intake.MaxMigrationRange+1)...)
			},
			wantReason: "51 commits changed the app since the last release, too many to inspect",
		},
		{
			name:   "a full page without the last release",
			policy: intake.MigrationPolicy{Trailer: true},
			setup: func(h *migrationHarness) {
				since(h)
				h.source.paths[shaA+" apps/ntfy"] = appCommits(github.MaxPathCommits)
			},
			wantReason: "at least 100 commits changed apps/ntfy since the last release, too many to inspect",
		},
		{
			name:   "last release unknown to GitHub inspects the head commit",
			policy: intake.MigrationPolicy{Trailer: true},
			setup: func(h *migrationHarness) {
				since(h)
				h.source.pathsErr[shaBase] = fmt.Errorf("list: %w", github.ErrCommitNotFound)
				h.source.commits[shaA] = github.CommitInfo{SHA: shaA, Message: "Doorstep-Migration: true"}
				h.source.files[shaA] = touching("apps/ntfy/values.yaml")
			},
			wantReason: "trailer Doorstep-Migration in aaaaaaa",
			wantFiles:  []string{shaA},
		},
		{
			name:   "label on a pull request that changes the app",
			policy: intake.MigrationPolicy{Labels: []string{"crd-upgrade"}},
			setup: func(h *migrationHarness) {
				since(h, github.CommitInfo{SHA: shaMid}, github.CommitInfo{SHA: shaA})
				h.source.pulls[shaMid] = []github.CommitPullRequest{mergedPull(31, "crd-upgrade")}
				h.source.files[shaMid] = touching("apps/ntfy/crds/crd.yaml")
			},
			wantReason: "label crd-upgrade on #31 (ccccccc)",
			wantFiles:  []string{shaMid},
		},
		{
			name:   "label on a pull request that changes only another app",
			policy: intake.MigrationPolicy{Labels: []string{"crd-upgrade"}},
			setup: func(h *migrationHarness) {
				since(h, github.CommitInfo{SHA: shaMid}, github.CommitInfo{SHA: shaA})
				h.source.pulls[shaMid] = []github.CommitPullRequest{mergedPull(31, "crd-upgrade")}
				h.source.files[shaMid] = touching("apps/traefik/crds/crd.yaml")
			},
			wantFiles: []string{shaMid},
		},
		{
			name:   "a file moved out of the app counts",
			policy: intake.MigrationPolicy{Trailer: true},
			setup: func(h *migrationHarness) {
				since(h, github.CommitInfo{SHA: shaA, Message: "Doorstep-Migration: true"})
				h.source.files[shaA] = github.CommitChanges{Files: []github.ChangedFile{{Path: "attic/crd.yaml", PreviousPath: "apps/ntfy/crd.yaml"}}}
			},
			wantReason: "trailer Doorstep-Migration in aaaaaaa",
			wantFiles:  []string{shaA},
		},
		{
			name:   "unflagged commits never have their files read",
			policy: intake.MigrationPolicy{Labels: []string{"crd-upgrade"}, Trailer: true},
			setup: func(h *migrationHarness) {
				since(h, github.CommitInfo{SHA: shaMid}, github.CommitInfo{SHA: shaA})
			},
		},
		{
			name:   "a commit with a trailer and a label is read once",
			policy: intake.MigrationPolicy{Labels: []string{"crd-upgrade"}, Trailer: true},
			setup: func(h *migrationHarness) {
				since(h, github.CommitInfo{SHA: shaA, Message: "Doorstep-Migration: true"})
				h.source.pulls[shaA] = []github.CommitPullRequest{mergedPull(31, "crd-upgrade")}
				h.source.files[shaA] = touching("apps/ntfy/Chart.lock")
			},
			wantReason: "label crd-upgrade on #31 (aaaaaaa); trailer Doorstep-Migration in aaaaaaa",
			wantFiles:  []string{shaA},
		},
		{
			name:   "too many files to tell counts",
			policy: intake.MigrationPolicy{Trailer: true},
			setup: func(h *migrationHarness) {
				since(h, github.CommitInfo{SHA: shaA, Message: "Doorstep-Migration: true"})
				h.source.files[shaA] = github.CommitChanges{Files: changed("apps/traefik/a.yaml"), Truncated: true}
			},
			wantReason: "trailer Doorstep-Migration in aaaaaaa",
			wantFiles:  []string{shaA},
		},
		{
			name:   "files unknown to GitHub count",
			policy: intake.MigrationPolicy{Trailer: true},
			setup: func(h *migrationHarness) {
				since(h, github.CommitInfo{SHA: shaA, Message: "Doorstep-Migration: true"})
				h.source.filesErr = fmt.Errorf("files: %w", github.ErrCommitNotFound)
			},
			wantReason: "trailer Doorstep-Migration in aaaaaaa",
			wantFiles:  []string{shaA},
		},
		{
			name:   "first deploy inspects the head commit",
			policy: intake.MigrationPolicy{Trailer: true},
			setup: func(h *migrationHarness) {
				h.source.commits[shaA] = github.CommitInfo{SHA: shaA, Message: "Doorstep-Migration: true"}
				h.source.files[shaA] = touching("apps/ntfy/values.yaml")
			},
			wantReason: "trailer Doorstep-Migration in aaaaaaa",
			wantFiles:  []string{shaA},
		},
		{
			name:   "changed path inside the app",
			policy: intake.MigrationPolicy{Paths: []string{"apps/ntfy/Chart.lock"}},
			setup: func(h *migrationHarness) {
				h.baselines.commits[ntfy] = core.Commit{Repository: "example-user/blog", SHA: shaBase}
				h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("apps/ntfy/Chart.lock", "apps/traefik/Chart.lock")...)
			},
			wantReason: "changed apps/ntfy/Chart.lock",
		},
		{
			name:   "matching path outside the app",
			policy: intake.MigrationPolicy{Paths: []string{"**/Chart.lock", "**/crds/**"}},
			setup: func(h *migrationHarness) {
				h.baselines.commits[ntfy] = core.Commit{Repository: "example-user/blog", SHA: shaBase}
				h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("apps/traefik/Chart.lock", "apps/traefik/crds/a.yaml", "apps/ntfy/values.yaml")...)
			},
		},
		{
			name:   "matching path anywhere in the app",
			policy: intake.MigrationPolicy{Paths: []string{"**/crds/**"}},
			setup: func(h *migrationHarness) {
				h.baselines.commits[ntfy] = core.Commit{Repository: "example-user/blog", SHA: shaBase}
				h.changes.set(shaBase, shaA, github.ComparisonAhead, changed("apps/traefik/crds/a.yaml", "apps/ntfy/charts/x/crds/b.yaml")...)
			},
			wantReason: "changed apps/ntfy/charts/x/crds/b.yaml",
		},
		{
			name:       "no earlier deploy to compare paths with",
			policy:     intake.MigrationPolicy{Paths: []string{"apps/ntfy/Chart.lock"}},
			setup:      func(*migrationHarness) {},
			wantReason: "no earlier deploy from example-user/blog to compare changed files with",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newPromotedMigrationHarness(t, tt.policy)
			tt.setup(h)

			results := h.push(t, push(shaA))
			if len(results) != 1 || !results[0].Enqueued {
				t.Fatalf("HandlePush = %+v, want one enqueued result", results)
			}
			d := h.commits.queue.all()[0]
			if !d.Promoted() || d.Migration != (tt.wantReason != "") || d.MigrationReason != tt.wantReason {
				t.Errorf("deployment promoted %v migration = %v %q, want reason %q", d.Promoted(), d.Migration, d.MigrationReason, tt.wantReason)
			}
			if got := h.source.filesReads(); !slices.Equal(got, tt.wantFiles) {
				t.Errorf("commit file reads = %v, want %v", got, tt.wantFiles)
			}
			if ranges, _, _ := h.source.counts(); ranges != 0 {
				t.Errorf("read %d repository-wide commit ranges, want none for a promoted app", ranges)
			}
		})
	}
}

func TestPromotedMigrationWaitsWhenAppCommitsCannotBeListed(t *testing.T) {
	t.Parallel()

	h := newPromotedMigrationHarness(t, intake.MigrationPolicy{Trailer: true})
	h.baselines.commits[core.AppTarget("ntfy")] = core.Commit{Repository: "example-user/blog", SHA: shaBase}
	h.source.pathsErr[shaA] = errBoom
	h.branches.set("example-user/blog", "main", shaA)

	results, err := h.svc.HandlePush(t.Context(), push(shaA))
	if !errors.Is(err, errBoom) || len(results) != 1 || results[0].Enqueued {
		t.Fatalf("HandlePush = %+v, %v; want nothing enqueued and %v", results, err, errBoom)
	}

	delete(h.source.pathsErr, shaA)
	h.source.paths[shaA+" apps/ntfy"] = []github.CommitInfo{{SHA: shaA, Message: "Doorstep-Migration: true"}}
	h.source.files[shaA] = github.CommitChanges{Files: changed("apps/ntfy/Chart.lock")}
	if results := h.poll(t); len(results) != 1 || !results[0].Enqueued {
		t.Fatalf("poll after GitHub recovered = %+v, want enqueued", results)
	}
	if d := h.commits.queue.all()[0]; !d.Migration || d.MigrationReason != "trailer Doorstep-Migration in aaaaaaa" {
		t.Errorf("deployment migration = %v %q", d.Migration, d.MigrationReason)
	}
	if n := h.source.pathReads(); n != 3 {
		t.Errorf("path commit lists read = %d, want the failed head list, then head and base", n)
	}
}

func TestPromotedMigrationFailsClosedWhenCommitFilesFail(t *testing.T) {
	t.Parallel()

	h := newPromotedMigrationHarness(t, intake.MigrationPolicy{Trailer: true})
	h.source.commits[shaA] = github.CommitInfo{SHA: shaA, Message: "Doorstep-Migration: true"}
	h.source.filesErr = errBoom
	h.branches.set("example-user/blog", "main", shaA)

	results, err := h.svc.HandlePush(t.Context(), push(shaA))
	if !errors.Is(err, errBoom) {
		t.Fatalf("HandlePush error = %v, want %v", err, errBoom)
	}
	if len(results) != 1 || results[0].Enqueued || len(h.commits.queue.all()) != 0 {
		t.Fatalf("HandlePush = %+v, want nothing enqueued while the commit's files are unknown", results)
	}
	if got := h.observer.failedDetections(); !slices.Equal(got, []string{"ntfy"}) {
		t.Errorf("failed detections observed = %v, want [ntfy]", got)
	}

	h.source.filesErr = nil
	h.source.files[shaA] = github.CommitChanges{Files: changed("apps/ntfy/Chart.lock")}
	if results := h.poll(t); len(results) != 1 || !results[0].Enqueued {
		t.Fatalf("poll after GitHub recovered = %+v, want enqueued", results)
	}
	if d := h.commits.queue.all()[0]; !d.Migration || d.MigrationReason != "trailer Doorstep-Migration in aaaaaaa" {
		t.Errorf("deployment migration = %v %q", d.Migration, d.MigrationReason)
	}
}
