package intake_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest/apptest"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

func newGitHub(t *testing.T) (*githubtest.Server, intake.GitHub) {
	t.Helper()
	srv := githubtest.NewServer(t)
	return srv, intake.GitHub{Clients: apptest.New(t, srv)}
}

func TestGitHubChecks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		names      []string
		wantCalls  int64
		wantRuns   []int64
		wantSuites int
		wantState  core.ChecksState
	}{
		{name: "every check with suites", wantCalls: 3, wantRuns: []int64{2, 3}, wantSuites: 2, wantState: core.ChecksPending},
		{name: "one required check", names: []string{"test"}, wantCalls: 2, wantRuns: []int64{2}, wantState: core.ChecksSuccess},
		{name: "required checks deduplicated", names: []string{"test", "lint", "test"}, wantCalls: 3, wantRuns: []int64{2, 3}, wantState: core.ChecksPending},
		{name: "required status only", names: []string{"ci/legacy"}, wantCalls: 2, wantState: core.ChecksSuccess},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, gh := newGitHub(t)
			srv.Install("Example-User", "blog", 7)
			srv.SetCheckRuns("example-user", "blog", shaA,
				githubtest.CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "failure", AppSlug: "github-actions"},
				githubtest.CheckRun{ID: 2, Name: "test", Status: "completed", Conclusion: "success", AppSlug: "github-actions"},
				githubtest.CheckRun{ID: 3, Name: "lint", Status: "in_progress", AppSlug: "github-actions"},
			)
			srv.SetStatuses("example-user", "blog", shaA, githubtest.Status{Context: "ci/legacy", State: "success"})
			srv.SetCheckSuites("example-user", "blog", shaA,
				githubtest.CheckSuite{ID: 10, Status: "completed", Conclusion: "success", LatestCheckRunsCount: 1, AppSlug: "github-actions"},
				githubtest.CheckSuite{ID: 11, Status: "in_progress", LatestCheckRunsCount: 1, AppSlug: "github-actions"},
			)

			snapshot, err := gh.Checks(t.Context(), "Example-User/blog", shaA, tt.names)
			if err != nil {
				t.Fatalf("Checks: %v", err)
			}
			if got := srv.ChecksCalls(); got != tt.wantCalls {
				t.Errorf("made %d API calls, want %d", got, tt.wantCalls)
			}
			var runs []int64
			for _, r := range snapshot.CheckRuns {
				runs = append(runs, r.ID)
			}
			if len(runs) != len(tt.wantRuns) || len(snapshot.Statuses) != 1 || len(snapshot.Suites) != tt.wantSuites {
				t.Errorf("snapshot = %+v, want runs %v and %d suites", snapshot, tt.wantRuns, tt.wantSuites)
			}
			for i := range min(len(runs), len(tt.wantRuns)) {
				if runs[i] != tt.wantRuns[i] {
					t.Errorf("runs = %v, want %v", runs, tt.wantRuns)
				}
			}
			if state, _ := intake.Evaluate(tt.names, snapshot); state != tt.wantState {
				t.Errorf("Evaluate = %s, want %s", state, tt.wantState)
			}
		})
	}
}

func TestGitHubChecksErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		repository string
		sha        string
		wantIs     error
		wantStatus int
	}{
		{name: "not installed", repository: "example-user/private", sha: shaA, wantIs: github.ErrNotInstalled},
		{name: "invalid owner", repository: "-bad/blog", sha: shaA, wantIs: github.ErrInvalidRepository},
		{name: "not owner/name", repository: "blog", sha: shaA},
		{name: "unknown commit", repository: "example-user/blog", sha: shaB, wantStatus: http.StatusUnprocessableEntity},
		{name: "invalid SHA", repository: "example-user/blog", sha: "HEAD", wantIs: github.ErrInvalidCommitSHA},
	}
	for _, tt := range tests {
		for _, names := range [][]string{nil, {"test"}} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				srv, gh := newGitHub(t)
				srv.Install("example-user", "blog", 7)
				srv.SetCheckRuns("example-user", "blog", shaA)
				_, err := gh.Checks(t.Context(), tt.repository, tt.sha, names)
				assertGitHubError(t, err, tt.wantIs, tt.wantStatus)
			})
		}
	}
}

func TestGitHubCheckRuns(t *testing.T) {
	t.Parallel()

	srv, gh := newGitHub(t)
	srv.Install("example-org", "gitops", 7)
	srv.SetCheckRuns("example-org", "gitops", shaA,
		githubtest.CheckRun{ID: 1, Name: "converge / apply", Status: "completed", Conclusion: "cancelled", StartedAt: "2026-02-03T04:05:06Z", AppSlug: "github-actions"},
		githubtest.CheckRun{ID: 2, Name: "converge / apply", Status: "completed", Conclusion: "success", StartedAt: "2026-02-03T04:15:06Z", AppSlug: "github-actions"},
		githubtest.CheckRun{ID: 3, Name: "lint", Status: "completed", Conclusion: "success", AppSlug: "github-actions"},
	)
	runs, err := gh.CheckRuns(t.Context(), "Example-Org/gitops", shaA, "converge / apply")
	if err != nil {
		t.Fatalf("CheckRuns: %v", err)
	}
	if len(runs) != 2 || runs[0].ID != 1 || runs[1].ID != 2 || runs[1].StartedAt != "2026-02-03T04:15:06Z" {
		t.Errorf("CheckRuns = %+v, want every run of the name, earlier ones included", runs)
	}
	_, err = gh.CheckRuns(t.Context(), "example-org/private", shaA, "converge / apply")
	assertGitHubError(t, err, github.ErrNotInstalled, 0)
}

func TestGitHubBranchHead(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		repository string
		branch     string
		want       string
		wantErr    bool
		wantIs     error
	}{
		{name: "head", repository: "Example-User/blog", branch: "main", want: shaA},
		{name: "nested branch", repository: "example-user/blog", branch: "release/1.x", want: shaB},
		{name: "missing branch", repository: "example-user/blog", branch: "gone"},
		{name: "not installed", repository: "example-user/private", branch: "main", wantErr: true, wantIs: github.ErrNotInstalled},
		{name: "not owner/name", repository: "blog", branch: "main", wantErr: true},
		{name: "invalid branch", repository: "example-user/blog", branch: "../main", wantErr: true, wantIs: github.ErrInvalidBranch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, gh := newGitHub(t)
			srv.Install("example-user", "blog", 7)
			srv.SetBranch("example-user", "blog", "main", shaA)
			srv.SetBranch("example-user", "blog", "release/1.x", shaB)
			head, err := gh.BranchHead(t.Context(), tt.repository, tt.branch)
			if !tt.wantErr {
				if err != nil || head != tt.want {
					t.Errorf("BranchHead = %q, %v, want %q", head, err, tt.want)
				}
				return
			}
			assertGitHubError(t, err, tt.wantIs, 0)
		})
	}
}

func TestGitHubReadsWithReadOnlyTokensAndWritesOnlyStatuses(t *testing.T) {
	t.Parallel()

	srv, gh := newGitHub(t)
	srv.Install("example-user", "blog", 7)
	srv.SetBranch("example-user", "blog", "main", shaA)
	srv.SetCheckRuns("example-user", "blog", shaA, githubtest.CheckRun{ID: 1, Name: "build", Status: "completed", Conclusion: "success"})
	if _, err := gh.BranchHead(t.Context(), "example-user/blog", "main"); err != nil {
		t.Fatalf("BranchHead: %v", err)
	}
	if _, err := gh.Checks(t.Context(), "example-user/blog", shaA, nil); err != nil {
		t.Fatalf("Checks: %v", err)
	}
	if _, err := gh.CheckRuns(t.Context(), "example-user/blog", shaA, "build"); err != nil {
		t.Fatalf("CheckRuns: %v", err)
	}
	if err := gh.CreateCommitStatus(t.Context(), "example-user/blog", shaA, github.CommitStatusRequest{State: github.CommitStatusPending, Context: "doorstep/blog/blocked"}); err != nil {
		t.Fatalf("CreateCommitStatus: %v", err)
	}
	srv.CheckMints(t,
		githubtest.Mint{InstallationID: 7, Repositories: []string{"blog"}, Permissions: githubtest.Permissions{
			"checks": "read", "contents": "read", "metadata": "read", "pull_requests": "read", "statuses": "read",
		}},
		githubtest.Mint{InstallationID: 7, Repositories: []string{"blog"}, Permissions: githubtest.Permissions{"metadata": "read", "statuses": "write"}},
	)
}

func assertGitHubError(t *testing.T, err error, wantIs error, wantStatus int) {
	t.Helper()
	if err == nil {
		t.Fatal("call succeeded, want an error")
	}
	if wantIs != nil && !errors.Is(err, wantIs) {
		t.Errorf("error = %v, want %v", err, wantIs)
	}
	if wantStatus != 0 {
		var apiErr *github.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != wantStatus {
			t.Errorf("error = %v, want API status %d", err, wantStatus)
		}
	}
}

func TestPollerSharesGitHubReadsWithinACycle(t *testing.T) {
	t.Parallel()

	srv, gh := newGitHub(t)
	srv.Install("example-user", "blog", 7)
	srv.SetBranch("example-user", "blog", "main", shaA)
	fake := &fakeIntake{}
	fake.onTracksHead = func(ctx context.Context) {
		if head, err := gh.BranchHead(ctx, "Example-User/blog", "main"); err != nil || head != shaA {
			t.Errorf("BranchHead in the cycle = %q, %v, want %s", head, err, shaA)
		}
	}
	poller, err := intake.NewPoller(intake.PollerOptions{
		Apps:     []intake.App{blogApp("staging"), blogApp("prod")},
		Intake:   fake,
		Branches: gh,
		Claims:   &fakeClaims{},
		Interval: time.Minute,
	})
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}
	for range 2 {
		if err := poller.RunOnce(t.Context()); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
	}
	if got := srv.BranchCalls(); got != 2 {
		t.Errorf("branch reads = %d, want one per cycle, shared by the poller and what it hands the head to", got)
	}
	if got := srv.Usage(7); got.Charged != 1 || got.NotModified != 1 {
		t.Errorf("usage = %+v, want the second cycle's read answered 304", got)
	}
}

func TestPushIsCheckedAgainstTheBranchHeadEvenInsideASharedReadCycle(t *testing.T) {
	t.Parallel()

	srv, gh := newGitHub(t)
	srv.Install("example-user", "blog", 7)
	srv.SetBranch("example-user", "blog", "main", shaA)
	commits := newFakeCommits()
	svc, err := intake.New(intake.Options{
		Apps:     []intake.App{blogApp("prod")},
		Commits:  commits,
		Checks:   newFakeChecks(),
		Branches: gh,
		Now:      newTickingClock().Now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := gh.BranchHead(t.Context(), "example-user/blog", "main"); err != nil {
		t.Fatalf("BranchHead: %v", err)
	}
	cycle := github.ShareReads(t.Context())
	if head, err := gh.BranchHead(cycle, "Example-User/blog", "main"); err != nil || head != shaA {
		t.Fatalf("BranchHead = %q, %v, want %q", head, err, shaA)
	}
	srv.SetBranch("example-user", "blog", "main", shaB)

	results, err := svc.HandlePush(cycle, push(shaA))
	if err != nil {
		t.Fatalf("HandlePush: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("HandlePush of the superseded head = %+v, want it ignored as stale", results)
	}
	if rows, _ := commits.Tracked(t.Context(), "example-user/blog", shaA); len(rows) != 0 {
		t.Errorf("tracked %+v, want nothing for the commit that is no longer the head", rows)
	}
}
