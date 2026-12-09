package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type fakeUnreported struct {
	found   []core.Deployment
	err     error
	apps    []string
	within  time.Duration
	settled time.Duration
	limit   int
	queries int
}

func (f *fakeUnreported) EndedUnreported(_ context.Context, apps []string, within, settled time.Duration, limit int) ([]core.Deployment, error) {
	f.apps, f.within, f.settled, f.limit = apps, within, settled, limit
	f.queries++
	return f.found, f.err
}

type fakeEndedReporter struct {
	apps     []string
	posted   int
	failed   int
	reported []core.DeploymentID
}

func (f *fakeEndedReporter) Apps() []string { return f.apps }

func (f *fakeEndedReporter) ReportEnded(_ context.Context, ended []core.Deployment) (int, int) {
	for _, d := range ended {
		f.reported = append(f.reported, d.ID)
	}
	return f.posted, f.failed
}

func TestReportEnded(t *testing.T) {
	t.Parallel()

	ended := []core.Deployment{{ID: 65, Target: core.AppTarget("doorstep")}, {ID: 64, Target: core.AppTarget("doorstep")}}
	tests := []struct {
		name         string
		reporter     *fakeEndedReporter
		store        *fakeUnreported
		wantQuery    bool
		wantReported []core.DeploymentID
		wantLog      string
	}{
		{
			name:         "posts the missing terminal statuses",
			reporter:     &fakeEndedReporter{apps: []string{"doorstep"}, posted: 1},
			store:        &fakeUnreported{found: ended},
			wantQuery:    true,
			wantReported: []core.DeploymentID{65, 64},
			wantLog:      "level=INFO msg=\"finished GitHub deployments of ended deployments\" deployments=2 statuses=1 failed=0",
		},
		{
			name:         "warns while GitHub fails",
			reporter:     &fakeEndedReporter{apps: []string{"doorstep"}, failed: 2},
			store:        &fakeUnreported{found: ended},
			wantQuery:    true,
			wantReported: []core.DeploymentID{65, 64},
			wantLog:      "level=WARN msg=\"finished GitHub deployments of ended deployments\" deployments=2 statuses=0 failed=2",
		},
		{
			name:      "quiet when nothing is left",
			reporter:  &fakeEndedReporter{apps: []string{"doorstep"}},
			store:     &fakeUnreported{},
			wantQuery: true,
		},
		{
			name:      "store error",
			reporter:  &fakeEndedReporter{apps: []string{"doorstep"}},
			store:     &fakeUnreported{err: errors.New("connection refused")},
			wantQuery: true,
			wantLog:   "cannot find ended deployments",
		},
		{
			name:     "no app reports deployments",
			reporter: &fakeEndedReporter{},
			store:    &fakeUnreported{found: ended},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			reportEnded(t.Context(), tt.reporter, tt.store, slog.New(slog.NewTextHandler(&logs, nil)))
			if got := tt.store.queries == 1; got != tt.wantQuery {
				t.Fatalf("queried = %t, want %t", got, tt.wantQuery)
			}
			if tt.wantQuery && (!slices.Equal(tt.store.apps, tt.reporter.apps) || tt.store.within != endedSweepWithin || tt.store.settled != reportEndedSettled || tt.store.limit != endedSweepBatch) {
				t.Errorf("query = %v within %s settled %s limit %d", tt.store.apps, tt.store.within, tt.store.settled, tt.store.limit)
			}
			if !slices.Equal(tt.reporter.reported, tt.wantReported) {
				t.Errorf("reported = %v, want %v", tt.reporter.reported, tt.wantReported)
			}
			if tt.wantLog == "" && logs.Len() > 0 || !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("logs = %q, want %q", logs.String(), tt.wantLog)
			}
		})
	}
}
