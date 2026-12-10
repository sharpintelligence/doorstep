package queue_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/logging/logtest"
	"github.com/sharpintelligence/doorstep/internal/queue"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func randomSHA(t *testing.T) string {
	t.Helper()
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random SHA: %v", err)
	}
	return hex.EncodeToString(b)
}

func deployment(t *testing.T, app string) core.Deployment {
	t.Helper()
	sha := randomSHA(t)
	return core.Deployment{
		Target:      core.Target{App: app, Environment: "prod"},
		Kind:        core.KindDeploy,
		Source:      core.SourceWebhook,
		RequestedBy: "octocat",
		Commit:      core.Commit{Repository: "acme/" + app, SHA: sha},
		Image:       core.ImageRef{Repository: "ghcr.io/acme/" + app, Tag: sha},
	}
}

func TestPriorityFor(t *testing.T) {
	t.Parallel()

	tests := []struct {
		kind   core.Kind
		urgent bool
		want   core.Priority
	}{
		{core.KindDeploy, false, core.PriorityNormal},
		{core.KindDeploy, true, core.PriorityUrgent},
		{core.KindRollback, false, core.PriorityRollback},
		{core.KindRollback, true, core.PriorityRollback},
	}
	for _, tt := range tests {
		if got := queue.PriorityFor(tt.kind, tt.urgent); got != tt.want {
			t.Errorf("PriorityFor(%s, %v) = %s, want %s", tt.kind, tt.urgent, got, tt.want)
		}
	}
}

func TestNewDefaults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		lease     time.Duration
		wantLease time.Duration
	}{
		{name: "default", wantLease: queue.DefaultLease},
		{name: "negative", lease: -time.Second, wantLease: queue.DefaultLease},
		{name: "custom", lease: 90 * time.Second, wantLease: 90 * time.Second},
	}
	for _, tt := range tests {
		if got := queue.New(queue.Options{Lease: tt.lease}).Lease(); got != tt.wantLease {
			t.Errorf("%s: lease %s, want %s", tt.name, got, tt.wantLease)
		}
	}
}

func TestNewWorkerID(t *testing.T) {
	t.Parallel()

	a, err := queue.NewWorkerID()
	if err != nil {
		t.Fatalf("NewWorkerID: %v", err)
	}
	b, err := queue.NewWorkerID()
	if err != nil {
		t.Fatalf("NewWorkerID: %v", err)
	}
	pattern := regexp.MustCompile(`^\S+-[0-9a-f]{8}$`)
	if !pattern.MatchString(a) || a == b {
		t.Errorf("worker IDs %q and %q, want distinct host-suffix IDs", a, b)
	}
}

func TestQueueBatchesPerApp(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	q := queue.New(queue.Options{Store: st, MaxBatch: func(app string) int {
		if app == "web" {
			return 3
		}
		return 1
	}})
	ctx := t.Context()
	var web, api []core.DeploymentID
	for range 4 {
		r, err := q.Enqueue(ctx, deployment(t, "web"), queue.EnqueueOptions{})
		if err != nil || !r.Created {
			t.Fatalf("Enqueue(web) = %+v, %v", r, err)
		}
		web = append(web, r.Deployment.ID)
		r, err = q.Enqueue(ctx, deployment(t, "api"), queue.EnqueueOptions{})
		if err != nil || !r.Created {
			t.Fatalf("Enqueue(api) = %+v, %v", r, err)
		}
		api = append(api, r.Deployment.ID)
	}

	want := map[string]struct {
		id         core.DeploymentID
		superseded int
	}{
		"web": {id: web[2], superseded: 2},
		"api": {id: api[0], superseded: 0},
	}
	for range 2 {
		c, ok, err := q.Claim(ctx, "w1")
		if err != nil || !ok {
			t.Fatalf("Claim = %v, %v", ok, err)
		}
		w := want[c.Deployment.Target.App]
		if c.Deployment.ID != w.id || len(c.Superseded) != w.superseded || c.Attempt != 1 || c.Priority != core.PriorityNormal {
			t.Errorf("claimed %+v for %s, want deployment %d superseding %d", c, c.Deployment.Target, w.id, w.superseded)
		}
	}
	depth, err := q.Depth(ctx)
	if err != nil || depth != 4 {
		t.Errorf("Depth = %d, %v; want 4", depth, err)
	}
}

func TestQueueClaimsOneAppPerSharedApplication(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	shared := map[string][]string{"prometheus": {"grafana"}, "grafana": {"prometheus"}}
	q := queue.New(queue.Options{Store: st, Shared: func(app string) (string, []string) { return "argocd/monitoring", shared[app] }})
	ctx := t.Context()
	for _, app := range []string{"prometheus", "grafana", "web"} {
		if _, err := q.Enqueue(ctx, deployment(t, app), queue.EnqueueOptions{}); err != nil {
			t.Fatalf("Enqueue(%s): %v", app, err)
		}
	}
	var claimed []string
	for {
		c, ok, err := q.Claim(ctx, "w1")
		if err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if !ok {
			break
		}
		claimed = append(claimed, c.Deployment.Target.App)
	}
	if want := []string{"prometheus", "web"}; !slices.Equal(claimed, want) {
		t.Errorf("claimed %v, want %v", claimed, want)
	}
}

func TestQueueAppEntriesShowAWaitForAnAppSharingTheApplication(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	shared := map[string][]string{"prometheus": {"grafana"}, "grafana": {"prometheus"}}
	q := queue.New(queue.Options{Store: st, Shared: func(app string) (string, []string) { return "argocd/monitoring", shared[app] }})
	ctx := t.Context()
	for _, app := range []string{"prometheus", "grafana"} {
		if _, err := q.Enqueue(ctx, deployment(t, app), queue.EnqueueOptions{}); err != nil {
			t.Fatalf("Enqueue(%s): %v", app, err)
		}
	}
	c, ok, err := q.Claim(ctx, "w1")
	if err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	entries, err := q.AppEntries(ctx, "grafana")
	if err != nil || len(entries) != 1 {
		t.Fatalf("Entries = %v, %v; want one entry", entries, err)
	}
	want := core.QueueWait{Reason: core.WaitSharedApplication, App: "prometheus", DeploymentID: c.Deployment.ID, DeploymentNumber: c.Deployment.Number, ArgoCDApplication: "argocd/monitoring"}
	if got := entries[0].WaitingFor; got == nil || *got != want {
		t.Errorf("WaitingFor = %+v, want %+v", got, want)
	}
	all, err := q.Entries(ctx, "")
	if err != nil || len(all) != 2 || all[0].WaitingFor != nil || all[1].WaitingFor != nil {
		t.Errorf("Entries = %+v, %v; want both entries without waits", all, err)
	}
}

func TestQueueAppEntriesWithoutWaitsWhenTheLookupFails(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	var logs bytes.Buffer
	q := queue.New(queue.Options{
		Store:  st,
		Shared: func(string) (string, []string) { return "argocd/monitoring", []string{"bad\x00name"} },
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if _, err := q.Enqueue(t.Context(), deployment(t, "grafana"), queue.EnqueueOptions{}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	entries, err := q.AppEntries(t.Context(), "grafana")
	if err != nil || len(entries) != 1 || entries[0].WaitingFor != nil {
		t.Fatalf("AppEntries = %+v, %v; want one entry without a wait", entries, err)
	}
	if !strings.Contains(logs.String(), "queue shown without wait reasons") {
		t.Errorf("failed lookup not logged: %s", logs.String())
	}
}

func TestQueueDeploymentWait(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	q := queue.New(queue.Options{Store: st})
	ctx := t.Context()
	first, err := q.Enqueue(ctx, deployment(t, "web"), queue.EnqueueOptions{})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	second, err := q.Enqueue(ctx, deployment(t, "web"), queue.EnqueueOptions{})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if w := q.DeploymentWait(ctx, first.Deployment); w != nil {
		t.Errorf("DeploymentWait before the freeze = %+v, want none", *w)
	}
	expires := time.Now().Add(time.Hour).Truncate(time.Second)
	if _, _, err := st.AcquireFreeze(ctx, core.LockRequest{Owner: "alice", Reason: "release", ExpiresAt: &expires}); err != nil {
		t.Fatalf("AcquireFreeze: %v", err)
	}
	w := q.DeploymentWait(ctx, first.Deployment)
	if w == nil || w.Reason != core.WaitGlobalFreeze || w.Lock.Owner != "alice" || w.Lock.ExpiresAt == nil || !w.Lock.ExpiresAt.Equal(expires) {
		t.Fatalf("DeploymentWait = %+v, want the global freeze by alice until %s", w, expires)
	}
	if w := q.DeploymentWait(ctx, second.Deployment); w != nil {
		t.Errorf("DeploymentWait of the second deploy = %+v, want none", *w)
	}
	done := first.Deployment
	done.State = core.StateSucceeded
	if w := q.DeploymentWait(ctx, done); w != nil {
		t.Errorf("DeploymentWait of a finished deploy = %+v, want none", *w)
	}
}

func TestQueueDeploymentWaitLooksUpOnlyTheHead(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	var mu sync.Mutex
	lookups := 0
	q := queue.New(queue.Options{Store: st, Shared: func(string) (string, []string) {
		mu.Lock()
		defer mu.Unlock()
		lookups++
		return "argocd/monitoring", []string{"prometheus"}
	}})
	ctx := t.Context()
	var queued []core.Deployment
	for _, app := range []string{"grafana", "grafana", "prometheus"} {
		got, err := q.Enqueue(ctx, deployment(t, app), queue.EnqueueOptions{})
		if err != nil {
			t.Fatalf("Enqueue(%s): %v", app, err)
		}
		queued = append(queued, got.Deployment)
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return lookups
	}
	if w := q.DeploymentWait(ctx, queued[1]); w != nil || count() != 0 {
		t.Errorf("DeploymentWait of the second deploy = %+v after %d lookups, want none after none", w, count())
	}
	if w := q.DeploymentWait(ctx, queued[0]); w != nil || count() != 1 {
		t.Errorf("DeploymentWait of the head = %+v after %d lookups, want none after one", w, count())
	}
}

func TestQueueEnqueueUrgentAndExpedite(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	q := queue.New(queue.Options{Store: st})
	ctx := t.Context()
	d := deployment(t, "web")
	first, err := q.Enqueue(ctx, d, queue.EnqueueOptions{})
	if err != nil || !first.Created {
		t.Fatalf("Enqueue = %+v, %v", first, err)
	}
	again, err := q.Enqueue(ctx, d, queue.EnqueueOptions{Urgent: true})
	if err != nil || again.Created || again.Deployment.ID != first.Deployment.ID {
		t.Fatalf("urgent Enqueue of the same commit = %+v, %v", again, err)
	}
	other, err := q.Enqueue(ctx, deployment(t, "web"), queue.EnqueueOptions{})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if err := q.Expedite(ctx, other.Deployment.ID, "alice"); err != nil {
		t.Fatalf("Expedite: %v", err)
	}
	if err := q.Expedite(ctx, 999999, "alice"); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("Expedite(unknown) = %v, want ErrNotFound", err)
	}

	entries, err := q.Entries(ctx, "web")
	if err != nil || len(entries) != 2 {
		t.Fatalf("Entries = %+v, %v", entries, err)
	}
	for _, e := range entries {
		if e.Priority != core.PriorityUrgent {
			t.Errorf("entry %d priority = %s, want urgent", e.Deployment.ID, e.Priority)
		}
	}
	if entries[0].Deployment.ID != first.Deployment.ID {
		t.Errorf("first entry = %d, want %d", entries[0].Deployment.ID, first.Deployment.ID)
	}
	c, ok, err := q.Claim(ctx, "w1")
	if err != nil || !ok || c.Priority != core.PriorityUrgent {
		t.Errorf("Claim = %+v, %v, %v; want an urgent claim", c, ok, err)
	}
}

func TestQueueLeaseLifecycle(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	q := queue.New(queue.Options{Store: st, Lease: time.Minute})
	ctx := t.Context()
	r, err := q.Enqueue(ctx, deployment(t, "web"), queue.EnqueueOptions{})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	id := r.Deployment.ID
	c, ok, err := q.Claim(ctx, "w1")
	if err != nil || !ok || c.Deployment.ID != id {
		t.Fatalf("Claim = %+v, %v, %v", c, ok, err)
	}
	if expires, err := q.Heartbeat(ctx, id, "w1"); err != nil || time.Until(expires) < 30*time.Second {
		t.Errorf("Heartbeat = %v, %v", expires, err)
	}
	if err := q.Release(ctx, id, "w1", -time.Second); err != nil {
		t.Errorf("Release with a negative delay = %v, want it treated as none", err)
	}
	if _, err := q.Heartbeat(ctx, id, "w1"); !errors.Is(err, core.ErrLeaseLost) {
		t.Errorf("Heartbeat after release = %v, want ErrLeaseLost", err)
	}
	c, ok, err = q.Claim(ctx, "w2")
	if err != nil || !ok || c.Attempt != 2 {
		t.Fatalf("Claim after release = %+v, %v, %v", c, ok, err)
	}
	if err := q.Complete(ctx, id, "w1"); !errors.Is(err, core.ErrLeaseLost) {
		t.Errorf("Complete by the old owner = %v, want ErrLeaseLost", err)
	}
	if err := q.Complete(ctx, id, "w2"); err != nil {
		t.Errorf("Complete: %v", err)
	}
	if entries, err := q.Entries(ctx, "web"); err != nil || len(entries) != 0 {
		t.Errorf("Entries after complete = %+v, %v", entries, err)
	}
}

func TestRunnerEndToEnd(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	q := queue.New(queue.Options{Store: st, Lease: 2 * time.Second, MaxBatch: func(string) int { return 10 }})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	handled := make(chan queue.Claimed, 10)
	runner := queue.NewRunner(queue.RunnerOptions{
		Source:       q,
		Listen:       q.Listen,
		WorkerID:     "runner-1",
		PollInterval: time.Hour,
	})
	done := make(chan error, 1)
	go func() {
		done <- runner.Run(ctx, func(ctx context.Context, c queue.Claimed) (queue.Result, error) {
			if err := q.Complete(ctx, c.Deployment.ID, "runner-1"); err != nil {
				return queue.Result{}, err
			}
			handled <- c
			return queue.Result{}, nil
		})
	}()

	time.Sleep(200 * time.Millisecond)
	r, err := q.Enqueue(ctx, deployment(t, "web"), queue.EnqueueOptions{})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	select {
	case c := <-handled:
		if c.Deployment.ID != r.Deployment.ID {
			t.Errorf("handled %d, want %d", c.Deployment.ID, r.Deployment.ID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runner did not handle the enqueued deployment; notification wake-up missing")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}

func TestRunnerRecoversCrashedWorker(t *testing.T) {
	t.Parallel()

	st, databaseURL := storetest.OpenWithURL(t)
	pool := storetest.Pool(t, databaseURL)
	q := queue.New(queue.Options{Store: st, Lease: time.Minute})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	r, err := q.Enqueue(ctx, deployment(t, "web"), queue.EnqueueOptions{})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, ok, err := q.Claim(ctx, "crashed"); err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	if _, ok, err := q.Claim(ctx, "survivor"); err != nil || ok {
		t.Fatalf("Claim before the lease expired = %v, %v, want no claim", ok, err)
	}
	if _, err := pool.Exec(ctx, "UPDATE queue_entries SET lease_expires_at = now() - interval '1 second' WHERE deployment_id = $1", r.Deployment.ID); err != nil {
		t.Fatalf("expire the lease: %v", err)
	}

	handled := make(chan queue.Claimed, 1)
	runner := queue.NewRunner(queue.RunnerOptions{
		Source:       q,
		WorkerID:     "survivor",
		PollInterval: time.Hour,
	})
	done := make(chan error, 1)
	go func() {
		done <- runner.Run(ctx, func(ctx context.Context, c queue.Claimed) (queue.Result, error) {
			if err := q.Complete(ctx, c.Deployment.ID, "survivor"); err != nil {
				return queue.Result{}, err
			}
			handled <- c
			return queue.Result{}, nil
		})
	}()
	var got queue.Claimed
	select {
	case got = <-handled:
	case err := <-done:
		t.Fatalf("Run returned before the survivor took over the expired lease: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("survivor never took over the expired lease")
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
	if got.Deployment.ID != r.Deployment.ID || got.Attempt != 2 || got.PreviousHolder != "crashed" || got.LeaseHolder != "survivor" {
		t.Errorf("survivor handled %d at attempt %d from %q under %q, want %d at attempt 2 from crashed under survivor", got.Deployment.ID, got.Attempt, got.PreviousHolder, got.LeaseHolder, r.Deployment.ID)
	}
	notes := notesOf(t, st, r.Deployment.ID)
	if len(notes) != 1 || !strings.HasPrefix(notes[0].Message, "survivor took over in queued from crashed, whose lease expired at ") {
		t.Fatalf("notes = %+v, want the takeover after the expired lease", notes)
	}
	for _, want := range []string{`"step": "takeover"`, `"holder": "survivor"`, `"previous_holder": "crashed"`, `"state": "queued"`, `"lease_expired_at": "`} {
		if !strings.Contains(string(notes[0].Data), want) {
			t.Errorf("takeover data = %s, want %s", notes[0].Data, want)
		}
	}
}

func notesOf(t *testing.T, st *store.Store, id core.DeploymentID) []core.Event {
	t.Helper()
	history, err := st.GetDeploymentHistory(context.WithoutCancel(t.Context()), id)
	if err != nil {
		t.Fatalf("GetDeploymentHistory: %v", err)
	}
	var notes []core.Event
	for _, e := range history.Events {
		if e.Type == core.EventNote {
			notes = append(notes, e)
		}
	}
	return notes
}

func TestQueueRecordsInterruptedAttempts(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	logger, logs := logtest.New()
	q := queue.New(queue.Options{Store: st, Lease: time.Minute, Logger: logger})
	ctx := t.Context()
	r, err := q.Enqueue(ctx, deployment(t, "web"), queue.EnqueueOptions{})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	id := r.Deployment.ID
	if _, ok, err := q.Claim(ctx, "pod-a"); err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	q.Interrupted(ctx, id, "pod-a", errors.New("evaluate after gates: github unreachable"), 20*time.Second)
	q.Interrupted(ctx, id, "pod-b", errors.New("not the holder"), time.Second)

	notes := notesOf(t, st, id)
	if len(notes) != 1 || notes[0].Message != "pod-a stopped this attempt and tries again in 20s: evaluate after gates: github unreachable" || notes[0].Actor != "doorstep" {
		t.Fatalf("notes = %+v, want one interruption by pod-a", notes)
	}
	for _, want := range []string{`"step": "interrupted"`, `"holder": "pod-a"`, `"error": "evaluate after gates: github unreachable"`, `"retry_in_ms": 20000`} {
		if !strings.Contains(string(notes[0].Data), want) {
			t.Errorf("interruption data = %s, want %s", notes[0].Data, want)
		}
	}
	if warned := logs.Find("record deployment note"); len(warned) != 1 || warned[0].Level != slog.LevelWarn {
		t.Errorf("record deployment note logs = %+v, want one warning for the worker without the lease", warned)
	}
	q.Interrupted(ctx, id, "pod-a", errors.New(strings.Repeat("x", 2*core.MaxNoteText)), time.Second)
	notes = notesOf(t, st, id)
	if len(notes) != 2 || len([]rune(notes[1].Message)) != core.MaxNoteText {
		t.Fatalf("notes = %+v, want the long error cut to %d characters", notes, core.MaxNoteText)
	}
	if want := `"error": "` + strings.Repeat("x", core.MaxNoteText-1) + `…"`; !strings.Contains(string(notes[1].Data), want) {
		t.Errorf("interruption data = %s, want the error cut to %d characters", notes[1].Data, core.MaxNoteText)
	}
}

func TestQueueLogsClaimsAndHandovers(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	logger, logs := logtest.New()
	q := queue.New(queue.Options{Store: st, Lease: time.Minute, Logger: logger})
	ctx := t.Context()
	r, err := q.Enqueue(ctx, deployment(t, "web"), queue.EnqueueOptions{})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	id := r.Deployment.ID
	claimAndRelease := func(worker string) {
		t.Helper()
		if _, ok, err := q.Claim(ctx, worker); err != nil || !ok {
			t.Fatalf("Claim(%s) = %v, %v", worker, ok, err)
		}
		if err := q.Release(ctx, id, worker, 0); err != nil {
			t.Fatalf("Release(%s): %v", worker, err)
		}
	}
	claimAndRelease("old-pod")
	claimAndRelease("old-pod")
	if _, err := st.TransitionDeployment(ctx, store.Transition{ID: id, From: core.StateQueued, To: core.StateResolving, Actor: "test"}); err != nil {
		t.Fatalf("TransitionDeployment: %v", err)
	}
	claimAndRelease("new-pod")
	claimAndRelease("new-pod")
	claimAndRelease("old-pod")
	claimAndRelease("new-pod")

	claimed := logs.Find("deployment claimed")
	if len(claimed) != 1 || claimed[0].Attrs["holder"] != "old-pod" || claimed[0].Attrs["app"] != "web" || claimed[0].Attrs["state"] != "queued" {
		t.Errorf("deployment claimed records = %+v, want one by old-pod", claimed)
	}
	var resumed, switches []logtest.Record
	for _, r := range logs.Find("deployment resumed") {
		if r.Level == slog.LevelInfo {
			resumed = append(resumed, r)
		} else {
			switches = append(switches, r)
		}
	}
	if len(resumed) != 1 {
		t.Fatalf("deployment resumed records at INFO = %+v, want one", resumed)
	}
	if len(switches) != 2 || switches[0].Level != slog.LevelDebug || switches[0].Attrs["holder"] != "old-pod" || switches[1].Attrs["holder"] != "new-pod" {
		t.Errorf("later switches between replicas = %+v, want two at DEBUG", switches)
	}
	want := map[string]string{
		"deployment_id":   strconv.FormatInt(int64(id), 10),
		"app":             "web",
		"state":           "resolving",
		"holder":          "new-pod",
		"previous_holder": "old-pod",
		"attempt":         "3",
	}
	for k, v := range want {
		if got := resumed[0].Attrs[k]; got != v {
			t.Errorf("deployment resumed %s = %q, want %q", k, got, v)
		}
	}
	notes := notesOf(t, st, id)
	if len(notes) != 1 || notes[0].Message != "new-pod took over in resolving from old-pod, which released it" {
		t.Errorf("notes = %+v, want one takeover by new-pod", notes)
	}
}

var _ queue.Source = (*queue.Queue)(nil)
