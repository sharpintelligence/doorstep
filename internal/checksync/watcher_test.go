package checksync_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/checksync"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const (
	repository = "example-org/gitops"
	checkName  = "converge / apply"
	commit     = "0123456789abcdef0123456789abcdef01234567"
)

var (
	target = core.AppTarget("datastore")
	since  = time.Date(2026, 3, 4, 10, 0, 0, 0, time.UTC)
)

type fakeRuns struct {
	mu      sync.Mutex
	reads   [][]github.CheckRun
	errs    []error
	calls   int
	queried []string
}

func (f *fakeRuns) CheckRuns(_ context.Context, repo, sha, name string) ([]github.CheckRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := min(f.calls, max(len(f.reads), len(f.errs))-1)
	f.calls++
	f.queried = append(f.queried, repo+"@"+sha+" "+name)
	if i < len(f.errs) && f.errs[i] != nil {
		return nil, f.errs[i]
	}
	if i < len(f.reads) {
		return f.reads[i], nil
	}
	return nil, nil
}

func (f *fakeRuns) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func run(id int64, status, conclusion string, started time.Time) github.CheckRun {
	return github.CheckRun{
		ID:         id,
		Name:       checkName,
		Status:     status,
		Conclusion: conclusion,
		StartedAt:  started.Format(time.RFC3339),
		HTMLURL:    "https://github.example/runs/" + strconv.FormatInt(id, 10),
		App:        github.AppRef{Slug: checksync.ActionsApp},
	}
}

func completed(id int64, conclusion string, started time.Time) github.CheckRun {
	return run(id, "completed", conclusion, started)
}

func newWatcher(t *testing.T, runs *fakeRuns) *checksync.Watcher {
	t.Helper()
	w, err := checksync.New(checksync.Options{
		Runs:         runs,
		Apps:         map[core.Target]checksync.App{target: {Repository: repository, Check: checkName}},
		PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return w
}

func request() engine.SyncRequest {
	return engine.SyncRequest{Target: target, Revision: commit, Since: since}
}

func TestCheck(t *testing.T) {
	t.Parallel()

	after := since.Add(time.Minute)
	tests := []struct {
		name       string
		runs       []github.CheckRun
		wantReady  bool
		wantReason core.SyncFailureReason
		wantClass  core.FailureClass
		wantErr    error
		wantText   string
	}{
		{name: "success", runs: []github.CheckRun{completed(1, "success", after)}, wantReady: true, wantText: "succeeded"},
		{name: "failure", runs: []github.CheckRun{completed(1, "failure", after)}, wantReason: core.SyncReasonCheckRunFailed, wantClass: core.FailureVersion, wantErr: core.ErrSyncFailed, wantText: "concluded failure"},
		{name: "timed out", runs: []github.CheckRun{completed(1, "timed_out", after)}, wantReason: core.SyncReasonCheckRunFailed, wantClass: core.FailureVersion, wantErr: core.ErrSyncFailed, wantText: "concluded timed_out"},
		{name: "cancelled is not a result", runs: []github.CheckRun{completed(1, "cancelled", after)}, wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient, wantText: "concluded cancelled, which is not a result"},
		{name: "skipped is not a result", runs: []github.CheckRun{completed(1, "skipped", after)}, wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient, wantText: "concluded skipped"},
		{name: "neutral is not a result", runs: []github.CheckRun{completed(1, "neutral", after)}, wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient, wantText: "concluded neutral"},
		{name: "stale is not a result", runs: []github.CheckRun{completed(1, "stale", after)}, wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient, wantText: "concluded stale"},
		{name: "action required is not a result", runs: []github.CheckRun{completed(1, "action_required", after)}, wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient, wantText: "concluded action_required"},
		{name: "in progress", runs: []github.CheckRun{run(1, "in_progress", "", after)}, wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient, wantText: "is in_progress"},
		{name: "no run", wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient, wantText: "no check run"},
		{
			name:       "a run started before pinning is ignored",
			runs:       []github.CheckRun{completed(1, "success", since.Add(-checksync.ClockSkew-time.Second))},
			wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient, wantText: "no check run",
		},
		{name: "a run within the clock skew counts", runs: []github.CheckRun{completed(1, "success", since.Add(-30*time.Second))}, wantReady: true},
		{
			name: "another app's run of the same name is ignored",
			runs: []github.CheckRun{func() github.CheckRun {
				r := completed(1, "success", after)
				r.App.Slug = "other-ci"
				return r
			}()},
			wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient,
		},
		{
			name: "a run of another name is ignored",
			runs: []github.CheckRun{func() github.CheckRun {
				r := completed(1, "success", after)
				r.Name = "converge / plan"
				return r
			}()},
			wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient,
		},
		{
			name: "a run without a start time is ignored",
			runs: []github.CheckRun{func() github.CheckRun {
				r := completed(1, "success", after)
				r.StartedAt = ""
				return r
			}()},
			wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient,
		},
		{name: "a newer success decides over an older failure", runs: []github.CheckRun{completed(2, "success", after.Add(time.Minute)), completed(1, "failure", after)}, wantReady: true},
		{name: "a newer cancelled run decides over an older success", runs: []github.CheckRun{completed(1, "success", after), completed(2, "cancelled", after.Add(time.Minute))}, wantReason: core.SyncReasonNoCheckRun, wantClass: core.FailureTransient},
		{name: "the higher id decides between runs started together", runs: []github.CheckRun{completed(3, "failure", after), completed(2, "success", after)}, wantReason: core.SyncReasonCheckRunFailed, wantClass: core.FailureVersion, wantErr: core.ErrSyncFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runs := &fakeRuns{reads: [][]github.CheckRun{tt.runs}}
			status, err := newWatcher(t, runs).Check(t.Context(), request())
			if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
				t.Fatalf("Check error = %v, want %v", err, tt.wantErr)
			}
			if status.Ready() != tt.wantReady {
				t.Errorf("Ready = %t, want %t (%+v)", status.Ready(), tt.wantReady, status)
			}
			switch {
			case tt.wantReady && status.Failure != nil:
				t.Errorf("Failure = %+v, want none", status.Failure)
			case !tt.wantReady && (status.Failure == nil || status.Failure.Reason != tt.wantReason || status.Failure.Class != tt.wantClass):
				t.Errorf("Failure = %+v, want %s %s", status.Failure, tt.wantReason, tt.wantClass)
			}
			text := status.Health.Message
			if status.Failure != nil {
				text = status.Failure.Message
			}
			if !strings.Contains(text, tt.wantText) {
				t.Errorf("message = %q, want it to contain %q", text, tt.wantText)
			}
			if status.Revision != "" {
				t.Errorf("Revision = %q, want none: a check run is not an Argo CD revision", status.Revision)
			}
			if want := repository + "@" + commit + " " + checkName; len(runs.queried) != 1 || runs.queried[0] != want {
				t.Errorf("queried %v, want [%s]", runs.queried, want)
			}
		})
	}
}

func TestWaitSynced(t *testing.T) {
	t.Parallel()

	after := since.Add(time.Minute)
	tests := []struct {
		name       string
		reads      [][]github.CheckRun
		errs       []error
		wantReady  bool
		wantErr    error
		wantReason core.SyncFailureReason
		wantReads  int
	}{
		{
			name:      "waits through a cancelled run for a newer success",
			reads:     [][]github.CheckRun{nil, {run(1, "in_progress", "", after)}, {completed(1, "cancelled", after)}, {completed(1, "cancelled", after), completed(2, "success", after.Add(time.Minute))}},
			wantReady: true,
			wantReads: 4,
		},
		{
			name:       "a failure ends the wait",
			reads:      [][]github.CheckRun{{run(1, "queued", "", after)}, {completed(1, "failure", after)}},
			wantErr:    core.ErrSyncFailed,
			wantReason: core.SyncReasonCheckRunFailed,
			wantReads:  2,
		},
		{
			name:      "read errors are retried",
			reads:     [][]github.CheckRun{nil, {completed(1, "success", after)}},
			errs:      []error{errors.New("connection reset"), nil},
			wantReady: true,
			wantReads: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runs := &fakeRuns{reads: tt.reads, errs: tt.errs}
			w, err := checksync.New(checksync.Options{
				Runs: runs,
				Apps: map[core.Target]checksync.App{target: {Repository: repository, Check: checkName}},
				Wait: func(context.Context, time.Duration) error { return nil },
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			status, err := w.WaitSynced(t.Context(), request(), nil)
			if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
				t.Fatalf("WaitSynced error = %v, want %v", err, tt.wantErr)
			}
			if status.Ready() != tt.wantReady {
				t.Errorf("Ready = %t, want %t", status.Ready(), tt.wantReady)
			}
			if tt.wantReason != "" && (status.Failure == nil || status.Failure.Reason != tt.wantReason) {
				t.Errorf("Failure = %+v, want %s", status.Failure, tt.wantReason)
			}
			if got := runs.count(); got != tt.wantReads {
				t.Errorf("reads = %d, want %d", got, tt.wantReads)
			}
		})
	}
}

func TestWaitSyncedDeadline(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		reads    [][]github.CheckRun
		errs     []error
		wantText string
	}{
		{name: "no run", reads: [][]github.CheckRun{nil}, wantText: "no check run"},
		{name: "only runs that are not results", reads: [][]github.CheckRun{{completed(1, "cancelled", since.Add(time.Minute))}}, wantText: "not a result"},
		{name: "check runs never read", errs: []error{errors.New("bad gateway")}, wantText: "not read yet"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runs := &fakeRuns{reads: tt.reads, errs: tt.errs}
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			status, err := newWatcher(t, runs).WaitSynced(ctx, request(), nil)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("WaitSynced error = %v, want the deadline", err)
			}
			if status.Ready() || status.Failure == nil || status.Failure.Reason != core.SyncReasonNoCheckRun || status.Failure.Class != core.FailureTransient {
				t.Fatalf("status = %+v, want a transient %s failure", status, core.SyncReasonNoCheckRun)
			}
			if !strings.Contains(status.Failure.Message, tt.wantText) {
				t.Errorf("message = %q, want it to contain %q", status.Failure.Message, tt.wantText)
			}
			if runs.count() < 1 {
				t.Errorf("reads = %d, want at least one", runs.count())
			}
		})
	}
}

func TestWaitSyncedReadsOnceAfterTheDeadline(t *testing.T) {
	t.Parallel()

	runs := &fakeRuns{reads: [][]github.CheckRun{{completed(1, "success", since.Add(time.Minute))}}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	status, err := newWatcher(t, runs).WaitSynced(ctx, request(), nil)
	if err != nil || !status.Ready() {
		t.Fatalf("WaitSynced = %+v, %v; want the completed run to decide", status, err)
	}
	if runs.count() != 1 {
		t.Errorf("reads = %d, want 1", runs.count())
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()

	w := newWatcher(t, &fakeRuns{})
	if _, err := w.Check(t.Context(), engine.SyncRequest{Target: core.AppTarget("exporter"), Revision: commit}); !errors.Is(err, core.ErrSyncTargetNotFound) {
		t.Errorf("Check of an app without a check = %v, want %v", err, core.ErrSyncTargetNotFound)
	}
	if _, err := w.WaitSynced(t.Context(), engine.SyncRequest{Target: target, Revision: "main"}, nil); err == nil {
		t.Error("WaitSynced of a branch name succeeded, want an error")
	}
	if _, err := w.Health(t.Context(), target); !errors.Is(err, core.ErrSyncTargetNotFound) {
		t.Errorf("Health = %v, want %v", err, core.ErrSyncTargetNotFound)
	}
	if !w.Watches(target) || w.Watches(core.AppTarget("exporter")) {
		t.Error("Watches does not match the configured apps")
	}
	for _, opts := range []checksync.Options{
		{},
		{Runs: &fakeRuns{}, Apps: map[core.Target]checksync.App{target: {Repository: repository}}},
		{Runs: &fakeRuns{}, Apps: map[core.Target]checksync.App{{}: {Repository: repository, Check: checkName}}},
	} {
		if _, err := checksync.New(opts); err == nil {
			t.Errorf("New(%+v) succeeded, want an error", opts)
		}
	}
}

func TestWaitSyncedPollsSoonThenBacksOff(t *testing.T) {
	t.Parallel()

	pending := []github.CheckRun{run(1, "in_progress", "", since.Add(time.Minute))}
	runs := &fakeRuns{reads: [][]github.CheckRun{pending, pending, pending, pending, pending, {completed(1, "success", since.Add(time.Minute))}}}
	var delays []time.Duration
	w, err := checksync.New(checksync.Options{
		Runs:         runs,
		Apps:         map[core.Target]checksync.App{target: {Repository: repository, Check: checkName}},
		PollInterval: 5 * time.Second,
		Wait: func(_ context.Context, d time.Duration) error {
			delays = append(delays, d)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if status, err := w.WaitSynced(t.Context(), request(), nil); err != nil || !status.Ready() {
		t.Fatalf("WaitSynced = %+v, %v", status, err)
	}
	if want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}; !slices.Equal(delays, want) {
		t.Errorf("delays = %v, want %v", delays, want)
	}
}
