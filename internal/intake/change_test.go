package intake_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

func TestEnqueuedDeploymentDescribesItsChange(t *testing.T) {
	t.Parallel()

	prod := core.Target{App: "blog-prod", Environment: "prod"}
	tests := []struct {
		name        string
		app         intake.App
		setup       func(h *migrationHarness)
		want        core.Change
		wantCommits int
		wantPulls   int
	}{
		{
			name: "merged pull request into the branch",
			app:  blogApp("prod"),
			setup: func(h *migrationHarness) {
				h.source.pulls[shaA] = []github.CommitPullRequest{
					{Number: 3, Title: "Other base", Merged: true, BaseRef: "release"},
					{Number: 4, Title: "Open one", BaseRef: "main"},
					{Number: 5, Title: "Fix\nlogin <b>now</b>", Merged: true, BaseRef: "main"},
				}
			},
			want:      core.Change{PullNumber: 5, PullTitle: "Fix login <b>now</b>"},
			wantPulls: 1,
		},
		{
			name: "direct push",
			app:  blogApp("prod"),
			setup: func(h *migrationHarness) {
				h.source.commits[shaA] = github.CommitInfo{SHA: shaA, Message: "Bump deps\n\nSigned-off-by: x"}
			},
			want:        core.Change{Subject: "Bump deps"},
			wantCommits: 1, wantPulls: 1,
		},
		{
			name: "reuses the range migration detection read",
			app:  migratingApp("prod", labelsAndTrailer()),
			setup: func(h *migrationHarness) {
				h.baselines.commits[prod] = core.Commit{Repository: "example-user/blog", SHA: shaBase}
				h.source.ranges[shaBase+"..."+shaA] = github.CommitRange{Status: github.ComparisonAhead, Total: 2, Commits: []github.CommitInfo{
					{SHA: shaMid, Message: "earlier"},
					{SHA: shaA, Message: "Add column (#9)\n\nbody"},
				}}
				h.source.pulls[shaA] = []github.CommitPullRequest{{Number: 9, Title: "Add column", Merged: true, BaseRef: "main"}}
			},
			want:      core.Change{Subject: "Add column (#9)", PullNumber: 9, PullTitle: "Add column"},
			wantPulls: 2,
		},
		{
			name: "unreadable GitHub still enqueues",
			app:  blogApp("prod"),
			setup: func(h *migrationHarness) {
				h.source.pullsErr = errors.New("boom")
				h.source.commitErr = errors.New("boom")
			},
			wantCommits: 1, wantPulls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newMigrationHarness(t, tt.app)
			h.checks.set("example-user/blog", shaA, green("test"))
			tt.setup(h)

			results := h.push(t, push(shaA))
			if len(results) != 1 || !results[0].Enqueued {
				t.Fatalf("HandlePush = %+v, want one enqueued result", results)
			}
			if got := h.commits.queue.all()[0].Change; got != tt.want {
				t.Errorf("Change = %+v, want %+v", got, tt.want)
			}
			if _, commits, pulls := h.source.counts(); commits != tt.wantCommits || pulls != tt.wantPulls {
				t.Errorf("reads = %d commits, %d pull lists; want %d, %d", commits, pulls, tt.wantCommits, tt.wantPulls)
			}
		})
	}
}

func TestInspectForManualDeploys(t *testing.T) {
	t.Parallel()

	plain := blogApp("prod")
	h := newMigrationHarness(t, plain)
	h.source.pulls[shaA] = []github.CommitPullRequest{{Number: 2, Title: "Ship it", Merged: true, BaseRef: "main"}}
	commit := core.Commit{Repository: plain.Repository, SHA: shaA}
	flag, change, err := h.svc.Inspect(t.Context(), plain.Target, commit)
	if err != nil || flag.Flagged || change != (core.Change{PullNumber: 2, PullTitle: "Ship it"}) {
		t.Errorf("Inspect = %+v, %+v, %v", flag, change, err)
	}
	if _, _, err := h.svc.Inspect(t.Context(), core.AppTarget("unknown"), commit); err == nil {
		t.Error("Inspect of an unfollowed app succeeded")
	}

	migrating := migratingApp("prod", labelsAndTrailer())
	h = newMigrationHarness(t, migrating)
	h.source.commits[shaA] = github.CommitInfo{SHA: shaA, Message: "Add column\n\nDoorstep-Migration: true"}
	flag, change, err = h.svc.Inspect(t.Context(), migrating.Target, commit)
	if err != nil || !flag.Flagged || change != (core.Change{Subject: "Add column"}) {
		t.Errorf("Inspect = %+v, %+v, %v", flag, change, err)
	}
	if ranges, commits, pulls := h.source.counts(); ranges != 0 || commits != 1 || pulls != 1 {
		t.Errorf("reads = %d ranges, %d commits, %d pull lists; want the head read once and shared", ranges, commits, pulls)
	}

	h.source.commitErr = errors.New("502")
	if _, _, err := h.svc.Inspect(t.Context(), migrating.Target, commit); err == nil {
		t.Error("Inspect hid a migration detection failure")
	}
}

func TestDescribePrefersThePullRequestThatMergedTheCommit(t *testing.T) {
	t.Parallel()

	h := newMigrationHarness(t, blogApp("prod"))
	h.checks.set("example-user/blog", shaA, green("test"))
	h.source.pulls[shaA] = []github.CommitPullRequest{
		{Number: 8, Title: "Sync release into main", Merged: true, BaseRef: "main", MergeCommitSHA: shaMid},
		{Number: 9, Title: "Fix login", Merged: true, BaseRef: "main", MergeCommitSHA: strings.ToUpper(shaA)},
	}
	if results := h.push(t, push(shaA)); len(results) != 1 || !results[0].Enqueued {
		t.Fatalf("HandlePush = %+v, want one enqueued result", results)
	}
	if got := h.commits.queue.all()[0].Change; got != (core.Change{PullNumber: 9, PullTitle: "Fix login"}) {
		t.Errorf("Change = %+v, want PR #9", got)
	}
}
