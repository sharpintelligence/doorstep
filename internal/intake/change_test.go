package intake_test

import (
	"errors"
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

func TestDescribeForManualDeploys(t *testing.T) {
	t.Parallel()

	h := newMigrationHarness(t, blogApp("prod"))
	h.source.pulls[shaA] = []github.CommitPullRequest{{Number: 2, Title: "Ship it", Merged: true, BaseRef: "main"}}
	app := blogApp("prod")
	commit := core.Commit{Repository: app.Repository, SHA: shaA}
	if got := h.svc.Describe(t.Context(), app.Target, commit); got != (core.Change{PullNumber: 2, PullTitle: "Ship it"}) {
		t.Errorf("Describe = %+v", got)
	}
	if got := h.svc.Describe(t.Context(), core.AppTarget("unknown"), commit); got.Known() {
		t.Errorf("Describe of an unfollowed app = %+v, want nothing", got)
	}
}
