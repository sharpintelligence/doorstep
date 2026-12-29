package argocd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd/argocdtest"
	"github.com/sharpintelligence/doorstep/internal/clocktest"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/kube"
)

const newDigest = core.Digest("sha256:2222222222222222222222222222222222222222222222222222222222222222")

type fakePods struct {
	mu        sync.Mutex
	pods      []core.PodStatus
	err       error
	calls     int
	digests   []core.Digest
	workloads []core.Workload
	restart   bool
	polled    chan struct{}
}

func newFakePods(pods ...core.PodStatus) *fakePods {
	return &fakePods{pods: pods, polled: make(chan struct{}, 1)}
}

func (f *fakePods) version(digests []core.Digest) VersionPods {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digests = append(f.digests, digests...)
	return f
}

func (f *fakePods) Pods(_ context.Context, workloads []core.Workload) ([]core.PodStatus, error) {
	f.mu.Lock()
	f.calls++
	f.workloads = workloads
	if f.restart {
		for i := range f.pods {
			f.pods[i].Containers = slices.Clone(f.pods[i].Containers)
			for j := range f.pods[i].Containers {
				f.pods[i].Containers[j].Restarts++
			}
		}
	}
	pods, err := append([]core.PodStatus(nil), f.pods...), f.err
	f.mu.Unlock()
	select {
	case f.polled <- struct{}{}:
	default:
	}
	return pods, err
}

func (f *fakePods) set(pods ...core.PodStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pods = pods
}

func (f *fakePods) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakePods) awaitPolls(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-f.polled:
		case <-time.After(5 * time.Second):
			t.Fatal("the watcher did not poll the pods")
		}
	}
}

func newPod(name string, containers ...core.ContainerStatus) core.PodStatus {
	return core.PodStatus{
		Namespace: "blog", Name: name, Node: "pi-1", Phase: "Running", Scheduled: true,
		Images:     []string{"ghcr.io/example-user/blog@" + string(newDigest)},
		Containers: containers,
	}
}

func crashLoop() core.ContainerStatus {
	return core.ContainerStatus{Name: "app", Restarts: 3, Waiting: "CrashLoopBackOff", Terminated: "Error", ExitCode: 1, Message: "back-off 40s restarting failed container"}
}

func progressingAtPin() argocdtest.Application {
	return with(synced(pinSHA), func(a *argocdtest.Application) {
		a.Health = "Progressing"
		a.Resources = []argocdtest.Resource{{Group: "apps", Kind: "Deployment", Namespace: "blog", Name: "web", Status: "Synced", Health: "Progressing"}}
	})
}

func crashFixture(t *testing.T, pods *fakePods, configure func(*Options)) *fixture {
	t.Helper()
	f := newFixture(t, func(o *Options) {
		o.Pods = pods.version
		if configure != nil {
			configure(o)
		}
	})
	f.digests = []core.Digest{newDigest}
	return f
}

func shortWait(o *Options) {
	app := o.Applications[blogTarget]
	app.SyncTimeout = 300 * time.Millisecond
	o.Applications[blogTarget] = app
	o.DegradedGrace = 50 * time.Millisecond
}

func TestWaitSyncedEndsOnCrashLoopingPodsPastTheGrace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		container   core.ContainerStatus
		restart     bool
		wantMessage string
	}{
		{
			name:        "crash loop",
			container:   crashLoop(),
			wantMessage: "pod blog/web-2b-a of the new version on node pi-1 has been in CrashLoopBackOff for 200ms: container app exited with code 1: back-off 40s restarting failed container",
		},
		{
			name:        "restarting after OOM kills",
			container:   core.ContainerStatus{Name: "app", Restarts: 2, Terminated: "OOMKilled", ExitCode: 137},
			restart:     true,
			wantMessage: "pod blog/web-2b-a of the new version on node pi-1 has been restarting after OOMKilled for 200ms: container app exited with code 137",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const grace = 200 * time.Millisecond
			pods := newFakePods(newPod("web-2b-a", tt.container))
			pods.restart = tt.restart
			f := crashFixture(t, pods, func(o *Options) { o.DegradedGrace = grace })
			f.srv.Set(progressingAtPin())
			started := time.Now()
			r := await(t, f.start(t.Context(), blogTarget))
			elapsed := time.Since(started)
			if !errors.Is(r.err, core.ErrSyncCrashLooping) || errors.Is(r.err, core.ErrSyncTimeout) {
				t.Fatalf("WaitSynced error = %v, want only ErrSyncCrashLooping", r.err)
			}
			if elapsed < grace || elapsed > 5*time.Second {
				t.Fatalf("WaitSynced returned after %s, want about %s", elapsed, grace)
			}
			failure := r.status.Failure
			if failure == nil || failure.Reason != core.SyncReasonCrashLooping || failure.Class != core.FailureVersion || failure.Message != tt.wantMessage {
				t.Fatalf("Failure = %+v, want crash_looping/version with %q", failure, tt.wantMessage)
			}
			if r.status.Health.Status != core.HealthProgressing || !r.status.Reached {
				t.Errorf("status = %+v, want the last Application observation", r.status)
			}
			pods.mu.Lock()
			defer pods.mu.Unlock()
			if fmt.Sprint(pods.digests) != fmt.Sprint([]core.Digest{newDigest}) {
				t.Errorf("pods asked for digests %v, want %s", pods.digests, newDigest)
			}
			want := []core.Workload{{Group: "apps", Kind: "Deployment", Namespace: "blog", Name: "web"}}
			if fmt.Sprint(pods.workloads) != fmt.Sprint(want) {
				t.Errorf("pods listed for %v, want %v", pods.workloads, want)
			}
		})
	}
}

func TestWaitSyncedKeepsWaitingOnPodsThatAreNotCrashLooping(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		pods []core.PodStatus
	}{
		{name: "image pull back-off", pods: []core.PodStatus{newPod("a", core.ContainerStatus{Name: "app", Waiting: "ImagePullBackOff"})}},
		{name: "unschedulable", pods: []core.PodStatus{{Namespace: "blog", Name: "a", Phase: "Pending", Images: []string{"ghcr.io/example-user/blog@" + string(newDigest)}}}},
		{name: "containers creating", pods: []core.PodStatus{newPod("a", core.ContainerStatus{Name: "app", Waiting: "ContainerCreating"})}},
		{name: "running but not ready", pods: []core.PodStatus{newPod("a", core.ContainerStatus{Name: "app"})}},
		{name: "OOM killed once and running but not ready", pods: []core.PodStatus{newPod("a", core.ContainerStatus{Name: "app", Restarts: 1, Terminated: "OOMKilled", ExitCode: 137})}},
		{name: "OOM killed once and running again", pods: []core.PodStatus{func() core.PodStatus {
			p := newPod("a", core.ContainerStatus{Name: "app", Ready: true, Restarts: 1, Terminated: "OOMKilled", ExitCode: 137})
			p.Ready = true
			return p
		}()}},
		{name: "crash-looping pod that is terminating", pods: []core.PodStatus{func() core.PodStatus {
			p := newPod("a", crashLoop())
			p.Terminating = true
			return p
		}()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pods := newFakePods(tt.pods...)
			f := crashFixture(t, pods, shortWait)
			f.srv.Set(progressingAtPin())
			r := await(t, f.start(t.Context(), blogTarget))
			if !errors.Is(r.err, core.ErrSyncTimeout) || errors.Is(r.err, core.ErrSyncCrashLooping) {
				t.Fatalf("WaitSynced error = %v, want only ErrSyncTimeout", r.err)
			}
			if r.status.Failure == nil || r.status.Failure.Reason != core.SyncReasonProgressing {
				t.Fatalf("Failure = %+v, want progressing", r.status.Failure)
			}
			if pods.callCount() == 0 {
				t.Error("the watcher never polled the pods")
			}
		})
	}
}

func TestWaitSyncedPollsPodsOnlyForTheNewVersionAtThePin(t *testing.T) {
	t.Parallel()

	t.Run("no digest", func(t *testing.T) {
		t.Parallel()
		pods := newFakePods(newPod("a", crashLoop()))
		f := crashFixture(t, pods, shortWait)
		f.digests = nil
		f.srv.Set(progressingAtPin())
		if r := await(t, f.start(t.Context(), blogTarget)); !errors.Is(r.err, core.ErrSyncTimeout) {
			t.Fatalf("WaitSynced error = %v, want ErrSyncTimeout", r.err)
		}
		if calls := pods.callCount(); calls != 0 || len(pods.digests) != 0 {
			t.Errorf("pods polled %d times for %v, want none", calls, pods.digests)
		}
	})

	t.Run("application not at the pin yet", func(t *testing.T) {
		t.Parallel()
		pods := newFakePods(newPod("a", crashLoop()))
		f := crashFixture(t, pods, shortWait)
		f.ancestry.answer = map[string]bool{otherSHA: false}
		f.srv.Set(with(progressingAtPin(), func(a *argocdtest.Application) { a.Revision = otherSHA }))
		if r := await(t, f.start(t.Context(), blogTarget)); !errors.Is(r.err, core.ErrSyncTimeout) {
			t.Fatalf("WaitSynced error = %v, want ErrSyncTimeout", r.err)
		}
		if calls := pods.callCount(); calls != 0 {
			t.Errorf("pods polled %d times, want none before the Application reaches the pin", calls)
		}
	})

	t.Run("synced and healthy first", func(t *testing.T) {
		t.Parallel()
		pods := newFakePods()
		f := crashFixture(t, pods, nil)
		f.srv.Set(progressingAtPin())
		done := f.start(t.Context(), blogTarget)
		pods.awaitPolls(t, 2)
		f.srv.Update("argocd", "blog", func(a *argocdtest.Application) { a.Health = "Healthy" })
		if r := await(t, done); r.err != nil || !r.status.Ready() {
			t.Fatalf("WaitSynced = %+v, %v", r.status, r.err)
		}
		calls := pods.callCount()
		time.Sleep(20 * time.Millisecond)
		if pods.callCount() != calls {
			t.Error("the watcher kept polling pods after the wait ended")
		}
	})
}

func TestWaitSyncedCrashClockSurvivesARunBetweenRestarts(t *testing.T) {
	t.Parallel()

	clock := clocktest.New(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
	crashing := newPod("a", crashLoop())
	between := newPod("a", core.ContainerStatus{Name: "app", Restarts: 3, Terminated: "Error", ExitCode: 1})
	pods := newFakePods(crashing)
	f := crashFixture(t, pods, func(o *Options) {
		o.DegradedGrace = time.Minute
		o.Now = clock.Now
	})
	f.srv.Set(progressingAtPin())
	done := f.start(t.Context(), blogTarget)
	pods.awaitPolls(t, 2)
	pods.set(between)
	pods.awaitPolls(t, 2)
	clock.Advance(70 * time.Second)
	pods.awaitPolls(t, 2)
	select {
	case r := <-done:
		t.Fatalf("WaitSynced = %+v, %v, want it to keep waiting while the container runs", r.status.Failure, r.err)
	default:
	}
	pods.set(crashing)
	r := await(t, done)
	if !errors.Is(r.err, core.ErrSyncCrashLooping) {
		t.Fatalf("WaitSynced error = %v, want ErrSyncCrashLooping on the clock started before the run", r.err)
	}
}

func TestWaitSyncedCrashClockRestartsWhenThePodRecovers(t *testing.T) {
	t.Parallel()

	clock := clocktest.New(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
	crashing := newPod("a", crashLoop())
	recovered := newPod("a", core.ContainerStatus{Name: "app", Ready: true, Restarts: 3})
	recovered.Ready = true
	pods := newFakePods(crashing)
	f := crashFixture(t, pods, func(o *Options) {
		o.DegradedGrace = time.Minute
		o.Now = clock.Now
	})
	f.srv.Set(progressingAtPin())
	done := f.start(t.Context(), blogTarget)
	pods.awaitPolls(t, 2)
	clock.Advance(50 * time.Second)
	pods.set(recovered)
	pods.awaitPolls(t, 2)
	pods.set(crashing)
	pods.awaitPolls(t, 2)
	clock.Advance(50 * time.Second)
	pods.awaitPolls(t, 2)
	select {
	case r := <-done:
		t.Fatalf("WaitSynced = %+v, %v, want it to keep waiting: the pod crashed for under a minute since it recovered", r.status.Failure, r.err)
	default:
	}
	clock.Advance(20 * time.Second)
	r := await(t, done)
	if !errors.Is(r.err, core.ErrSyncCrashLooping) || r.status.Failure == nil || r.status.Failure.Reason != core.SyncReasonCrashLooping {
		t.Fatalf("WaitSynced = %+v, %v, want crash_looping", r.status.Failure, r.err)
	}
}

func TestWaitSyncedPodReadErrors(t *testing.T) {
	t.Parallel()

	t.Run("a forbidden namespace is logged once and the rest still watched", func(t *testing.T) {
		t.Parallel()
		var logs lockedBuffer
		pods := newFakePods(newPod("a", crashLoop()))
		pods.err = fmt.Errorf("list pods in agents: %w", kube.ErrForbidden)
		f := crashFixture(t, pods, func(o *Options) {
			o.DegradedGrace = 50 * time.Millisecond
			o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		})
		f.srv.Set(progressingAtPin())
		r := await(t, f.start(t.Context(), blogTarget))
		if !errors.Is(r.err, core.ErrSyncCrashLooping) {
			t.Fatalf("WaitSynced error = %v, want ErrSyncCrashLooping from the readable namespace", r.err)
		}
		if calls := pods.callCount(); calls < 3 {
			t.Errorf("pods polled %d times, want polling to go on", calls)
		}
		if n := strings.Count(logs.String(), "pod diagnostics cannot list pods in some namespaces"); n != 1 {
			t.Errorf("logged the forbidden namespace %d times, want once:\n%s", n, logs.String())
		}
	})

	t.Run("other errors keep polling", func(t *testing.T) {
		t.Parallel()
		pods := newFakePods(newPod("a", crashLoop()))
		pods.err = errors.New("connection reset")
		f := crashFixture(t, pods, func(o *Options) { o.DegradedGrace = 50 * time.Millisecond })
		f.srv.Set(progressingAtPin())
		done := f.start(t.Context(), blogTarget)
		pods.awaitPolls(t, 3)
		pods.mu.Lock()
		pods.err = nil
		pods.mu.Unlock()
		r := await(t, done)
		if !errors.Is(r.err, core.ErrSyncCrashLooping) || !strings.Contains(r.err.Error(), "CrashLoopBackOff") {
			t.Fatalf("WaitSynced error = %v, want ErrSyncCrashLooping", r.err)
		}
	})
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
