package notify

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type fakeReports struct {
	mu        sync.Mutex
	marked    []core.DeploymentID
	err       error
	since     bool
	sinceErr  error
	sinceAsks int
}

func (f *fakeReports) SucceededSince(context.Context, core.DeploymentID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sinceAsks++
	return f.since, f.sinceErr
}

func (f *fakeReports) MarkGitHubReported(_ context.Context, id core.DeploymentID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.marked = append(f.marked, id)
	return f.err
}

func (f *fakeReports) ids() []core.DeploymentID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.marked)
}

func (f *githubFixture) reportingSink(t *testing.T, reports GitHubReports) *GitHub {
	t.Helper()
	sink, err := NewGitHub(GitHubOptions{Repos: f.app, Reports: reports, Apps: map[string]bool{"blog": true, "off": false}, Links: testLinks(), Now: f.clock.Now})
	if err != nil {
		t.Fatalf("NewGitHub: %v", err)
	}
	return sink
}

func TestGitHubSinkRecordsTerminalStatuses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		samples    []string
		failStatus int
		wantMarked []core.DeploymentID
	}{
		{name: "a status that is not terminal", samples: []string{"deploy-queued", "deploy-started"}},
		{name: "a terminal status", samples: []string{"deploy-started", "deploy-failed"}, wantMarked: []core.DeploymentID{42}},
		{name: "a skip with no deployment to end", samples: []string{"deploy-skipped"}, wantMarked: []core.DeploymentID{42}},
		{name: "github unavailable", samples: []string{"deploy-failed"}, failStatus: http.StatusBadGateway},
		{name: "github refuses for good", samples: []string{"deploy-failed"}, failStatus: http.StatusUnprocessableEntity, wantMarked: []core.DeploymentID{42}},
		{name: "access denied", samples: []string{"deploy-failed"}, failStatus: http.StatusForbidden, wantMarked: []core.DeploymentID{42}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newGitHubFixture(t)
			if tt.failStatus != 0 {
				f.api.setFailure(tt.failStatus)
			}
			reports := &fakeReports{}
			sink := f.reportingSink(t, reports)
			for _, name := range tt.samples {
				err := deliver(t, sink, sampleNamed(t, name))
				if (err != nil) != (tt.failStatus != 0) {
					t.Fatalf("%s: %v", name, err)
				}
			}
			if got := reports.ids(); !slices.Equal(got, tt.wantMarked) {
				t.Errorf("marked = %v, want %v", got, tt.wantMarked)
			}
		})
	}
}

func TestGitHubSinkKeepsDeliveringWhenTheMarkFails(t *testing.T) {
	t.Parallel()

	f := newGitHubFixture(t)
	sink := f.reportingSink(t, &fakeReports{err: errors.New("database is down")})
	if err := deliver(t, sink, sampleNamed(t, "deploy-succeeded")); err != nil {
		t.Fatalf("deliver: %v", err)
	}
}

func TestReportEndedPostsTheLostTerminalStatus(t *testing.T) {
	t.Parallel()

	f := newGitHubFixture(t)
	live := f.sink(t)
	for _, name := range []string{"deploy-queued", "deploy-started"} {
		if err := deliver(t, live, sampleNamed(t, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	reports := &fakeReports{}
	sink := f.reportingSink(t, reports)
	failed := *sampleNamed(t, "deploy-failed").Deployment

	posted, failures := sink.ReportEnded(t.Context(), []core.Deployment{failed})
	if posted != 1 || failures != 0 {
		t.Fatalf("ReportEnded = %d posted, %d failed; want the failure posted", posted, failures)
	}
	deployments, statuses, _, creates := f.api.snapshot()
	last := statuses[len(statuses)-1]
	if creates != 1 || len(statuses) != 3 || last.State != "failure" || last.Description != "Failed" || last.deploymentID != deployments[0].ID ||
		last.LogURL != "https://doorstep.example.com/apps/blog/deployments/12" || !last.AutoInactive {
		t.Fatalf("creates = %d, statuses = %+v; want a failure status on the existing deployment", creates, statuses)
	}
	if got := reports.ids(); !slices.Equal(got, []core.DeploymentID{42}) {
		t.Errorf("marked = %v, want 42", got)
	}

	posted, _ = sink.ReportEnded(t.Context(), []core.Deployment{failed})
	if _, again, _, _ := f.api.snapshot(); posted != 0 || len(again) != 3 {
		t.Errorf("second run posted %d, statuses = %+v; want nothing posted over a terminal status", posted, again)
	}
	if sink.cacheLen() != 0 {
		t.Errorf("cache holds %d entries after reporting", sink.cacheLen())
	}
}

func TestReportEndedStates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		sample          string
		started         string
		wantState       string
		wantDescription string
	}{
		{"deploy-succeeded", "deploy-started", "success", "Deployed"},
		{"deploy-rolled-back", "rollback-started", "success", "Rolled back #12"},
		{"rollback-failed", "rollback-started", "failure", "Rollback failed"},
		{"deploy-cancelled", "deploy-started", "inactive", "Cancelled"},
		{"deploy-superseded", "deploy-queued", "inactive", "Superseded by #14"},
		{"deploy-skipped", "deploy-queued", "inactive", "Skipped: no code changes"},
	}
	for _, tt := range tests {
		t.Run(tt.sample, func(t *testing.T) {
			t.Parallel()
			f := newGitHubFixture(t)
			if err := deliver(t, f.sink(t), sampleNamed(t, tt.started)); err != nil {
				t.Fatalf("%s: %v", tt.started, err)
			}
			if posted, failed := f.sink(t).ReportEnded(t.Context(), []core.Deployment{*sampleNamed(t, tt.sample).Deployment}); posted != 1 || failed != 0 {
				t.Fatalf("ReportEnded = %d posted, %d failed", posted, failed)
			}
			_, statuses, _, _ := f.api.snapshot()
			if last := statuses[len(statuses)-1]; len(statuses) != 2 || last.State != tt.wantState || last.Description != tt.wantDescription {
				t.Errorf("statuses = %+v, want %s %q last", statuses, tt.wantState, tt.wantDescription)
			}
		})
	}
}

func TestReportEndedLateSuccess(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		sample       string
		started      string
		reports      *fakeReports
		wantPosted   int
		wantState    string
		wantInactive bool
		wantAsks     int
	}{
		{name: "still the latest success", sample: "deploy-succeeded", started: "deploy-started", reports: &fakeReports{}, wantPosted: 1, wantState: "success", wantInactive: true, wantAsks: 1},
		{name: "a newer deployment succeeded since", sample: "deploy-succeeded", started: "deploy-started", reports: &fakeReports{since: true}, wantPosted: 1, wantState: "inactive", wantAsks: 1},
		{name: "a rollback replaced since", sample: "deploy-rolled-back", started: "rollback-started", reports: &fakeReports{since: true}, wantPosted: 1, wantState: "inactive", wantAsks: 1},
		{name: "the history cannot be read", sample: "deploy-succeeded", started: "deploy-started", reports: &fakeReports{sinceErr: errors.New("timeout")}, wantState: "in_progress", wantInactive: true, wantAsks: 1},
		{name: "a failure needs no history", sample: "deploy-failed", started: "deploy-started", reports: &fakeReports{since: true}, wantPosted: 1, wantState: "failure", wantInactive: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newGitHubFixture(t)
			if err := deliver(t, f.sink(t), sampleNamed(t, tt.started)); err != nil {
				t.Fatalf("%s: %v", tt.started, err)
			}
			posted, _ := f.reportingSink(t, tt.reports).ReportEnded(t.Context(), []core.Deployment{*sampleNamed(t, tt.sample).Deployment})
			_, statuses, _, _ := f.api.snapshot()
			last := statuses[len(statuses)-1]
			if posted != tt.wantPosted || last.State != tt.wantState || last.AutoInactive != tt.wantInactive || tt.reports.sinceAsks != tt.wantAsks {
				t.Errorf("posted %d, last status %+v, asked %d; want %d, %s with auto_inactive %t, asked %d", posted, last, tt.reports.sinceAsks, tt.wantPosted, tt.wantState, tt.wantInactive, tt.wantAsks)
			}
			if marked := len(tt.reports.ids()) > 0; marked != (tt.wantPosted > 0) {
				t.Errorf("marked = %t, want %t", marked, tt.wantPosted > 0)
			}
		})
	}
}

func TestReportEndedCreatesNoDeployment(t *testing.T) {
	t.Parallel()

	f := newGitHubFixture(t)
	reports := &fakeReports{}
	unpinned := *sampleNamed(t, "deploy-failed").Deployment
	unpinned.Commit.SHA = "not a sha"
	running := *baseDeployment(44, core.StateSyncing)
	posted, failed := f.reportingSink(t, reports).ReportEnded(t.Context(), []core.Deployment{*sampleNamed(t, "deploy-failed").Deployment, unpinned, running})
	deployments, statuses, _, creates := f.api.snapshot()
	if posted != 0 || failed != 0 || creates != 0 || len(deployments) != 0 || len(statuses) != 0 {
		t.Errorf("posted %d, failed %d, creates %d, statuses %+v; want nothing posted for a deployment GitHub never saw", posted, failed, creates, statuses)
	}
	if got := reports.ids(); !slices.Equal(got, []core.DeploymentID{42, 42}) {
		t.Errorf("marked = %v, want the unseen and the unreportable deployment, not the running one", got)
	}
}

func TestReportEndedLeavesFailuresForTheNextRun(t *testing.T) {
	t.Parallel()

	f := newGitHubFixture(t)
	if err := deliver(t, f.sink(t), sampleNamed(t, "deploy-started")); err != nil {
		t.Fatalf("started: %v", err)
	}
	f.api.setFailure(http.StatusServiceUnavailable)
	reports := &fakeReports{}
	sink := f.reportingSink(t, reports)
	if posted, failed := sink.ReportEnded(t.Context(), []core.Deployment{*sampleNamed(t, "deploy-failed").Deployment}); posted != 0 || failed != 1 {
		t.Fatalf("ReportEnded = %d posted, %d failed; want one failure", posted, failed)
	}
	if got := reports.ids(); len(got) != 0 {
		t.Errorf("marked = %v, want nothing while GitHub is unavailable", got)
	}
	f.api.setFailure(0)
	if posted, _ := sink.ReportEnded(t.Context(), []core.Deployment{*sampleNamed(t, "deploy-failed").Deployment}); posted != 1 {
		t.Errorf("posted = %d once GitHub is back, want 1", posted)
	}
}

func TestGitHubSinkApps(t *testing.T) {
	t.Parallel()

	sink, err := NewGitHub(GitHubOptions{Repos: newGitHubFixture(t).app, Apps: map[string]bool{"shop": true, "off": false, "blog": true}})
	if err != nil {
		t.Fatalf("NewGitHub: %v", err)
	}
	if got := sink.Apps(); !slices.Equal(got, []string{"blog", "shop"}) {
		t.Errorf("Apps() = %v, want blog and shop", got)
	}
}
