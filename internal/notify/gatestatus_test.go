package notify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sharpintelligence/doorstep/internal/clocktest"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest/apptest"
)

type statusFixture struct {
	srv      *githubtest.Server
	app      *github.App
	results  *fakeGateResults
	observer *recordingObserver
	logs     *logBuffer
}

func newStatusFixture(t *testing.T) *statusFixture {
	t.Helper()
	srv := githubtest.NewServer(t)
	srv.Install("example-user", "blog", 1)
	return &statusFixture{srv: srv, app: apptest.New(t, srv), results: &fakeGateResults{}, observer: &recordingObserver{}}
}

type fakeGateResults struct {
	mu      sync.Mutex
	results map[core.DeploymentID][]core.GateResult
	err     error
	calls   int
	during  func()
	marked  []string
	markErr error
}

func (f *fakeGateResults) MarkGatePosted(_ context.Context, id core.DeploymentID, gate string, status core.GateStatus, outcome core.GatePostOutcome) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.marked = append(f.marked, fmt.Sprintf("%d/%s=%s %s", id, gate, status, outcome))
	return f.markErr
}

func (f *fakeGateResults) posted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.marked)
}

func (f *fakeGateResults) set(id core.DeploymentID, results ...core.GateResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.results == nil {
		f.results = map[core.DeploymentID][]core.GateResult{}
	}
	for i := range results {
		results[i].DeploymentID = id
	}
	f.results[id] = results
}

func (f *fakeGateResults) ListGateResults(_ context.Context, id core.DeploymentID) ([]core.GateResult, error) {
	if f.during != nil {
		f.during()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.results[id], f.err
}

func (f *statusFixture) mirror(t *testing.T, mutate ...func(*GateStatusOptions)) *GateStatuses {
	t.Helper()
	logger, logs := newTestLogger()
	f.logs = logs
	opts := GateStatusOptions{
		Repos:    f.app,
		Results:  f.results,
		Apps:     map[string]GateStatusApp{"blog": {}},
		Links:    testLinks(),
		Logger:   logger,
		Observer: f.observer,
		Retry:    fastPolicy(),
		Now:      func() time.Time { return testTime },
	}
	for _, m := range mutate {
		m(&opts)
	}
	g, err := NewGateStatuses(opts)
	if err != nil {
		t.Fatalf("NewGateStatuses: %v", err)
	}
	t.Cleanup(func() { _ = g.Close(context.Background()) })
	return g
}

func (f *statusFixture) posted() []githubtest.Status {
	return f.srv.PostedStatuses("example-user", "blog", testSHA)
}

func closeMirror(t *testing.T, g *GateStatuses) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := g.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func record(t *testing.T, g *GateStatuses, d core.Deployment, r core.GateResult) {
	t.Helper()
	if err := g.GateRecorded(t.Context(), d, r); err != nil {
		t.Fatalf("GateRecorded: %v", err)
	}
}

func gate(name string, phase core.GatePhase, status core.GateStatus, message string) core.GateResult {
	return core.GateResult{DeploymentID: 42, Name: name, Type: name, Phase: phase, Status: status, Message: message}
}

type gatedHook struct {
	block   string
	release chan struct{}
	entered chan struct{}
	once    sync.Once
}

func newGatedHook(block string) *gatedHook {
	return &gatedHook{block: block, release: make(chan struct{}), entered: make(chan struct{})}
}

func (h *gatedHook) hook(r *http.Request, st githubtest.Status) *githubtest.StatusReply {
	if st.Context != h.block {
		return nil
	}
	h.once.Do(func() { close(h.entered) })
	select {
	case <-h.release:
		return nil
	case <-r.Context().Done():
		return &githubtest.StatusReply{Code: http.StatusServiceUnavailable, Message: "client went away"}
	}
}

func (h *gatedHook) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked status never reached GitHub")
	}
}

func TestGateStatusShape(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("ü", 200)
	tests := []struct {
		name       string
		deployment *core.Deployment
		result     core.GateResult
		messages   bool
		noLinks    bool
		want       githubtest.Status
	}{
		{
			name:       "pending",
			deployment: baseDeployment(42, core.StateVerifying),
			result:     gate("health", core.GatePhaseAfter, core.GatePending, "Application blog is Progressing on argocd.internal"),
			want: githubtest.Status{
				Context: "doorstep/blog/after/health", State: "pending", Description: "Gate pending",
				TargetURL: "https://doorstep.example.com/apps/blog/deployments/12",
			},
		},
		{
			name:       "passed",
			deployment: baseDeployment(42, core.StateQueued),
			result:     gate("checks", core.GatePhaseBefore, core.GatePassed, "all 3 checks passed"),
			want: githubtest.Status{
				Context: "doorstep/blog/before/checks", State: "success", Description: "Gate passed",
				TargetURL: "https://doorstep.example.com/apps/blog/deployments/12",
			},
		},
		{
			name:       "skipped counts as success",
			deployment: baseDeployment(42, core.StateQueued),
			result:     gate("lock", core.GatePhaseBefore, core.GateSkipped, "skipped for rollback"),
			want: githubtest.Status{
				Context: "doorstep/blog/before/lock", State: "success", Description: "Gate skipped",
				TargetURL: "https://doorstep.example.com/apps/blog/deployments/12",
			},
		},
		{
			name:       "failed",
			deployment: baseDeployment(42, core.StateVerifying),
			result:     gate("e2e", core.GatePhaseAfter, core.GateFailed, "e2e failed against staging.internal"),
			want: githubtest.Status{
				Context: "doorstep/blog/after/e2e", State: "failure", Description: "Gate failed",
				TargetURL: "https://doorstep.example.com/apps/blog/deployments/12",
			},
		},
		{
			name: "rollback",
			deployment: func() *core.Deployment {
				d := rollbackDeployment(core.StateVerifying)
				d.Commit.SHA = testSHA
				return d
			}(),
			result: gate("health", core.GatePhaseAfter, core.GatePassed, "Healthy"),
			want: githubtest.Status{
				Context: "doorstep/blog/after/health", State: "success", Description: "Rollback #13: Gate passed",
				TargetURL: "https://doorstep.example.com/apps/blog/deployments/13",
			},
		},
		{
			name:       "message opted in",
			deployment: baseDeployment(42, core.StateVerifying),
			result:     gate("health", core.GatePhaseAfter, core.GatePending, "Application blog is Progressing"),
			messages:   true,
			want: githubtest.Status{
				Context: "doorstep/blog/after/health", State: "pending", Description: "Application blog is Progressing",
				TargetURL: "https://doorstep.example.com/apps/blog/deployments/12",
			},
		},
		{
			name: "message opted in on a rollback",
			deployment: func() *core.Deployment {
				d := rollbackDeployment(core.StateVerifying)
				d.Commit.SHA = testSHA
				return d
			}(),
			result:   gate("health", core.GatePhaseAfter, core.GatePassed, "Healthy"),
			messages: true,
			want: githubtest.Status{
				Context: "doorstep/blog/after/health", State: "success", Description: "Rollback #13: Healthy",
				TargetURL: "https://doorstep.example.com/apps/blog/deployments/13",
			},
		},
		{
			name:       "message opted in but empty",
			deployment: baseDeployment(42, core.StateVerifying),
			result:     gate("health", core.GatePhaseAfter, core.GateFailed, "  "),
			messages:   true,
			want: githubtest.Status{
				Context: "doorstep/blog/after/health", State: "failure", Description: "Gate failed",
				TargetURL: "https://doorstep.example.com/apps/blog/deployments/12",
			},
		},
		{
			name:       "long message opted in",
			deployment: baseDeployment(42, core.StateVerifying),
			result:     gate("health", core.GatePhaseAfter, core.GateFailed, long),
			messages:   true,
			want: githubtest.Status{
				Context: "doorstep/blog/after/health", State: "failure", Description: strings.Repeat("ü", 139) + "…",
				TargetURL: "https://doorstep.example.com/apps/blog/deployments/12",
			},
		},
		{
			name:       "no public url",
			deployment: baseDeployment(42, core.StateVerifying),
			result:     gate("health", core.GatePhaseAfter, core.GatePending, "  "),
			noLinks:    true,
			want:       githubtest.Status{Context: "doorstep/blog/after/health", State: "pending", Description: "Gate pending"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newStatusFixture(t)
			g := f.mirror(t, func(o *GateStatusOptions) {
				o.Apps = map[string]GateStatusApp{"blog": {Messages: tt.messages}}
				if tt.noLinks {
					o.Links = Links{}
				}
			})
			record(t, g, *tt.deployment, tt.result)
			closeMirror(t, g)
			posted := f.posted()
			if len(posted) != 1 || posted[0] != tt.want {
				t.Fatalf("posted = %+v, want %+v", posted, tt.want)
			}
			if utf8.RuneCountInString(posted[0].Description) > 140 {
				t.Errorf("description too long: %d runes", utf8.RuneCountInString(posted[0].Description))
			}
			if f.observer.count(TypeGitHub, ResultSent) != 1 {
				t.Errorf("observer = %+v, want one sent", f.observer.seen)
			}
			f.srv.CheckMints(t, githubtest.Mint{InstallationID: 1, Repositories: []string{"blog"}, Permissions: githubtest.Permissions{"metadata": "read", "statuses": "write"}})
		})
	}
}

func TestGateStatusContext(t *testing.T) {
	t.Parallel()

	if got := GateStatusContext("blog", core.GatePhaseBefore, "approval"); got != "doorstep/blog/before/approval" {
		t.Errorf("GateStatusContext = %q", got)
	}
	if !core.IsDoorstepStatusContext(GateStatusContext("x", core.GatePhaseAfter, "y")) {
		t.Error("mirrored context does not carry the reserved prefix")
	}
}

func TestGateStatusesIgnore(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(d *core.Deployment, r *core.GateResult)
	}{
		{name: "app not listed", mutate: func(d *core.Deployment, _ *core.GateResult) { d.Target.App = "other" }},
		{name: "invalid commit", mutate: func(d *core.Deployment, _ *core.GateResult) { d.Commit.SHA = "abc" }},
		{name: "invalid repository", mutate: func(d *core.Deployment, _ *core.GateResult) { d.Commit.Repository = "no-slash" }},
		{name: "unknown status", mutate: func(_ *core.Deployment, r *core.GateResult) { r.Status = "running" }},
		{name: "unknown phase", mutate: func(_ *core.Deployment, r *core.GateResult) { r.Phase = "during" }},
		{name: "unnamed gate", mutate: func(_ *core.Deployment, r *core.GateResult) { r.Name = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newStatusFixture(t)
			g := f.mirror(t)
			d := *baseDeployment(42, core.StateVerifying)
			r := gate("health", core.GatePhaseAfter, core.GatePassed, "ok")
			tt.mutate(&d, &r)
			record(t, g, d, r)
			closeMirror(t, g)
			if f.srv.StatusCalls() != 0 {
				t.Errorf("GitHub called %d times", f.srv.StatusCalls())
			}
			f.observer.mu.Lock()
			defer f.observer.mu.Unlock()
			if len(f.observer.seen) != 0 {
				t.Errorf("observer = %+v, want nothing", f.observer.seen)
			}
		})
	}
}

func TestGateStatusesCoalesceWhileGitHubIsSlow(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	h := newGatedHook("doorstep/blog/before/checks")
	f.srv.OnCreateStatus(h.hook)
	g := f.mirror(t, func(o *GateStatusOptions) { o.Apps = map[string]GateStatusApp{"blog": {Messages: true}} })
	d := *baseDeployment(42, core.StateVerifying)

	record(t, g, d, gate("checks", core.GatePhaseBefore, core.GatePassed, "green"))
	h.waitEntered(t)

	started := time.Now()
	record(t, g, d, gate("health", core.GatePhaseAfter, core.GatePending, "Progressing"))
	record(t, g, d, gate("soak", core.GatePhaseAfter, core.GatePending, "soaking"))
	record(t, g, d, gate("health", core.GatePhaseAfter, core.GatePending, "still Progressing"))
	record(t, g, d, gate("health", core.GatePhaseAfter, core.GatePassed, "Healthy"))
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Errorf("GateRecorded blocked for %s while GitHub was slow", elapsed)
	}
	close(h.release)
	closeMirror(t, g)

	var got []string
	for _, st := range f.posted() {
		got = append(got, st.Context+"="+st.State+":"+st.Description)
	}
	want := []string{
		"doorstep/blog/before/checks=success:green",
		"doorstep/blog/after/health=success:Healthy",
		"doorstep/blog/after/soak=pending:soaking",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("posted:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if f.observer.count(TypeGitHub, ResultSent) != 3 {
		t.Errorf("observer = %+v, want three sent", f.observer.seen)
	}
}

func TestGateStatusesKeepOrderPerContext(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	g := f.mirror(t)
	d := *baseDeployment(42, core.StateVerifying)
	statuses := []core.GateStatus{core.GatePending, core.GatePassed}
	for i, status := range statuses {
		record(t, g, d, gate("health", core.GatePhaseAfter, status, string(status)))
		waitFor(t, "status delivery", func() bool { return len(f.posted()) == i+1 })
	}
	closeMirror(t, g)
	posted := f.posted()
	if len(posted) != 2 || posted[0].State != "pending" || posted[1].State != "success" {
		t.Errorf("posted = %+v, want pending then success", posted)
	}
}

func TestGateStatusesRetry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		failures  int
		reply     githubtest.StatusReply
		wantCalls int64
		wantSent  int
		wantWait  time.Duration
	}{
		{name: "server error", failures: 2, reply: githubtest.StatusReply{Code: http.StatusBadGateway, Message: "bad gateway"}, wantCalls: 3, wantSent: 1},
		{name: "rate limited", failures: 1, reply: githubtest.StatusReply{Code: http.StatusTooManyRequests, Message: "slow down", Header: http.Header{"Retry-After": {"1"}}}, wantCalls: 2, wantSent: 1},
		{name: "secondary rate limit waits a minute", failures: 1, reply: githubtest.StatusReply{Code: http.StatusForbidden, Message: "You have exceeded a secondary rate limit"}, wantCalls: 2, wantSent: 1, wantWait: time.Minute},
		{name: "gives up after four attempts", failures: 10, reply: githubtest.StatusReply{Code: http.StatusServiceUnavailable, Message: "unavailable"}, wantCalls: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newStatusFixture(t)
			clock := clocktest.New(time.Now())
			f.app = apptest.NewAt(t, f.srv, clock.Now)
			var calls atomic.Int32
			f.srv.OnCreateStatus(func(*http.Request, githubtest.Status) *githubtest.StatusReply {
				if int(calls.Add(1)) <= tt.failures {
					return &tt.reply
				}
				return nil
			})
			var slept []time.Duration
			var mu sync.Mutex
			g := f.mirror(t, func(o *GateStatusOptions) {
				o.Retry.Sleep = func(ctx context.Context, d time.Duration) error {
					mu.Lock()
					slept = append(slept, d)
					mu.Unlock()
					clock.Advance(d)
					return ctx.Err()
				}
			})
			record(t, g, *baseDeployment(42, core.StateVerifying), gate("health", core.GatePhaseAfter, core.GatePassed, "Healthy"))
			closeMirror(t, g)
			if f.srv.StatusCalls() != tt.wantCalls {
				t.Errorf("calls = %d, want %d", f.srv.StatusCalls(), tt.wantCalls)
			}
			if len(f.posted()) != tt.wantSent {
				t.Errorf("posted = %+v, want %d", f.posted(), tt.wantSent)
			}
			if f.observer.count(TypeGitHub, ResultSent) != tt.wantSent || f.observer.count(TypeGitHub, ResultFailed) != 1-tt.wantSent {
				t.Errorf("observer = %+v", f.observer.seen)
			}
			if marked := f.results.posted(); len(marked) != tt.wantSent {
				t.Errorf("marked posted %v, want only a delivered status marked: a transient failure is retried at the next start", marked)
			}
			mu.Lock()
			defer mu.Unlock()
			var waited time.Duration
			for _, d := range slept {
				waited += d
			}
			switch {
			case tt.wantWait > 0 && waited != tt.wantWait:
				t.Errorf("slept %v, want %s in all before the second call", slept, tt.wantWait)
			case tt.wantWait == 0 && int64(len(slept)) != tt.wantCalls-1:
				t.Errorf("slept %v, want %d sleeps", slept, tt.wantCalls-1)
			}
			if tt.reply.Header != nil && (len(slept) == 0 || slept[0] != time.Second) {
				t.Errorf("slept %v, want the Retry-After of 1s", slept)
			}
		})
	}
}

func TestGateStatusesPermissionDenied(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(f *statusFixture)
	}{
		{name: "forbidden", setup: func(f *statusFixture) {
			f.srv.OnCreateStatus(func(*http.Request, githubtest.Status) *githubtest.StatusReply {
				return &githubtest.StatusReply{Code: http.StatusForbidden, Message: "Resource not accessible by integration"}
			})
		}},
		{name: "not found", setup: func(f *statusFixture) {
			f.srv.OnCreateStatus(func(*http.Request, githubtest.Status) *githubtest.StatusReply {
				return &githubtest.StatusReply{Code: http.StatusNotFound, Message: "Not Found"}
			})
		}},
		{name: "unprocessable", setup: func(f *statusFixture) {
			f.srv.OnCreateStatus(func(*http.Request, githubtest.Status) *githubtest.StatusReply {
				return &githubtest.StatusReply{Code: http.StatusUnprocessableEntity, Message: "No commit found for SHA"}
			})
		}},
		{name: "not installed", setup: func(f *statusFixture) { f.srv.Uninstall(1) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newStatusFixture(t)
			tt.setup(f)
			g := f.mirror(t)
			d := *baseDeployment(42, core.StateVerifying)
			record(t, g, d, gate("health", core.GatePhaseAfter, core.GatePending, "Progressing"))
			record(t, g, d, gate("checks", core.GatePhaseBefore, core.GatePassed, "green"))
			closeMirror(t, g)
			if f.srv.StatusCalls() > 2 {
				t.Errorf("calls = %d, want no retries", f.srv.StatusCalls())
			}
			if marked, want := f.results.posted(), []string{"42/health=pending refused", "42/checks=passed refused"}; !slices.Equal(marked, want) {
				t.Errorf("marked posted %v, want %v: a refusal settles the status", marked, want)
			}
			if f.observer.count(TypeGitHub, ResultFailed) != 2 {
				t.Errorf("observer = %+v, want two failures", f.observer.seen)
			}
			warnings := f.logs.count(t, "cannot mirror gates to github", "WARN")
			if tt.name == "unprocessable" {
				if warnings != 0 {
					t.Errorf("permission warnings = %d for a 422, want 0", warnings)
				}
				return
			}
			if warnings != 1 {
				t.Errorf("permission warnings = %d, want exactly 1", warnings)
			}
			if !strings.Contains(f.logs.String(), "Commit statuses: Read and write") {
				t.Errorf("warning lacks the permission hint: %s", f.logs.String())
			}
		})
	}
}

func TestGateStatusesDropWhenFull(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	h := newGatedHook("doorstep/blog/before/a")
	f.srv.OnCreateStatus(h.hook)
	g := f.mirror(t, func(o *GateStatusOptions) { o.MaxPending = 2 })
	d := *baseDeployment(42, core.StateVerifying)

	record(t, g, d, gate("a", core.GatePhaseBefore, core.GatePassed, "a"))
	h.waitEntered(t)
	record(t, g, d, gate("b", core.GatePhaseBefore, core.GatePassed, "b"))
	record(t, g, d, gate("c", core.GatePhaseBefore, core.GatePassed, "c"))
	record(t, g, d, gate("b", core.GatePhaseBefore, core.GateFailed, "b again"))
	record(t, g, d, gate("d", core.GatePhaseBefore, core.GatePassed, "d"))
	close(h.release)
	closeMirror(t, g)

	var got []string
	for _, st := range f.posted() {
		got = append(got, st.Context+"="+st.State)
	}
	want := []string{"doorstep/blog/before/a=success", "doorstep/blog/before/b=failure", "doorstep/blog/before/c=success"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("posted %v, want %v", got, want)
	}
	if marked, want := f.results.posted(), []string{"42/a=passed accepted", "42/b=failed accepted", "42/c=passed accepted"}; !slices.Equal(marked, want) {
		t.Errorf("marked posted %v, want %v: the dropped d stays unposted", marked, want)
	}
	if f.observer.count(TypeGitHub, ResultDropped) != 1 {
		t.Errorf("observer = %+v, want one drop", f.observer.seen)
	}
	if f.logs.count(t, "gate commit status dropped", "WARN") != 1 {
		t.Errorf("drop warnings = %d, want 1", f.logs.count(t, "gate commit status dropped", "WARN"))
	}
}

func TestGateStatusesCloseDeadline(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	h := newGatedHook("doorstep/blog/before/a")
	f.srv.OnCreateStatus(h.hook)
	g := f.mirror(t, func(o *GateStatusOptions) { o.Retry.Attempts = 1 })
	d := *baseDeployment(42, core.StateVerifying)
	record(t, g, d, gate("a", core.GatePhaseBefore, core.GatePassed, "a"))
	h.waitEntered(t)
	record(t, g, d, gate("b", core.GatePhaseBefore, core.GatePassed, "b"))

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := g.Close(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close = %v, want DeadlineExceeded", err)
	}
	if f.observer.count(TypeGitHub, ResultFailed) != 1 || f.observer.count(TypeGitHub, ResultDropped) != 1 {
		t.Errorf("observer = %+v, want the in-flight status failed and the queued one dropped", f.observer.seen)
	}

	record(t, g, d, gate("c", core.GatePhaseBefore, core.GatePassed, "c"))
	if f.observer.count(TypeGitHub, ResultDropped) != 2 {
		t.Errorf("observer = %+v, want a status recorded after Close dropped", f.observer.seen)
	}
	if err := g.Close(t.Context()); err != nil {
		t.Errorf("second Close = %v", err)
	}
	if len(f.posted()) != 0 {
		t.Errorf("posted = %+v", f.posted())
	}
	if marked := f.results.posted(); len(marked) != 0 {
		t.Errorf("marked posted %v, want nothing marked when the mirror closes first", marked)
	}
}

func TestGateStatusesMarkTheStatusOfTheGateThatWasPosted(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	f.results.markErr = errors.New("database is down")
	g := f.mirror(t)
	d := *baseDeployment(42, core.StateFailed)
	f.results.set(d.ID, gate("health", core.GatePhaseAfter, core.GatePending, ""), gate("soak", core.GatePhaseAfter, core.GateNotEvaluated, ""))
	g.Notify(t.Context(), ended(core.NotificationDeployFailed, &d))
	closeMirror(t, g)

	if marked, want := f.results.posted(), []string{"42/health=pending accepted", "42/soak=not_evaluated accepted"}; !slices.Equal(marked, want) {
		t.Errorf("marked posted %v, want %v", marked, want)
	}
	if n := f.logs.count(t, "cannot record a posted gate commit status", "WARN"); n != 2 {
		t.Errorf("warnings = %d, want one per failed mark", n)
	}
}

func TestNewGateStatusesNeedsReposAndResults(t *testing.T) {
	t.Parallel()

	if _, err := NewGateStatuses(GateStatusOptions{Results: &fakeGateResults{}}); err == nil {
		t.Error("NewGateStatuses without repositories succeeded")
	}
	f := newStatusFixture(t)
	if _, err := NewGateStatuses(GateStatusOptions{Repos: f.app}); err == nil {
		t.Error("NewGateStatuses without gate results succeeded")
	}
}

func ended(kind core.NotificationKind, d *core.Deployment) core.Notification {
	return core.Notification{Kind: kind, Target: d.Target, Deployment: d}
}

func finalStatuses(posted []githubtest.Status) map[string]string {
	final := map[string]string{}
	for _, st := range posted {
		final[st.Context] = st.State + ": " + st.Description
	}
	return final
}

func TestGateStatusesSettlePendingGatesWhenDeploymentEnds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		kind       core.NotificationKind
		deployment *core.Deployment
		want       string
	}{
		{name: "failed", kind: core.NotificationDeployFailed, deployment: baseDeployment(42, core.StateFailed), want: "error: Not evaluated: deployment failed"},
		{name: "cancelled", kind: core.NotificationDeployCancelled, deployment: baseDeployment(42, core.StateCancelled), want: "error: Not evaluated: deployment cancelled"},
		{name: "superseded", kind: core.NotificationDeploySuperseded, deployment: baseDeployment(42, core.StateSuperseded), want: "error: Not evaluated: deployment superseded"},
		{name: "skipped", kind: core.NotificationDeploySkipped, deployment: baseDeployment(42, core.StateSkipped), want: "error: Not evaluated: deployment skipped"},
		{
			name: "rollback failed",
			kind: core.NotificationDeployFailed,
			deployment: func() *core.Deployment {
				d := rollbackDeployment(core.StateFailed)
				d.Commit.SHA = testSHA
				return d
			}(),
			want: "error: Rollback #13: Not evaluated: deployment failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newStatusFixture(t)
			g := f.mirror(t, func(o *GateStatusOptions) { o.Apps = map[string]GateStatusApp{"blog": {Messages: true}} })
			d := *tt.deployment
			smoke := gate("staging-smoke", core.GatePhaseStaging, core.GatePending, "running")
			health := gate("staging-health", core.GatePhaseStaging, core.GatePending, "Progressing")
			checks := gate("checks", core.GatePhaseBefore, core.GatePassed, "green")
			soak := gate("soak", core.GatePhaseAfter, core.GatePending, "soaking")
			for _, r := range []core.GateResult{checks, smoke, health, soak} {
				r.DeploymentID = d.ID
				record(t, g, d, r)
			}
			smoke.Status, smoke.Message = core.GateFailed, "smoke failed"
			record(t, g, d, smoke)
			health.Status = core.GateNotEvaluated
			f.results.set(d.ID, checks, smoke, health, soak)

			g.Notify(t.Context(), ended(tt.kind, &d))
			closeMirror(t, g)

			got := finalStatuses(f.posted())
			prefix := ""
			if d.Kind == core.KindRollback {
				prefix = "Rollback #13: "
			}
			want := map[string]string{
				"doorstep/blog/before/checks":          "success: " + prefix + "green",
				"doorstep/blog/staging/staging-smoke":  "failure: " + prefix + "smoke failed",
				"doorstep/blog/staging/staging-health": tt.want,
				"doorstep/blog/after/soak":             tt.want,
			}
			if len(got) != len(want) {
				t.Fatalf("final statuses = %v, want %v", got, want)
			}
			for name, state := range want {
				if got[name] != state {
					t.Errorf("%s = %q, want %q", name, got[name], state)
				}
			}
		})
	}
}

func TestGateStatusesSettleOnlyWhenDeploymentStopsShort(t *testing.T) {
	t.Parallel()

	for _, kind := range []core.NotificationKind{core.NotificationDeployQueued, core.NotificationDeployStarted, core.NotificationDeployRetrying, core.NotificationDeploySucceeded, core.NotificationDeployRolledBack, core.NotificationLockChanged} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			f := newStatusFixture(t)
			g := f.mirror(t)
			d := *baseDeployment(42, core.StateSyncing)
			f.results.set(d.ID, gate("health", core.GatePhaseAfter, core.GatePending, ""))
			g.Notify(t.Context(), ended(kind, &d))
			g.Notify(t.Context(), core.Notification{Kind: core.NotificationDeployFailed, Target: d.Target})
			closeMirror(t, g)
			if f.srv.StatusCalls() != 0 || f.results.calls != 0 {
				t.Errorf("status calls = %d, result reads = %d, want none", f.srv.StatusCalls(), f.results.calls)
			}
		})
	}
}

func TestGateStatusesSettleSkipsAppsWithoutStatuses(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	g := f.mirror(t)
	d := *baseDeployment(42, core.StateFailed)
	d.Target.App = "other"
	f.results.set(d.ID, gate("health", core.GatePhaseAfter, core.GatePending, ""))
	g.Notify(t.Context(), ended(core.NotificationDeployFailed, &d))
	closeMirror(t, g)
	if f.srv.StatusCalls() != 0 || f.results.calls != 0 {
		t.Errorf("status calls = %d, result reads = %d, want none", f.srv.StatusCalls(), f.results.calls)
	}
}

func TestGateStatusesSettleWithoutResults(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	f.results.err = errors.New("database is down")
	g := f.mirror(t)
	d := *baseDeployment(42, core.StateFailed)
	g.Notify(t.Context(), ended(core.NotificationDeployFailed, &d))
	closeMirror(t, g)
	if f.srv.StatusCalls() != 0 {
		t.Errorf("status calls = %d, want none", f.srv.StatusCalls())
	}
	if f.logs.count(t, "cannot settle pending gate commit statuses", "WARN") != 1 {
		t.Errorf("logs = %s, want one warning", f.logs.String())
	}
}

func TestGateStatusesSettleUpdatesAfterTheEnd(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	g := f.mirror(t)
	d := *baseDeployment(42, core.StateCancelled)
	g.Notify(t.Context(), ended(core.NotificationDeployCancelled, &d))

	record(t, g, d, gate("window", core.GatePhaseBefore, core.GatePending, "outside the window"))
	record(t, g, d, gate("checks", core.GatePhaseBefore, core.GatePending, "waiting"))
	record(t, g, d, gate("checks", core.GatePhaseBefore, core.GatePassed, "green"))
	closeMirror(t, g)

	got := finalStatuses(f.posted())
	want := map[string]string{
		"doorstep/blog/before/window": "error: Not evaluated: deployment cancelled",
		"doorstep/blog/before/checks": "success: Gate passed",
	}
	if len(got) != len(want) {
		t.Fatalf("final statuses = %v, want %v", got, want)
	}
	for name, state := range want {
		if got[name] != state {
			t.Errorf("%s = %q, want %q", name, got[name], state)
		}
	}
}

func TestGateStatusesSettleAGateThatReportsWhileTheResultsAreRead(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	g := f.mirror(t)
	d := *baseDeployment(42, core.StateCancelled)
	f.results.during = func() { record(t, g, d, gate("window", core.GatePhaseBefore, core.GatePending, "outside the window")) }
	g.Notify(t.Context(), ended(core.NotificationDeployCancelled, &d))
	closeMirror(t, g)

	if got := finalStatuses(f.posted())["doorstep/blog/before/window"]; got != "error: Not evaluated: deployment cancelled" {
		t.Errorf("window = %q, want the settled error", got)
	}
}

func TestGateStatusesRememberABoundedNumberOfEndedDeployments(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	g := f.mirror(t, func(o *GateStatusOptions) { o.MaxPending = 1 })
	first := *baseDeployment(42, core.StateFailed)
	second := *baseDeployment(43, core.StateFailed)
	g.Notify(t.Context(), ended(core.NotificationDeployFailed, &first))
	g.Notify(t.Context(), ended(core.NotificationDeployFailed, &second))
	record(t, g, first, gate("health", core.GatePhaseAfter, core.GatePending, ""))
	closeMirror(t, g)

	if got := finalStatuses(f.posted())["doorstep/blog/after/health"]; got != "pending: Gate pending" {
		t.Errorf("health = %q, want the forgotten deployment's status posted as recorded", got)
	}
}

func TestGateStatusesSettleAfterRestart(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	g := f.mirror(t)
	d := *baseDeployment(42, core.StateFailed)
	f.results.set(d.ID, gate("health", core.GatePhaseAfter, core.GatePending, ""), gate("checks", core.GatePhaseBefore, core.GatePassed, ""))
	g.Notify(t.Context(), ended(core.NotificationDeployFailed, &d))
	closeMirror(t, g)
	posted := f.posted()
	want := githubtest.Status{
		Context: "doorstep/blog/after/health", State: "error", Description: "Not evaluated: deployment failed",
		TargetURL: "https://doorstep.example.com/apps/blog/deployments/12",
	}
	if len(posted) != 1 || posted[0] != want {
		t.Errorf("posted = %+v, want %+v", posted, want)
	}
}

func TestGateStatusesSettleEnded(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	g := f.mirror(t)
	pending := func(d *core.Deployment, results ...core.GateResult) core.PendingGates {
		for i := range results {
			results[i].DeploymentID = d.ID
		}
		return core.PendingGates{Deployment: *d, Results: results}
	}
	failed := baseDeployment(42, core.StateFailed)
	other := baseDeployment(46, core.StateFailed)
	other.Target.App = "other"
	ended := []core.PendingGates{
		pending(failed, gate("health", core.GatePhaseAfter, core.GateNotEvaluated, ""), gate("checks", core.GatePhaseBefore, core.GatePassed, "")),
		pending(baseDeployment(43, core.StateCancelled), gate("window", core.GatePhaseBefore, core.GateNotEvaluated, "")),
		pending(baseDeployment(44, core.StateVerifying), gate("soak", core.GatePhaseAfter, core.GateNotEvaluated, "")),
		pending(baseDeployment(44, core.StateVerifying), gate("smoke", core.GatePhaseAfter, core.GatePassed, "")),
		pending(baseDeployment(45, core.StateSucceeded), gate("e2e", core.GatePhaseAfter, core.GateNotEvaluated, ""), gate("load", core.GatePhaseAfter, core.GateFailed, "")),
		pending(baseDeployment(47, core.StateSuperseded), gate("lint", core.GatePhaseBefore, core.GateSkipped, "")),
		pending(other, gate("lock", core.GatePhaseBefore, core.GateNotEvaluated, ""), gate("scan", core.GatePhaseBefore, core.GatePassed, "")),
	}

	if got := g.SettleEnded(t.Context(), ended); got != 5 {
		t.Errorf("SettleEnded = %d, want 5", got)
	}
	if got := g.SettleEnded(t.Context(), ended); got != 5 {
		t.Errorf("SettleEnded again = %d, want 5", got)
	}
	record(t, g, *failed, gate("health", core.GatePhaseAfter, core.GatePending, ""))
	closeMirror(t, g)

	if f.results.calls != 0 {
		t.Errorf("result reads = %d, want none", f.results.calls)
	}
	got := finalStatuses(f.posted())
	want := map[string]string{
		"doorstep/blog/after/health":  "error: Not evaluated: deployment failed",
		"doorstep/blog/before/checks": "success: Gate passed",
		"doorstep/blog/before/window": "error: Not evaluated: deployment cancelled",
		"doorstep/blog/after/load":    "failure: Gate failed",
		"doorstep/blog/before/lint":   "success: Gate skipped",
	}
	if len(got) != len(want) {
		t.Fatalf("final statuses = %v, want %v", got, want)
	}
	for name, state := range want {
		if got[name] != state {
			t.Errorf("%s = %q, want %q", name, got[name], state)
		}
	}
}

func TestGateStatusesPostAVerdictLiveAndFromTheSettle(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	g := f.mirror(t)
	d := *baseDeployment(42, core.StateFailed)
	soak := gate("soak", core.GatePhaseAfter, core.GateFailed, "")
	record(t, g, d, soak)
	if got := g.SettleEnded(t.Context(), []core.PendingGates{{Deployment: d, Results: []core.GateResult{soak}}}); got != 1 {
		t.Errorf("SettleEnded = %d, want 1", got)
	}
	closeMirror(t, g)

	for _, st := range f.posted() {
		if st.Context != "doorstep/blog/after/soak" || st.State != "failure" || st.Description != "Gate failed" {
			t.Errorf("posted %+v, want only the failed soak", st)
		}
	}
	marked := f.results.posted()
	if len(marked) == 0 || len(marked) != len(f.posted()) {
		t.Fatalf("marked posted %v for %d posts, want one mark per post", marked, len(f.posted()))
	}
	for _, m := range marked {
		if m != "42/soak=failed accepted" {
			t.Errorf("marked %q, want 42/soak=failed accepted", m)
		}
	}
}

func TestGateStatusesSettleKeepsAQueuedStatusOfALaterDeployment(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	h := newGatedHook("doorstep/blog/before/checks")
	f.srv.OnCreateStatus(h.hook)
	g := f.mirror(t)
	earlier := *baseDeployment(42, core.StateSucceeded)
	later := *baseDeployment(43, core.StateVerifying)

	record(t, g, later, gate("checks", core.GatePhaseBefore, core.GatePassed, ""))
	h.waitEntered(t)
	record(t, g, later, gate("health", core.GatePhaseAfter, core.GatePending, ""))
	health := gate("health", core.GatePhaseAfter, core.GateFailed, "")
	if got := g.SettleEnded(t.Context(), []core.PendingGates{{Deployment: earlier, Results: []core.GateResult{health}}}); got != 0 {
		t.Errorf("SettleEnded = %d, want 0: the later deployment's status was kept", got)
	}
	close(h.release)
	closeMirror(t, g)

	if got := finalStatuses(f.posted())["doorstep/blog/after/health"]; got != "pending: Gate pending" {
		t.Errorf("health = %q, want the later deployment's pending status", got)
	}
	if marked := f.results.posted(); slices.Contains(marked, "42/health=failed accepted") {
		t.Errorf("marked posted %v, want the earlier verdict left unposted", marked)
	}
}

func TestGateStatusesPostNotEvaluatedAsError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		messages bool
		settle   bool
		want     string
	}{
		{name: "after the settle", settle: true, want: "error: Not evaluated: deployment cancelled"},
		{name: "after a restart", want: "error: Not evaluated"},
		{name: "after a restart with messages", messages: true, want: "error: Not evaluated"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newStatusFixture(t)
			g := f.mirror(t, func(o *GateStatusOptions) { o.Apps = map[string]GateStatusApp{"blog": {Messages: tt.messages}} })
			d := *baseDeployment(42, core.StateCancelled)
			if tt.settle {
				g.Notify(t.Context(), ended(core.NotificationDeployCancelled, &d))
			}
			record(t, g, d, gate("window", core.GatePhaseBefore, core.GateNotEvaluated, "outside the window"))
			closeMirror(t, g)

			if got := finalStatuses(f.posted())["doorstep/blog/before/window"]; got != tt.want {
				t.Errorf("window = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGateStatusesSettleEndedStopsWhenCancelled(t *testing.T) {
	t.Parallel()

	f := newStatusFixture(t)
	g := f.mirror(t)
	ended := []core.PendingGates{{Deployment: *baseDeployment(42, core.StateFailed), Results: []core.GateResult{gate("health", core.GatePhaseAfter, core.GateNotEvaluated, "")}}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if got := g.SettleEnded(ctx, ended); got != 0 {
		t.Errorf("SettleEnded = %d, want 0", got)
	}
	closeMirror(t, g)
	if f.srv.StatusCalls() != 0 {
		t.Errorf("status calls = %d, want none", f.srv.StatusCalls())
	}
}
