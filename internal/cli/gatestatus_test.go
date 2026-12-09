package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/gates"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/metrics"
	"github.com/sharpintelligence/doorstep/internal/notify"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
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

func (gateResults) MarkGatePosted(context.Context, core.DeploymentID, string, core.GateStatus, core.GatePostOutcome) error {
	return nil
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
	want := githubtest.Status{Context: "doorstep/blog/after/e2e", State: "success", Description: "Gate passed", TargetURL: "https://doorstep.example.com/apps/blog/deployments/13"}
	if len(posted) != 1 || posted[0] != want {
		t.Errorf("blog statuses = %+v, want %+v", posted, want)
	}
	posted = srv.PostedStatuses("example-user", "docs", notifyTestSHA)
	want = githubtest.Status{Context: "doorstep/docs/after/e2e", State: "success", Description: "green", TargetURL: "https://doorstep.example.com/apps/docs/deployments/13"}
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
	settled     int64
	unposted    []core.PendingGates
	err         error
	unpostedErr error
	within      time.Duration
	limit       int
	apps        []string
	settleCalls atomic.Int32
}

func (s *endedStore) SettleEndedGates(_ context.Context, within time.Duration) (int64, error) {
	s.within = within
	s.settleCalls.Add(1)
	return s.settled, s.err
}

func (s *endedStore) EndedWithUnpostedGates(_ context.Context, apps []string, within time.Duration, limit int) ([]core.PendingGates, error) {
	s.apps, s.limit = apps, limit
	return s.unposted, s.unpostedErr
}

func failedWithPending(id core.DeploymentID, results ...core.GateResult) core.PendingGates {
	d := *deployNotification("blog", core.NotificationDeployFailed, id).Deployment
	d.State = core.StateFailed
	return core.PendingGates{Deployment: d, Results: results}
}

func TestSettleEnded(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		store     *endedStore
		noMirror  bool
		want      []githubtest.Status
		wantLimit int
		wantLog   string
	}{
		{
			name: "posts unposted gates",
			store: &endedStore{settled: 1, unposted: []core.PendingGates{
				failedWithPending(4, core.GateResult{DeploymentID: 4, Name: "staging-health", Type: "health", Phase: core.GatePhaseStaging, Status: core.GateNotEvaluated}),
				failedWithPending(5, core.GateResult{DeploymentID: 5, Name: "soak", Type: "soak", Phase: core.GatePhaseAfter, Status: core.GatePending}),
			}},
			want: []githubtest.Status{
				{Context: "doorstep/blog/staging/staging-health", State: "error", Description: "Not evaluated: deployment failed"},
				{Context: "doorstep/blog/after/soak", State: "error", Description: "Not evaluated: deployment failed"},
			},
			wantLimit: settleEndedDeployments,
			wantLog:   `msg="settled gates of ended deployments" gates=1 deployments=2 statuses=2`,
		},
		{
			name:      "everything posted",
			store:     &endedStore{},
			wantLimit: settleEndedDeployments,
		},
		{
			name:     "settles the database without the mirror",
			store:    &endedStore{settled: 3},
			noMirror: true,
			wantLog:  `msg="settled gates of ended deployments" gates=3 deployments=0 statuses=0`,
		},
		{
			name:    "settling fails",
			store:   &endedStore{err: errors.New("database is down")},
			wantLog: `level=WARN msg="cannot settle pending gates of ended deployments" error="database is down"`,
		},
		{
			name:      "finding unposted gates fails",
			store:     &endedStore{unpostedErr: errors.New("database is down")},
			wantLimit: settleEndedDeployments,
			wantLog:   `level=WARN msg="cannot find unposted gate commit statuses of ended deployments" error="database is down"`,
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

			if tt.store.within != settleEndedWithin || tt.store.limit != tt.wantLimit {
				t.Errorf("query within %s limit %d, want %s and %d", tt.store.within, tt.store.limit, settleEndedWithin, tt.wantLimit)
			}
			if tt.wantLimit > 0 && !slices.Equal(tt.store.apps, []string{"blog"}) {
				t.Errorf("apps = %v, want the apps with commit statuses", tt.store.apps)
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

func TestSettleEndedPeriodicallyRepeatsUntilShutdown(t *testing.T) {
	t.Parallel()

	mirror, err := newGateStatusMirror(config.Catalog{}, config.Default(), &github.App{}, gateResults{}, nil, nil)
	if err != nil {
		t.Fatalf("newGateStatusMirror: %v", err)
	}
	t.Cleanup(func() { _ = mirror.Close(context.Background()) })
	store := &endedStore{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- settleEndedPeriodically(10*time.Millisecond, mirror, store, slog.New(slog.DiscardHandler))(ctx)
	}()
	deadline := time.After(5 * time.Second)
	for store.settleCalls.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("settle ran %d times, want it to repeat", store.settleCalls.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("settleEndedPeriodically = %v, want nil", err)
	}
	if store.within != settleEndedWithin {
		t.Errorf("within = %s, want %s", store.within, settleEndedWithin)
	}
}

func TestSettleEndedPostsWhatWasNeverPosted(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	srv := githubtest.NewServer(t)
	srv.Install("example-user", "blog", 1)
	app, err := github.New(github.Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	newMirror := func(maxPending int) *notify.GateStatuses {
		t.Helper()
		m, err := notify.NewGateStatuses(notify.GateStatusOptions{Repos: app, Results: st, Apps: map[string]notify.GateStatusApp{"blog": {}}, MaxPending: maxPending})
		if err != nil {
			t.Fatalf("NewGateStatuses: %v", err)
		}
		t.Cleanup(func() { _ = m.Close(context.Background()) })
		return m
	}
	closeMirror := func(m *notify.GateStatuses) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		if err := m.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	cancelled := func(sha string, names ...string) core.Deployment {
		t.Helper()
		gates := make(map[string]core.GateStatus, len(names))
		for _, name := range names {
			gates[name] = core.GatePending
		}
		return cancelledWithGates(t, st, sha, gates)
	}
	contexts := func(sha string) []string {
		var out []string
		for _, s := range srv.PostedStatuses("example-user", "blog", sha) {
			out = append(out, s.Context+"="+s.State)
		}
		return out
	}
	shaCrash, shaFull, shaClosed := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)

	cancelled(shaCrash, "health")

	release, entered := make(chan struct{}), make(chan struct{})
	srv.OnCreateStatus(func(_ *http.Request, s githubtest.Status) *githubtest.StatusReply {
		if s.Context != "doorstep/blog/before/blocker" {
			return nil
		}
		close(entered)
		<-release
		return nil
	})
	full := newMirror(1)
	blocker := core.Deployment{ID: 1 << 40, Target: core.AppTarget("blog"), Commit: core.Commit{Repository: "example-user/blog", SHA: strings.Repeat("9", 40)}}
	if err := full.GateRecorded(t.Context(), blocker, core.GateResult{Name: "blocker", Phase: core.GatePhaseBefore, Status: core.GatePassed}); err != nil {
		t.Fatalf("GateRecorded: %v", err)
	}
	<-entered
	d := cancelled(shaFull, "a", "b")
	full.Notify(t.Context(), core.Notification{Kind: core.NotificationDeployCancelled, Target: d.Target, Deployment: &d})
	close(release)
	closeMirror(full)
	d = cancelled(shaClosed, "window")
	full.Notify(t.Context(), core.Notification{Kind: core.NotificationDeployCancelled, Target: d.Target, Deployment: &d})

	if got := contexts(shaFull); !slices.Equal(got, []string{"doorstep/blog/before/a=error"}) {
		t.Fatalf("before the restart %s = %v, want only a: b did not fit in the queue", shaFull, got)
	}
	if got := len(contexts(shaCrash)) + len(contexts(shaClosed)); got != 0 {
		t.Fatalf("posted %d statuses for the crashed and closed deployments before the restart", got)
	}

	restart := newMirror(0)
	settleEnded(t.Context(), restart, st, slog.New(slog.DiscardHandler))
	closeMirror(restart)
	for sha, want := range map[string][]string{
		shaCrash:  {"doorstep/blog/before/health=error"},
		shaFull:   {"doorstep/blog/before/a=error", "doorstep/blog/before/b=error"},
		shaClosed: {"doorstep/blog/before/window=error"},
	} {
		if got := contexts(sha); !slices.Equal(got, want) {
			t.Errorf("after the restart %s = %v, want %v", sha, got, want)
		}
	}

	calls := srv.StatusCalls()
	var logs bytes.Buffer
	again := newMirror(0)
	settleEnded(t.Context(), again, st, slog.New(slog.NewTextHandler(&logs, nil)))
	closeMirror(again)
	if srv.StatusCalls() != calls {
		t.Errorf("a restart with everything posted made %d status calls", srv.StatusCalls()-calls)
	}
	if logs.Len() > 0 {
		t.Errorf("logs = %s, want nothing above debug", logs.String())
	}
}

func cancelledWithGates(t *testing.T, st *store.Store, sha string, gates map[string]core.GateStatus) core.Deployment {
	t.Helper()
	d, _, err := st.EnqueueDeployment(t.Context(), core.Deployment{
		Target: core.AppTarget("blog"), Kind: core.KindDeploy, Source: core.SourceWebhook, RequestedBy: "octocat",
		Commit: core.Commit{Repository: "example-user/blog", SHA: sha},
		Image:  core.ImageRef{Repository: "ghcr.io/example-user/blog", Tag: sha},
	}, core.PriorityNormal)
	if err != nil {
		t.Fatalf("EnqueueDeployment: %v", err)
	}
	for _, name := range slices.Sorted(maps.Keys(gates)) {
		r := core.GateResult{DeploymentID: d.ID, Name: name, Type: "window", Phase: core.GatePhaseBefore, Status: gates[name]}
		if _, _, err := st.RecordGateResult(t.Context(), r, ""); err != nil {
			t.Fatalf("RecordGateResult: %v", err)
		}
	}
	d, err = st.TransitionDeployment(t.Context(), store.Transition{ID: d.ID, From: core.StateQueued, To: core.StateCancelled, Actor: "octocat"})
	if err != nil {
		t.Fatalf("TransitionDeployment: %v", err)
	}
	return d
}

func TestSettleEndedPostsVerdictsThatNeverReachedGitHub(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	srv := githubtest.NewServer(t)
	srv.Install("example-user", "blog", 1)
	app, err := github.New(github.Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	shaOutage, shaLive := strings.Repeat("1", 40), strings.Repeat("2", 40)
	refusing := map[string]int{
		strings.Repeat("3", 40): http.StatusForbidden,
		strings.Repeat("4", 40): http.StatusNotFound,
		strings.Repeat("5", 40): http.StatusUnprocessableEntity,
	}
	var refusals atomic.Int64
	srv.OnCreateStatus(func(r *http.Request, _ githubtest.Status) *githubtest.StatusReply {
		for sha, code := range refusing {
			if strings.Contains(r.URL.Path, sha) {
				refusals.Add(1)
				return &githubtest.StatusReply{Code: code, Message: http.StatusText(code)}
			}
		}
		return nil
	})
	sweep := func() {
		t.Helper()
		m, err := notify.NewGateStatuses(notify.GateStatusOptions{Repos: app, Results: st, Apps: map[string]notify.GateStatusApp{"blog": {}}})
		if err != nil {
			t.Fatalf("NewGateStatuses: %v", err)
		}
		settleEnded(t.Context(), m, st, slog.New(slog.DiscardHandler))
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		if err := m.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	contexts := func(sha string) []string {
		var out []string
		for _, s := range srv.PostedStatuses("example-user", "blog", sha) {
			out = append(out, s.Context+"="+s.State)
		}
		return out
	}

	cancelledWithGates(t, st, shaOutage, map[string]core.GateStatus{"checks": core.GatePassed, "lint": core.GateFailed, "window": core.GateSkipped})
	live := cancelledWithGates(t, st, shaLive, map[string]core.GateStatus{"checks": core.GatePassed})
	if err := st.MarkGatePosted(t.Context(), live.ID, "checks", core.GatePassed, core.GatePostAccepted); err != nil {
		t.Fatalf("MarkGatePosted: %v", err)
	}
	for sha := range refusing {
		cancelledWithGates(t, st, sha, map[string]core.GateStatus{"checks": core.GatePassed})
	}

	sweep()
	if got, want := contexts(shaOutage), []string{"doorstep/blog/before/checks=success", "doorstep/blog/before/lint=failure", "doorstep/blog/before/window=success"}; !slices.Equal(slices.Sorted(slices.Values(got)), want) {
		t.Errorf("after the outage %s = %v, want %v", shaOutage, got, want)
	}
	if got := contexts(shaLive); len(got) != 0 {
		t.Errorf("posted %v again for a verdict GitHub accepted live", got)
	}
	if refusals.Load() != int64(len(refusing)) {
		t.Errorf("refusals = %d, want one per refusing commit", refusals.Load())
	}

	calls := srv.StatusCalls()
	sweep()
	if srv.StatusCalls() != calls {
		t.Errorf("a sweep after every verdict was accepted or refused made %d status calls", srv.StatusCalls()-calls)
	}
}

func TestGateDeniedWhileRunningIsPostedAtItsNextChangeOnceAccessIsFixed(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	srv := githubtest.NewServer(t)
	srv.Install("example-user", "blog", 1)
	app, err := github.New(github.Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	var denied atomic.Bool
	denied.Store(true)
	srv.OnCreateStatus(func(*http.Request, githubtest.Status) *githubtest.StatusReply {
		if denied.Load() {
			return &githubtest.StatusReply{Code: http.StatusForbidden, Message: "Resource not accessible by integration"}
		}
		return nil
	})
	sha := strings.Repeat("6", 40)
	d, _, err := st.EnqueueDeployment(t.Context(), core.Deployment{
		Target: core.AppTarget("blog"), Kind: core.KindDeploy, Source: core.SourceWebhook, RequestedBy: "octocat",
		Commit: core.Commit{Repository: "example-user/blog", SHA: sha},
		Image:  core.ImageRef{Repository: "ghcr.io/example-user/blog", Tag: sha},
	}, core.PriorityNormal)
	if err != nil {
		t.Fatalf("EnqueueDeployment: %v", err)
	}
	post := func(status core.GateStatus) {
		t.Helper()
		r, _, err := st.RecordGateResult(t.Context(), core.GateResult{DeploymentID: d.ID, Name: "window", Type: "window", Phase: core.GatePhaseBefore, Status: status}, "")
		if err != nil {
			t.Fatalf("RecordGateResult: %v", err)
		}
		m, err := notify.NewGateStatuses(notify.GateStatusOptions{Repos: app, Results: st, Apps: map[string]notify.GateStatusApp{"blog": {}}})
		if err != nil {
			t.Fatalf("NewGateStatuses: %v", err)
		}
		if err := m.GateRecorded(t.Context(), d, r); err != nil {
			t.Fatalf("GateRecorded: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		if err := m.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
	post(core.GatePending)
	if calls := srv.StatusCalls(); calls != 1 {
		t.Fatalf("status calls = %d after the denied pending status, want 1", calls)
	}
	denied.Store(false)
	post(core.GatePassed)
	posted := srv.PostedStatuses("example-user", "blog", sha)
	if len(posted) != 1 || posted[0].Context != "doorstep/blog/before/window" || posted[0].State != "success" {
		t.Errorf("statuses = %+v, want the passed window", posted)
	}
	if _, err := st.TransitionDeployment(t.Context(), store.Transition{ID: d.ID, From: core.StateQueued, To: core.StateCancelled, Actor: "octocat"}); err != nil {
		t.Fatalf("TransitionDeployment: %v", err)
	}
	m, err := notify.NewGateStatuses(notify.GateStatusOptions{Repos: app, Results: st, Apps: map[string]notify.GateStatusApp{"blog": {}}})
	if err != nil {
		t.Fatalf("NewGateStatuses: %v", err)
	}
	calls := srv.StatusCalls()
	settleEnded(t.Context(), m, st, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := m.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if srv.StatusCalls() != calls {
		t.Errorf("the settle posted the verdict again: it was not recorded as accepted")
	}
}
