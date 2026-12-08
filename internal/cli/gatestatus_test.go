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

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/gates"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/metrics"
)

func TestNewGateStatusMirrorWithoutGitHub(t *testing.T) {
	t.Parallel()

	mirror, err := newGateStatusMirror(config.Catalog{}, config.Default(), nil, nil, nil, nil)
	if err != nil || mirror != nil {
		t.Errorf("newGateStatusMirror = %v, %v; want nil, nil without a GitHub App", mirror, err)
	}
}

type gateResults map[core.DeploymentID][]core.GateResult

func (r gateResults) ListGateResults(_ context.Context, id core.DeploymentID) ([]core.GateResult, error) {
	return r[id], nil
}

func TestEngineNotifierSettlesPendingGates(t *testing.T) {
	t.Parallel()

	srv := githubtest.NewServer(t)
	srv.Install("example-user", "blog", 1)
	app, err := github.New(github.Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	cfg := config.Default()
	cfg.GitHub.APIURL = srv.URL
	results := gateResults{4: {
		{DeploymentID: 4, Name: "staging-smoke", Type: "job", Phase: core.GatePhaseStaging, Status: core.GateFailed},
		{DeploymentID: 4, Name: "staging-health", Type: "health", Phase: core.GatePhaseStaging, Status: core.GatePending},
	}}
	mirror, err := newGateStatusMirror(config.File{Apps: []config.App{{Name: "blog"}}}.Catalog(), cfg, app, results, nil, nil)
	if err != nil || mirror == nil {
		t.Fatalf("newGateStatusMirror = %v, %v", mirror, err)
	}
	dispatcher := &recordingNotifier{}
	failed := deployNotification("blog", core.NotificationDeployFailed, 4)

	engineNotifier(dispatcher, mirror).Notify(t.Context(), failed)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := mirror.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if len(dispatcher.sent) != 1 || dispatcher.sent[0].Kind != core.NotificationDeployFailed {
		t.Errorf("dispatcher got %+v, want the failure", dispatcher.sent)
	}
	posted := srv.PostedStatuses("example-user", "blog", notifyTestSHA)
	want := githubtest.Status{Context: "doorstep/blog/staging/staging-health", State: "error", Description: "Not evaluated: deployment failed"}
	if len(posted) != 1 || posted[0] != want {
		t.Errorf("statuses = %+v, want %+v", posted, want)
	}
	engineNotifier(nil, nil).Notify(t.Context(), failed)
}

func TestNewGateStatusMirror(t *testing.T) {
	t.Parallel()

	srv := githubtest.NewServer(t)
	srv.Install("example-user", "blog", 1)
	srv.Install("example-user", "api", 1)
	srv.Install("example-user", "docs", 1)
	app, err := github.New(github.Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	catalog := config.File{Apps: []config.App{
		{Name: "blog"},
		{Name: "api", Source: config.Source{Statuses: new(false)}},
		{Name: "docs", Source: config.Source{StatusMessages: true}},
	}}.Catalog()
	cfg := config.Default()
	cfg.GitHub.APIURL = srv.URL
	cfg.Server.PublicURL = "https://doorstep.example.com"
	m := metrics.New(metrics.Options{})

	mirror, err := newGateStatusMirror(catalog, cfg, app, gateResults{}, nil, m.Recorder())
	if err != nil || mirror == nil {
		t.Fatalf("newGateStatusMirror = %v, %v", mirror, err)
	}
	var observer gates.Observer = mirror
	for _, name := range []string{"blog", "api", "docs"} {
		d := *deployNotification(name, core.NotificationDeployStarted, 3).Deployment
		result := core.GateResult{DeploymentID: 3, Name: "e2e", Type: "external", Phase: core.GatePhaseAfter, Status: core.GatePassed, Message: "green"}
		if err := observer.GateRecorded(t.Context(), d, result); err != nil {
			t.Fatalf("GateRecorded: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := mirror.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	posted := srv.PostedStatuses("example-user", "blog", notifyTestSHA)
	want := githubtest.Status{Context: "doorstep/blog/after/e2e", State: "success", Description: "Gate passed", TargetURL: "https://doorstep.example.com/deployments/3"}
	if len(posted) != 1 || posted[0] != want {
		t.Errorf("blog statuses = %+v, want %+v", posted, want)
	}
	posted = srv.PostedStatuses("example-user", "docs", notifyTestSHA)
	want = githubtest.Status{Context: "doorstep/docs/after/e2e", State: "success", Description: "green", TargetURL: "https://doorstep.example.com/deployments/3"}
	if len(posted) != 1 || posted[0] != want {
		t.Errorf("docs statuses = %+v, want %+v", posted, want)
	}
	if posted := srv.PostedStatuses("example-user", "api", notifyTestSHA); len(posted) != 0 {
		t.Errorf("api opted out but got %+v", posted)
	}
	wantMetrics := `
# HELP doorstep_notifications_total Notification deliveries, by target type and result.
# TYPE doorstep_notifications_total counter
doorstep_notifications_total{result="dropped",type="github"} 0
doorstep_notifications_total{result="dropped",type="slack"} 0
doorstep_notifications_total{result="dropped",type="webhook"} 0
doorstep_notifications_total{result="failed",type="github"} 0
doorstep_notifications_total{result="failed",type="slack"} 0
doorstep_notifications_total{result="failed",type="webhook"} 0
doorstep_notifications_total{result="sent",type="github"} 2
doorstep_notifications_total{result="sent",type="slack"} 0
doorstep_notifications_total{result="sent",type="webhook"} 0
`
	if err := testutil.GatherAndCompare(m.Gatherer(), strings.NewReader(wantMetrics), "doorstep_notifications_total"); err != nil {
		t.Error(err)
	}
}

func TestNewGateStatusMirrorInvalidAPIURL(t *testing.T) {
	t.Parallel()

	srv := githubtest.NewServer(t)
	app, err := github.New(github.Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	cfg := config.Default()
	cfg.GitHub.APIURL = "ftp://github.example.com"
	if mirror, err := newGateStatusMirror(config.Catalog{}, cfg, app, gateResults{}, nil, nil); err == nil {
		_ = mirror.Close(t.Context())
		t.Error("invalid GitHub API URL accepted")
	}
}

type endedStore struct {
	pending []core.PendingGates
	err     error
	within  time.Duration
	limit   int
}

func (s *endedStore) SettleEndedGates(_ context.Context, within time.Duration, limit int) ([]core.PendingGates, error) {
	s.within, s.limit = within, limit
	return s.pending, s.err
}

func failedWithPending(id core.DeploymentID, results ...core.GateResult) core.PendingGates {
	d := *deployNotification("blog", core.NotificationDeployFailed, id).Deployment
	d.State = core.StateFailed
	return core.PendingGates{Deployment: d, Results: results}
}

func TestSettleEnded(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		store    *endedStore
		noMirror bool
		want     []githubtest.Status
		wantLog  string
	}{
		{
			name: "settles pending gates",
			store: &endedStore{pending: []core.PendingGates{
				failedWithPending(4, core.GateResult{DeploymentID: 4, Name: "staging-health", Type: "health", Phase: core.GatePhaseStaging, Status: core.GateNotEvaluated}),
				failedWithPending(5, core.GateResult{DeploymentID: 5, Name: "soak", Type: "soak", Phase: core.GatePhaseAfter, Status: core.GateNotEvaluated}),
			}},
			want: []githubtest.Status{
				{Context: "doorstep/blog/staging/staging-health", State: "error", Description: "Not evaluated: deployment failed"},
				{Context: "doorstep/blog/after/soak", State: "error", Description: "Not evaluated: deployment failed"},
			},
			wantLog: `msg="settled pending gates of ended deployments" deployments=2 statuses=2`,
		},
		{
			name: "settles the database without the mirror",
			store: &endedStore{pending: []core.PendingGates{
				failedWithPending(4, core.GateResult{DeploymentID: 4, Name: "staging-health", Type: "health", Phase: core.GatePhaseStaging, Status: core.GateNotEvaluated}),
			}},
			noMirror: true,
			wantLog:  `msg="settled pending gates of ended deployments" deployments=1 statuses=0`,
		},
		{
			name:    "store fails",
			store:   &endedStore{err: errors.New("database is down")},
			wantLog: `level=WARN msg="cannot settle pending gates of ended deployments" error="database is down"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := githubtest.NewServer(t)
			srv.Install("example-user", "blog", 1)
			app, err := github.New(github.Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL})
			if err != nil {
				t.Fatalf("github.New: %v", err)
			}
			cfg := config.Default()
			cfg.GitHub.APIURL = srv.URL
			mirror, err := newGateStatusMirror(config.File{Apps: []config.App{{Name: "blog"}}}.Catalog(), cfg, app, gateResults{}, nil, nil)
			if err != nil || mirror == nil {
				t.Fatalf("newGateStatusMirror = %v, %v", mirror, err)
			}
			var logs bytes.Buffer
			sweepMirror := mirror
			if tt.noMirror {
				sweepMirror = nil
			}
			settleEnded(t.Context(), sweepMirror, tt.store, slog.New(slog.NewTextHandler(&logs, nil)))
			closeCtx, stop := context.WithTimeout(t.Context(), 30*time.Second)
			defer stop()
			if err := mirror.Close(closeCtx); err != nil {
				t.Fatalf("Close: %v", err)
			}

			if tt.store.within != settleEndedWithin || tt.store.limit != settleEndedDeployments {
				t.Errorf("query within %s limit %d, want %s and %d", tt.store.within, tt.store.limit, settleEndedWithin, settleEndedDeployments)
			}
			if posted := srv.PostedStatuses("example-user", "blog", notifyTestSHA); !slices.Equal(posted, tt.want) {
				t.Errorf("statuses = %+v, want %+v", posted, tt.want)
			}
			if !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("logs = %s, want %s", logs.String(), tt.wantLog)
			}
		})
	}
}

func TestSettleEndedAtStartRunsUntilShutdown(t *testing.T) {
	t.Parallel()

	mirror, err := newGateStatusMirror(config.Catalog{}, config.Default(), &github.App{}, gateResults{}, nil, nil)
	if err != nil {
		t.Fatalf("newGateStatusMirror: %v", err)
	}
	t.Cleanup(func() { _ = mirror.Close(context.Background()) })
	store := &endedStore{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- settleEndedAtStart(mirror, store, slog.New(slog.DiscardHandler))(ctx) }()
	select {
	case err := <-done:
		t.Fatalf("settleEndedAtStart returned %v before shutdown", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("settleEndedAtStart = %v, want nil", err)
	}
	if store.limit != settleEndedDeployments {
		t.Errorf("limit = %d, want the sweep to have run", store.limit)
	}
}
