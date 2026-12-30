package argocd

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/kube"
)

const (
	DefaultResyncInterval = 30 * time.Second
	PodPollInterval       = 15 * time.Second

	watchGrace     = 5 * time.Second
	initialBackoff = time.Second
	maxBackoff     = 30 * time.Second
	apiGroupPath   = "/apis/argoproj.io/v1alpha1/namespaces"
)

type Application struct {
	Namespace    string
	Name         string
	Repository   string
	DeployBranch string
	PinFiles     []string
	SyncTimeout  time.Duration
}

func (a Application) String() string {
	return a.Namespace + "/" + a.Name
}

type Ancestry interface {
	Contains(ctx context.Context, repository, ancestor, descendant string) (bool, error)
	Unchanged(ctx context.Context, repository, base, head string, files []string) (bool, error)
}

type API interface {
	Get(ctx context.Context, path string, query url.Values, out any) error
	Stream(ctx context.Context, path string, query url.Values) (io.ReadCloser, error)
}

type VersionPods interface {
	Pods(ctx context.Context, workloads []core.Workload) ([]core.PodStatus, error)
}

type Options struct {
	Client         API
	Applications   map[core.Target]Application
	Ancestry       Ancestry
	Pods           func([]core.Digest) VersionPods
	ResyncInterval time.Duration
	DegradedGrace  time.Duration
	Wait           func(ctx context.Context, d time.Duration) error
	Now            func() time.Time
	Logger         *slog.Logger
}

type Watcher struct {
	client   API
	apps     map[core.Target]Application
	ancestry Ancestry
	pods     func([]core.Digest) VersionPods
	resync   time.Duration
	grace    time.Duration
	wait     func(ctx context.Context, d time.Duration) error
	now      func() time.Time
	logger   *slog.Logger
}

func New(opts Options) (*Watcher, error) {
	if opts.Client == nil {
		return nil, errors.New("argocd: a kubernetes client is required")
	}
	if opts.ResyncInterval < 0 {
		return nil, fmt.Errorf("argocd: resync interval must not be negative, got %s", opts.ResyncInterval)
	}
	if opts.DegradedGrace < 0 {
		return nil, fmt.Errorf("argocd: degraded grace must not be negative, got %s", opts.DegradedGrace)
	}
	apps := make(map[core.Target]Application, len(opts.Applications))
	for target, app := range opts.Applications {
		if err := target.Validate(); err != nil {
			return nil, fmt.Errorf("argocd: %w", err)
		}
		switch {
		case app.Namespace == "" || app.Name == "":
			return nil, fmt.Errorf("argocd: application for %s needs a namespace and a name", target)
		case app.SyncTimeout < 0:
			return nil, fmt.Errorf("argocd: sync timeout for %s must be positive, got %s", target, app.SyncTimeout)
		case app.SyncTimeout == 0:
			app.SyncTimeout = core.DefaultSyncTimeout
		}
		apps[target] = app
	}
	w := &Watcher{
		client:   opts.Client,
		apps:     apps,
		ancestry: opts.Ancestry,
		pods:     opts.Pods,
		resync:   opts.ResyncInterval,
		grace:    opts.DegradedGrace,
		wait:     opts.Wait,
		now:      opts.Now,
		logger:   opts.Logger,
	}
	if w.resync == 0 {
		w.resync = DefaultResyncInterval
	}
	if w.grace == 0 {
		w.grace = core.DefaultDegradedGrace
	}
	if w.wait == nil {
		w.wait = sleep
	}
	if w.now == nil {
		w.now = time.Now
	}
	if w.logger == nil {
		w.logger = slog.New(slog.DiscardHandler)
	}
	return w, nil
}

func (w *Watcher) Application(t core.Target) (Application, bool) {
	app, ok := w.apps[t]
	return app, ok
}

func (w *Watcher) Health(ctx context.Context, t core.Target) (core.Health, error) {
	status, err := w.read(ctx, t, "")
	return status.Health, err
}

func (w *Watcher) Status(ctx context.Context, t core.Target) (core.SyncStatus, error) {
	return w.read(ctx, t, "")
}

func (w *Watcher) Inspect(ctx context.Context, namespace, name string) (core.SyncStatus, error) {
	app := Application{Namespace: namespace, Name: name}
	if namespace == "" || name == "" {
		return core.SyncStatus{}, fmt.Errorf("argocd: %w: an application needs a namespace and a name", core.ErrSyncTargetNotFound)
	}
	var obj application
	if err := w.client.Get(ctx, applicationPath(app), nil, &obj); err != nil {
		return apiFailure(app, err)
	}
	return inspect(obj, currentOperation(obj), w.now()), nil
}

func (w *Watcher) InspectDeployed(ctx context.Context, t core.Target, pin string) (core.SyncStatus, error) {
	if err := core.ValidateCommitSHA(pin); err != nil {
		return core.SyncStatus{}, fmt.Errorf("argocd: %w", err)
	}
	app, ok := w.apps[t]
	if !ok {
		return core.SyncStatus{}, unknownTarget(t)
	}
	var obj application
	if err := w.client.Get(ctx, applicationPath(app), nil, &obj); err != nil {
		return apiFailure(app, err)
	}
	op := currentOperation(obj)
	if op != nil {
		return inspect(obj, op, w.now()), nil
	}
	proof := newContainment(w, app, pin)
	op = earlierOperation(obj, app, pin, proof.carries(ctx))
	status := inspect(obj, op, w.now())
	switch {
	case op != nil || proof.unproven == nil || status.Failure != nil:
		return status, nil
	case networkFailure(proof.unproven):
		status.Failure = &core.SyncFailure{
			Reason:  core.SyncReasonRepoUnreachable,
			Class:   core.SyncReasonRepoUnreachable.Class(true),
			Message: cut("doorstep cannot reach GitHub to check whether the last sync deployed " + pin + ": " + proof.unproven.Error()),
		}
		return status, nil
	default:
		return core.SyncStatus{}, fmt.Errorf("argocd: check whether the last sync of %s deployed %s: %w", app, pin, proof.unproven)
	}
}

func (w *Watcher) Workloads(ctx context.Context, t core.Target) ([]core.Workload, error) {
	app, ok := w.apps[t]
	if !ok {
		return nil, unknownTarget(t)
	}
	var obj application
	if err := w.client.Get(ctx, applicationPath(app), nil, &obj); err != nil {
		_, err = apiFailure(app, err)
		return nil, err
	}
	return workloads(obj), nil
}

func (w *Watcher) Check(ctx context.Context, t core.Target, revision string) (core.SyncStatus, error) {
	if err := core.ValidateCommitSHA(revision); err != nil {
		return core.SyncStatus{}, fmt.Errorf("argocd: %w", err)
	}
	return w.read(ctx, t, revision)
}

func (w *Watcher) read(ctx context.Context, t core.Target, pin string) (core.SyncStatus, error) {
	app, ok := w.apps[t]
	if !ok {
		return core.SyncStatus{}, unknownTarget(t)
	}
	var obj application
	if err := w.client.Get(ctx, applicationPath(app), nil, &obj); err != nil {
		return apiFailure(app, err)
	}
	contains := newContainment(w, app, pin)
	return contains.explain(assessFor(obj, app, pin, contains.check(ctx), contains.carries(ctx), w.now())), nil
}

func (w *Watcher) WaitSynced(ctx context.Context, t core.Target, revision string, digests []core.Digest, observe func(core.SyncStatus)) (core.SyncStatus, error) {
	if err := core.ValidateCommitSHA(revision); err != nil {
		return core.SyncStatus{}, fmt.Errorf("argocd: %w", err)
	}
	app, ok := w.apps[t]
	if !ok {
		return core.SyncStatus{}, unknownTarget(t)
	}
	waitCtx, cancel := context.WithTimeoutCause(ctx, app.SyncTimeout, core.ErrSyncTimeout)
	defer cancel()
	run := &waitRun{watcher: w, app: app, target: t, pin: revision, contains: newContainment(w, app, revision), observer: observe}
	loopCtx, stop := context.WithCancelCause(waitCtx)
	var polling sync.WaitGroup
	if w.pods != nil && len(digests) > 0 {
		pods := w.pods(digests)
		polling.Go(func() { run.pollPods(loopCtx, pods, stop) })
	}
	status, err := run.loop(loopCtx)
	stop(context.Canceled)
	polling.Wait()
	switch {
	case err == nil:
		return status, nil
	case ctx.Err() != nil:
		return run.last, ctx.Err()
	case errors.Is(err, context.Canceled) && errors.Is(context.Cause(loopCtx), core.ErrSyncCrashLooping):
		return run.crashed(ctx)
	case errors.Is(context.Cause(waitCtx), core.ErrSyncTimeout):
		return run.timedOut(waitCtx)
	default:
		return status, err
	}
}

type waitRun struct {
	watcher  *Watcher
	app      Application
	target   core.Target
	pin      string
	contains *containment
	observer func(core.SyncStatus)

	last     core.SyncStatus
	observed bool
	lastErr  error
	reads    int
	watches  int
	revision string
	reached  bool
	degraded time.Time

	mu        sync.Mutex
	workloads []core.Workload
	atPin     bool
	crash     string
}

func (r *waitRun) loop(ctx context.Context) (core.SyncStatus, error) {
	for {
		var obj application
		if err := r.watcher.client.Get(ctx, applicationPath(r.app), nil, &obj); err != nil {
			if ctx.Err() != nil {
				return r.last, ctx.Err()
			}
			if kube.IsNotFound(err) || kube.IsForbidden(err) {
				return apiFailure(r.app, err)
			}
			r.lastErr = err
			r.watcher.logger.WarnContext(ctx, "argocd application read failed", r.attrs(slog.String("error", err.Error()))...)
			r.reads++
			if err := r.watcher.wait(ctx, backoff(r.reads)); err != nil {
				return r.last, err
			}
			continue
		}
		r.reads = 0
		if status, done, err := r.observe(ctx, obj); done {
			return status, err
		}
		status, done, err := r.watch(ctx, obj.Metadata.ResourceVersion)
		if done {
			return status, err
		}
	}
}

func (r *waitRun) observe(ctx context.Context, obj application) (core.SyncStatus, bool, error) {
	now := r.watcher.now()
	status := r.contains.explain(assessFor(obj, r.app, r.pin, r.contains.check(ctx), r.contains.carries(ctx), now))
	r.last, r.observed = status, true
	r.mu.Lock()
	r.workloads, r.atPin = workloads(obj), status.Reached
	r.mu.Unlock()
	r.logTransitions(ctx, status)
	if r.observer != nil {
		r.observer(status)
	}
	switch {
	case status.Ready():
		r.watcher.logger.InfoContext(ctx, "argocd application synced and healthy", r.attrs(slog.String("argocd_revision", status.Revision))...)
		return status, true, nil
	case status.Failure != nil && status.Failure.Reason == core.SyncReasonFailed:
		r.watcher.logger.WarnContext(ctx, "argocd sync operation failed", r.attrs(slog.String("argocd_revision", status.Revision), slog.String("message", status.Failure.Message))...)
		return status, true, fmt.Errorf("argocd: %w for %s at %s: %s", core.ErrSyncFailed, r.app, status.Revision, status.Failure.Message)
	case !degradedAtPin(status):
		return status, false, nil
	}
	if r.degraded.IsZero() || r.degraded.After(now) {
		r.degraded = now
	}
	if now.Sub(r.degraded) < r.watcher.grace {
		return status, false, nil
	}
	failure := *status.Failure
	failure.Reason = core.SyncReasonStayedDegraded
	failure.Class = core.SyncReasonStayedDegraded.Class(true)
	status.Failure = &failure
	r.last = status
	r.watcher.logger.WarnContext(ctx, "argocd application stayed degraded", r.attrs(slog.String("argocd_revision", status.Revision), slog.String("message", failure.Message))...)
	return status, true, fmt.Errorf("argocd: %w for %s at %s: %s", core.ErrSyncDegraded, r.watcher.grace, status.Revision, failure.Message)
}

func degradedAtPin(status core.SyncStatus) bool {
	return status.Failure != nil && status.Failure.Reason == core.SyncReasonDegraded
}

func (r *waitRun) streamTimeout() time.Duration {
	timeout := r.watcher.resync + watchGrace
	if !degradedAtPin(r.last) {
		return timeout
	}
	return min(timeout, max(r.degraded.Add(r.watcher.grace).Sub(r.watcher.now()), time.Millisecond))
}

func (r *waitRun) watch(ctx context.Context, resourceVersion string) (core.SyncStatus, bool, error) {
	streamCtx, cancel := context.WithTimeout(ctx, r.streamTimeout())
	defer cancel()
	query := url.Values{
		"watch":               {"1"},
		"fieldSelector":       {"metadata.name=" + r.app.Name},
		"resourceVersion":     {resourceVersion},
		"timeoutSeconds":      {strconv.Itoa(max(1, int(r.watcher.resync.Round(time.Second)/time.Second)))},
		"allowWatchBookmarks": {"true"},
	}
	started := r.watcher.now()
	stream, err := r.watcher.client.Stream(streamCtx, collectionPath(r.app), query)
	if err != nil {
		if ctx.Err() != nil {
			return r.last, true, ctx.Err()
		}
		if streamCtx.Err() != nil {
			r.watches = 0
			return r.last, false, nil
		}
		r.watcher.logger.DebugContext(ctx, "argocd watch failed; polling", r.attrs(slog.String("error", err.Error()))...)
		if kube.IsForbidden(err) {
			return r.retryAfter(ctx, r.watcher.resync)
		}
		return r.watchFailed(ctx)
	}
	defer func() { _ = stream.Close() }()
	decoder := json.NewDecoder(stream)
	for {
		var event watchEvent
		if err := decoder.Decode(&event); err != nil {
			if ctx.Err() != nil {
				return r.last, true, ctx.Err()
			}
			if streamCtx.Err() != nil || (errors.Is(err, io.EOF) && r.watcher.now().Sub(started) >= r.watcher.resync/2) {
				r.watches = 0
				return r.last, false, nil
			}
			return r.watchFailed(ctx)
		}
		switch event.Type {
		case "ADDED", "MODIFIED":
			r.watches = 0
			var obj application
			if err := json.Unmarshal(event.Object, &obj); err != nil || obj.Metadata.Name != r.app.Name {
				continue
			}
			if status, done, err := r.observe(ctx, obj); done {
				return status, true, err
			}
		case "DELETED":
			return r.last, false, nil
		case "ERROR":
			status := kube.ParseStatus(0, event.Object)
			r.watcher.logger.DebugContext(ctx, "argocd watch expired; reading again", r.attrs(slog.String("error", status.Error()))...)
			if kube.IsGone(status) && r.watches == 0 {
				r.watches++
				return r.last, false, nil
			}
			return r.watchFailed(ctx)
		}
	}
}

func (r *waitRun) retryAfter(ctx context.Context, d time.Duration) (core.SyncStatus, bool, error) {
	if err := r.watcher.wait(ctx, d); err != nil {
		return r.last, true, err
	}
	return r.last, false, nil
}

func (r *waitRun) watchFailed(ctx context.Context) (core.SyncStatus, bool, error) {
	r.watches++
	return r.retryAfter(ctx, min(backoff(r.watches), r.watcher.resync))
}

func (r *waitRun) timedOut(ctx context.Context) (core.SyncStatus, error) {
	status := r.last
	timeout := r.app.SyncTimeout
	if !r.observed {
		detail := "no response from the Kubernetes API"
		if r.lastErr != nil {
			detail = r.lastErr.Error()
		}
		status.Failure = &core.SyncFailure{
			Reason:  core.SyncReasonUnavailable,
			Class:   core.SyncReasonUnavailable.Class(true),
			Message: cut("could not read application " + r.app.String() + ": " + detail),
		}
		r.watcher.logger.WarnContext(ctx, "argocd sync timed out", r.attrs(slog.String("reason", string(status.Failure.Reason)))...)
		return status, fmt.Errorf("argocd: %w after %s: %w: %s", core.ErrSyncTimeout, timeout, core.ErrSyncUnavailable, status.Failure.Message)
	}
	if status.Failure == nil {
		status.Failure = &core.SyncFailure{Reason: core.SyncReasonProgressing, Class: core.FailureUnknown, Message: "application did not settle"}
	}
	r.watcher.logger.WarnContext(ctx, "argocd sync timed out", r.attrs(
		slog.String("reason", string(status.Failure.Reason)),
		slog.String("argocd_revision", status.Revision),
		slog.String("message", status.Failure.Message),
	)...)
	return status, fmt.Errorf("argocd: %w after %s: %s", core.ErrSyncTimeout, timeout, status.Failure.Message)
}

func (r *waitRun) pollPods(ctx context.Context, pods VersionPods, stop context.CancelCauseFunc) {
	crashes := &crashTracker{grace: r.watcher.grace, since: make(map[string]time.Time)}
	warned := false
	for r.watcher.wait(ctx, PodPollInterval) == nil {
		r.mu.Lock()
		workloads, atPin := r.workloads, r.atPin
		r.mu.Unlock()
		if !atPin || len(workloads) == 0 {
			continue
		}
		found, err := pods.Pods(ctx, workloads)
		switch {
		case ctx.Err() != nil:
			return
		case kube.IsForbidden(err):
			if !warned {
				warned = true
				r.watcher.logger.WarnContext(ctx, "pod diagnostics cannot list pods in some namespaces; their pods are not watched for crash loops", r.attrs(slog.String("error", err.Error()))...)
			}
		case err != nil:
			r.watcher.logger.DebugContext(ctx, "listing the new version's pods failed", r.attrs(slog.String("error", err.Error()))...)
			continue
		}
		if crash := crashes.observe(found, r.watcher.now()); crash != "" {
			r.mu.Lock()
			r.crash = crash
			r.mu.Unlock()
			stop(core.ErrSyncCrashLooping)
			return
		}
	}
}

type crashTracker struct {
	grace    time.Duration
	since    map[string]time.Time
	restarts map[string]int
}

func (c *crashTracker) observe(found []core.PodStatus, now time.Time) string {
	unhealthy := make(map[string]bool, len(found))
	restarts := make(map[string]int)
	var crash string
	for _, p := range found {
		key := p.Namespace + "/" + p.Name
		for _, container := range p.Containers {
			restarts[key+"/"+container.Name] = container.Restarts
		}
		if p.Healthy() {
			continue
		}
		unhealthy[key] = true
		container, crashing := c.crashing(key, p)
		if !crashing {
			continue
		}
		since, ok := c.since[key]
		if !ok || since.After(now) {
			c.since[key] = now
			continue
		}
		if crash == "" && now.Sub(since) >= c.grace {
			crash = crashMessage(p, container, c.grace)
		}
	}
	for key := range c.since {
		if !unhealthy[key] {
			delete(c.since, key)
		}
	}
	c.restarts = restarts
	return crash
}

func (c *crashTracker) crashing(key string, p core.PodStatus) (core.ContainerStatus, bool) {
	if p.Terminating {
		return core.ContainerStatus{}, false
	}
	for _, container := range p.Containers {
		if container.Ready {
			continue
		}
		if container.Waiting == "CrashLoopBackOff" {
			return container, true
		}
		before, seen := c.restarts[key+"/"+container.Name]
		if container.Terminated == "OOMKilled" && seen && container.Restarts > before {
			return container, true
		}
	}
	return core.ContainerStatus{}, false
}

func crashMessage(p core.PodStatus, c core.ContainerStatus, grace time.Duration) string {
	state := "in " + c.Waiting
	if c.Terminated == "OOMKilled" {
		state = "restarting after OOMKilled"
	}
	text := fmt.Sprintf("pod %s/%s of the new version", p.Namespace, p.Name)
	if p.Node != "" {
		text += " on node " + p.Node
	}
	text += fmt.Sprintf(" has been %s for %s: container %s", state, grace, c.Name)
	if c.ExitCode != 0 {
		text += fmt.Sprintf(" exited with code %d", c.ExitCode)
	}
	if c.Message != "" {
		text += ": " + c.Message
	}
	return cut(text)
}

func (r *waitRun) crashed(ctx context.Context) (core.SyncStatus, error) {
	status := r.last
	status.Failure = &core.SyncFailure{
		Reason:  core.SyncReasonCrashLooping,
		Class:   core.SyncReasonCrashLooping.Class(true),
		Message: r.crash,
	}
	r.watcher.logger.WarnContext(ctx, "the new version's pods kept crashing", r.attrs(slog.String("argocd_revision", status.Revision), slog.String("message", r.crash))...)
	return status, fmt.Errorf("argocd: %w at %s: %s", core.ErrSyncCrashLooping, status.Revision, r.crash)
}

func (r *waitRun) logTransitions(ctx context.Context, status core.SyncStatus) {
	if status.Revision != r.revision {
		r.revision = status.Revision
		r.watcher.logger.DebugContext(ctx, "argocd revision observed", r.attrs(slog.String("argocd_revision", status.Revision))...)
	}
	if status.Reached && !r.reached {
		r.reached = true
		r.watcher.logger.InfoContext(ctx, "argocd application reached revision", r.attrs(slog.String("argocd_revision", status.Revision))...)
	}
}

func (r *waitRun) attrs(extra ...any) []any {
	return append([]any{
		slog.String("app", r.target.App),
		slog.String("environment", r.target.Environment),
		slog.String("namespace", r.app.Namespace),
		slog.String("application", r.app.Name),
		slog.String("revision", r.pin),
	}, extra...)
}

type containment struct {
	watcher     *Watcher
	app         Application
	pin         string
	known       map[string]bool
	carried     map[[2]string]bool
	unreachable error
	unproven    error
}

func newContainment(w *Watcher, app Application, pin string) *containment {
	return &containment{watcher: w, app: app, pin: pin, known: make(map[string]bool), carried: make(map[[2]string]bool)}
}

func (c *containment) check(ctx context.Context) func(string) bool {
	if c.watcher.ancestry == nil || c.app.Repository == "" || c.app.DeployBranch != "" {
		return nil
	}
	c.unreachable = nil
	return func(revision string) bool {
		if contained, ok := c.known[revision]; ok {
			return contained
		}
		contained, err := c.watcher.ancestry.Contains(ctx, c.app.Repository, c.pin, revision)
		if networkFailure(err) {
			c.unreachable = err
		}
		if err != nil {
			if ctx.Err() == nil {
				c.watcher.logger.WarnContext(ctx, "argocd revision ancestry check failed",
					slog.String("namespace", c.app.Namespace),
					slog.String("application", c.app.Name),
					slog.String("revision", c.pin),
					slog.String("argocd_revision", revision),
					slog.String("error", err.Error()),
				)
			}
			return false
		}
		c.known[revision] = contained
		return contained
	}
}

func (c *containment) carries(ctx context.Context) func(base, head string) bool {
	if c.watcher.ancestry == nil || c.app.Repository == "" || len(c.app.PinFiles) == 0 {
		return nil
	}
	c.unproven = nil
	return func(base, head string) bool {
		key := [2]string{base, head}
		if carried, ok := c.carried[key]; ok {
			return carried
		}
		carried, err := c.watcher.ancestry.Unchanged(ctx, c.app.Repository, base, head, c.app.PinFiles)
		if err != nil {
			c.unproven = err
			if ctx.Err() == nil {
				c.watcher.logger.WarnContext(ctx, "argocd sync operation could not be tied to the pin",
					slog.String("namespace", c.app.Namespace),
					slog.String("application", c.app.Name),
					slog.String("revision", c.pin),
					slog.String("base", base),
					slog.String("head", head),
					slog.String("error", err.Error()),
				)
			}
			return false
		}
		c.carried[key] = carried
		return carried
	}
}

func networkFailure(err error) bool {
	if _, network := errors.AsType[net.Error](err); !network || errors.Is(err, context.Canceled) {
		return false
	}
	_, unknownAuthority := errors.AsType[x509.UnknownAuthorityError](err)
	_, invalid := errors.AsType[x509.CertificateInvalidError](err)
	_, hostname := errors.AsType[x509.HostnameError](err)
	_, verification := errors.AsType[*tls.CertificateVerificationError](err)
	dns, lookup := errors.AsType[*net.DNSError](err)
	notFound := lookup && dns.IsNotFound
	return !unknownAuthority && !invalid && !hostname && !verification && !notFound
}

func (c *containment) explain(status core.SyncStatus) core.SyncStatus {
	if c.unreachable == nil || status.Failure == nil || status.Failure.Reason != core.SyncReasonNotObserved {
		return status
	}
	failure := *status.Failure
	failure.Reason, failure.Class = core.SyncReasonRepoUnreachable, core.SyncReasonRepoUnreachable.Class(true)
	failure.Message = cut("doorstep cannot reach GitHub to check whether revision " + status.Revision + " contains " + c.pin + ": " + c.unreachable.Error())
	status.Failure = &failure
	return status
}

func apiFailure(app Application, err error) (core.SyncStatus, error) {
	var reason core.SyncFailureReason
	switch {
	case kube.IsNotFound(err):
		reason, err = core.SyncReasonNotFound, fmt.Errorf("%w: %w", core.ErrSyncTargetNotFound, err)
	case kube.IsForbidden(err):
		reason, err = core.SyncReasonForbidden, fmt.Errorf("%w: %w", core.ErrSyncForbidden, err)
	default:
		return core.SyncStatus{}, fmt.Errorf("argocd: read application %s: %w", app, err)
	}
	status := core.SyncStatus{Failure: &core.SyncFailure{
		Reason:  reason,
		Class:   reason.Class(true),
		Message: cut("application " + app.String() + ": " + err.Error()),
	}}
	return status, fmt.Errorf("argocd: application %s: %w", app, err)
}

func unknownTarget(t core.Target) error {
	return fmt.Errorf("argocd: %w: no Argo CD application is configured for %s", core.ErrSyncTargetNotFound, t)
}

func applicationPath(app Application) string {
	return collectionPath(app) + "/" + url.PathEscape(app.Name)
}

func collectionPath(app Application) string {
	return apiGroupPath + "/" + url.PathEscape(app.Namespace) + "/applications"
}

func backoff(attempt int) time.Duration {
	d := maxBackoff
	if shift := attempt - 1; shift < 16 {
		d = min(initialBackoff<<max(shift, 0), maxBackoff)
	}
	jitter, err := rand.Int(rand.Reader, big.NewInt(int64(d/2)+1))
	if err != nil {
		return d
	}
	return d/2 + time.Duration(jitter.Int64())
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
