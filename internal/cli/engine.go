package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deployable"
	"github.com/sharpintelligence/doorstep/internal/engine"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
	"github.com/sharpintelligence/doorstep/internal/intake"
	"github.com/sharpintelligence/doorstep/internal/locks"
	"github.com/sharpintelligence/doorstep/internal/metrics"
	"github.com/sharpintelligence/doorstep/internal/notify"
	"github.com/sharpintelligence/doorstep/internal/promote"
	"github.com/sharpintelligence/doorstep/internal/queue"
	"github.com/sharpintelligence/doorstep/internal/registry"
	"github.com/sharpintelligence/doorstep/internal/rollback"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const announceTimeout = 15 * time.Second

type engineInput struct {
	config     config.Config
	catalog    config.Catalog
	apps       catalogApps
	store      *store.Store
	queue      *queue.Queue
	githubApp  *github.App
	writer     *gitops.Writer
	watcher    *argocd.Watcher
	locks      *locks.Service
	blocks     engine.BlockList
	rollbacks  automaticRollbacker
	promotions *promote.Service
	notifier   notify.Notifier
	recorder   *metrics.Recorder
	logger     *slog.Logger
	lookupEnv  LookupEnv
}

type engineWiring struct {
	engine *engine.Engine
	runs   []func(context.Context) error
	drains []func(context.Context) error
}

func newEngine(in engineInput) (engineWiring, error) {
	statusMirror, err := newGateStatusMirror(in.catalog, in.config, in.githubApp, in.store, in.logger, in.recorder)
	if err != nil {
		return engineWiring{}, err
	}
	evaluator, err := newGateEvaluator(gateDeps{
		statusMirror: statusMirror,
		store:        in.store,
		githubApp:    in.githubApp,
		locks:        in.locks,
		watcher:      in.watcher,
		catalog:      in.catalog,
		config:       in.config,
		recorder:     in.recorder,
		logger:       in.logger,
		lookupEnv:    in.lookupEnv,
	})
	if err != nil {
		return engineWiring{}, err
	}
	resolverOpts := registry.Options{UserAgent: userAgent()}
	if path := in.config.Registry.CredentialsFile; path != "" {
		resolverOpts.Credentials = registry.FileCredentials{Path: path}
	}
	api, err := github.ParseBaseURL(in.config.GitHub.APIURL)
	if err != nil {
		return engineWiring{}, err
	}
	githubHost := github.WebBaseURL(api).Hostname()
	targets := make(map[core.Target]gitops.Target, len(in.apps))
	for _, a := range in.apps {
		in.recorder.PrimeApp(a.app.Name)
		if a.app.Promoted() {
			continue
		}
		target := a.gitops(githubHost)
		if err := target.Validate(); err != nil {
			return engineWiring{}, fmt.Errorf("app %s: gitops target: %w", a.app.Name, err)
		}
		targets[a.target()] = target
	}
	policy, err := newRetryPolicy(in)
	if err != nil {
		return engineWiring{}, err
	}
	sync, err := newSyncWatchers(in.catalog, in.watcher, intake.GitHub{Clients: in.githubApp}, in.logger)
	if err != nil {
		return engineWiring{}, err
	}
	resolver := digestResolver{resolver: registry.New(resolverOpts), logger: in.logger}
	promotions := enginePromoter(in.writer, in.promotions, resolver, in.logger)
	pins := pinWriter{writer: in.writer, targets: targets}
	e, err := engine.New(engine.Options{
		Store:     engineStore{store: in.store},
		Resolver:  resolver,
		Images:    imageSets{apps: in.apps, resolver: resolver, versions: in.store, blocks: in.blocks, pins: pins, sources: in.writer, logger: in.logger},
		Pins:      pins,
		Promoter:  promotions,
		Sync:      sync,
		Shared:    sharedApplications{apps: in.apps, failures: in.store},
		Order:     in.queue,
		Gates:     evaluator,
		Blocks:    in.blocks,
		Rollbacks: autoRollbacks{apps: in.apps, rollbacks: in.rollbacks},
		Changes: changeChecker{
			baselines:      in.store,
			compare:        deployable.Memoize(intake.GitHub{Clients: in.githubApp}.CompareFiles, compareMemoSize),
			ignorePaths:    in.apps.IgnorePaths,
			migrationPaths: in.apps.MigrationPaths,
			promoted:       promotedChanges{promotions: in.promotions},
		},
		Notifier:    engineNotifier(in.notifier, statusMirror),
		Metrics:     engineMetrics{recorder: in.recorder},
		Policy:      policy,
		SyncTimeout: in.apps.SyncTimeout,
		Staging:     in.apps.Staging,
		Stager:      stager{writer: in.writer, applications: in.watcher, apps: in.apps, promoter: promotions},
		StagingLock: stagingLock{store: in.store, recorder: evaluator, shared: in.apps.SharedApplication},
		Logger:      in.logger,
	})
	if err != nil {
		return engineWiring{}, err
	}
	workerID, err := queue.NewWorkerID()
	if err != nil {
		return engineWiring{}, err
	}
	runner := queue.NewRunner(queue.RunnerOptions{
		Source:      in.queue,
		Listen:      in.queue.Listen,
		WorkerID:    workerID,
		Concurrency: in.config.Engine.Concurrency,
		Logger:      in.logger,
	})
	handle := queueHandler(e)
	runs := []func(context.Context) error{
		func(ctx context.Context) error { return runner.Run(ctx, handle) },
		func(ctx context.Context) error {
			return e.RunStagingSweep(ctx, in.store, engine.DefaultStagingSweepInterval)
		},
		sweepEvery(endedSweepInterval, func(ctx context.Context) { settleEnded(ctx, statusMirror, in.store, in.logger) }),
	}
	var drains []func(context.Context) error
	if statusMirror != nil {
		drains = append(drains, statusMirror.Close)
	}
	return engineWiring{engine: e, drains: drains, runs: runs}, nil
}

func enginePromoter(writer *gitops.Writer, promotions *promote.Service, resolver engine.DigestResolver, logger *slog.Logger) engine.Promoter {
	if writer == nil || promotions == nil {
		return nil
	}
	return promoter{writer: writer, promotions: promotions, resolver: resolver, logger: logger}
}

func queueHandler(e *engine.Engine) queue.Handler {
	return func(ctx context.Context, c queue.Claimed) (queue.Result, error) {
		result, err := e.Handle(ctx, engine.Claim{Deployment: c.Deployment, Attempt: c.Attempt, Priority: c.Priority, Superseded: c.Superseded, LeaseHolder: c.LeaseHolder})
		return queue.Result{RequeueAfter: result.RequeueAfter}, err
	}
}

type engineStore struct {
	store *store.Store
}

func (s engineStore) Get(ctx context.Context, id core.DeploymentID) (core.Deployment, error) {
	return s.store.GetDeployment(ctx, id)
}

func (s engineStore) Transition(ctx context.Context, t engine.Transition) (core.Deployment, error) {
	return s.store.TransitionDeployment(ctx, storeTransition(t))
}

func storeTransition(t engine.Transition) store.Transition {
	return store.Transition{
		ID:             t.ID,
		From:           t.From,
		To:             t.To,
		Actor:          t.Actor,
		Message:        t.Message,
		Data:           t.Data,
		FailureReason:  t.FailureReason,
		SupersededByID: t.SupersededByID,
		Lineage:        t.Lineage,
		ExpectRetries:  t.ExpectRetries,
		LeaseHolder:    t.LeaseHolder,
	}
}

func (s engineStore) SetLineage(ctx context.Context, id core.DeploymentID, l core.Lineage, actor, leaseHolder string) (core.Deployment, error) {
	return s.store.SetLineage(ctx, id, l, actor, leaseHolder)
}

func (s engineStore) TimeInState(ctx context.Context, id core.DeploymentID, state core.State) (time.Duration, error) {
	return s.store.TimeInState(ctx, id, state)
}

func (s engineStore) StagingRun(ctx context.Context, id core.DeploymentID) (core.StagingRun, error) {
	return s.store.StagingRun(ctx, id)
}

func (s engineStore) ListGateResults(ctx context.Context, id core.DeploymentID) ([]core.GateResult, error) {
	return s.store.ListGateResults(ctx, id)
}

func (s engineStore) StagingLocations(ctx context.Context, finishedWithin time.Duration) ([]core.StagingLocation, error) {
	return s.store.StagingLocations(ctx, finishedWithin)
}

func (s engineStore) RecordNote(ctx context.Context, id core.DeploymentID, leaseHolder, message string, data json.RawMessage) error {
	return s.store.RecordStepNote(ctx, id, store.StepNote{LeaseHolder: leaseHolder, Message: message, Data: data})
}

func (s engineStore) PinPullRequest(ctx context.Context, id core.DeploymentID) (int, error) {
	return s.store.PinPullRequest(ctx, id)
}

func (s engineStore) RecordStrayPin(ctx context.Context, id core.DeploymentID, message string) (bool, error) {
	return s.store.RecordStrayPin(ctx, id, message)
}

func (s engineStore) RetryState(ctx context.Context, id core.DeploymentID) (engine.RetryState, error) {
	state, err := s.store.RetryState(ctx, id)
	if err != nil {
		return engine.RetryState{}, err
	}
	return engine.RetryState{Retries: state.Retries, Delay: state.Delay, MaxAttempts: state.MaxAttempts, Unreachable: state.Unreachable}, nil
}

type failedPins interface {
	FailedPins(ctx context.Context, targets []core.Target) ([]core.Deployment, error)
}

type sharedApplications struct {
	apps     catalogApps
	failures failedPins
}

func (s sharedApplications) FailedPins(ctx context.Context, t core.Target) ([]core.Deployment, error) {
	_, peers := s.apps.SharedApplication(t.App)
	if len(peers) == 0 {
		return nil, nil
	}
	group := []core.Target{t}
	for _, app := range peers {
		group = append(group, core.Target{App: app, Environment: t.Environment})
	}
	return s.failures.FailedPins(ctx, group)
}

type automaticRollbacker interface {
	Automatic(ctx context.Context, req rollback.AutomaticRequest) (rollback.AutomaticResult, error)
}

type autoRollbacks struct {
	apps      catalogApps
	rollbacks automaticRollbacker
}

func (a autoRollbacks) Enabled(t core.Target) bool {
	return a.rollbacks != nil && a.apps.AutoRollback(t)
}

func (a autoRollbacks) FailAndRollBack(ctx context.Context, req engine.AutoRollbackRequest) (engine.AutoRollbackResult, error) {
	result, err := a.rollbacks.Automatic(ctx, rollback.AutomaticRequest{
		Deployment: req.Deployment,
		Trigger:    rollback.Trigger(req.Trigger),
		Reason:     req.Reason,
		Actor:      core.Actor{Kind: core.ActorSystem, ID: engine.Actor},
		Fail: func(p rollback.Plan) (store.Transition, error) {
			t, err := req.Fail(enginePlan(p))
			return storeTransition(t), err
		},
	})
	if err != nil {
		return engine.AutoRollbackResult{}, err
	}
	return engine.AutoRollbackResult{Plan: enginePlan(result.Plan), Failed: result.Failed, Cancelled: result.Cancelled}, nil
}

func enginePlan(p rollback.Plan) engine.RollbackPlan {
	return engine.RollbackPlan{Outcome: engine.RollbackOutcome(p.Outcome), Rollback: p.Rollback, To: p.To, Migrations: p.Migrations}
}

type commitResolver interface {
	ResolveCommit(ctx context.Context, repository, sha string) (registry.Digest, error)
}

type digestResolver struct {
	resolver commitResolver
	logger   *slog.Logger
}

func (r digestResolver) Resolve(ctx context.Context, ref core.ImageRef) (core.Digest, error) {
	resolved, err := r.resolver.ResolveCommit(ctx, ref.Repository, ref.Tag)
	switch {
	case err == nil:
		digest, err := core.ParseDigest(string(resolved))
		if err != nil {
			return "", fmt.Errorf("%w: registry returned %w", engine.ErrPermanent, err)
		}
		return digest, nil
	case errors.Is(err, registry.ErrInvalidReference):
		return "", fmt.Errorf("%w: %w", engine.ErrPermanent, err)
	case errors.Is(err, registry.ErrDenied):
		r.logger.WarnContext(ctx, "registry denied access; waiting in case the image is not pushed yet, check the registry credentials otherwise",
			slog.String("image", ref.String()), slog.String("error", err.Error()))
		return "", fmt.Errorf("%w: %w", engine.ErrImageNotReady, err)
	case errors.Is(err, registry.ErrNotFound):
		return "", fmt.Errorf("%w: %w", engine.ErrImageNotReady, err)
	default:
		return "", err
	}
}

type gitopsWriter interface {
	Pin(ctx context.Context, req gitops.Request) (gitops.Result, error)
	Abandon(ctx context.Context, req gitops.Request) error
	Current(ctx context.Context, t gitops.Target) (gitops.Pinned, error)
	SourceRef(ctx context.Context, t gitops.Target, revision string) (string, error)
}

type pinWriter struct {
	writer  gitopsWriter
	targets map[core.Target]gitops.Target
}

func (p pinWriter) Pin(ctx context.Context, req engine.PinRequest) (engine.PinResult, error) {
	r, err := p.request(req)
	if err != nil {
		return engine.PinResult{}, err
	}
	res, err := p.writer.Pin(ctx, r)
	if err != nil {
		return engine.PinResult{}, classifyPinError(err)
	}
	return engine.PinResult{Commit: res.Commit, Previous: res.Previous, Images: res.Images, Changed: res.Changed, Carried: res.Carried}, nil
}

func (p pinWriter) Abandon(ctx context.Context, req engine.PinRequest) error {
	r, err := p.request(req)
	if err != nil {
		return err
	}
	return classifyPinError(p.writer.Abandon(ctx, r))
}

func (p pinWriter) Current(ctx context.Context, d core.Deployment) (core.ImageSet, error) {
	target, ok := p.targets[d.Target]
	if !ok {
		return nil, fmt.Errorf("%w: no GitOps target is configured for %s", engine.ErrPermanent, d.Target)
	}
	pinned, err := p.writer.Current(ctx, target)
	if err != nil {
		return nil, classifyPinError(err)
	}
	for _, i := range d.Images {
		if _, ok := pinned.Images.Of(i.Repository); !ok {
			return nil, fmt.Errorf("%w: the deployment pins %s, which %s is no longer configured with", engine.ErrPermanent, i.Repository, d.Target.App)
		}
	}
	return pinned.Images, nil
}

func (p pinWriter) SourceRef(ctx context.Context, d core.Deployment, revision string) (string, bool, error) {
	target, ok := p.targets[d.Target]
	if !ok {
		return "", false, fmt.Errorf("%w: no GitOps target is configured for %s", engine.ErrPermanent, d.Target)
	}
	if target.SourceRef == nil {
		return "", false, nil
	}
	ref, err := p.writer.SourceRef(ctx, target, revision)
	switch {
	case err == nil:
		return ref, true, nil
	case errors.Is(err, gitops.ErrPinNotFound), errors.Is(err, gitops.ErrAmbiguousPin),
		errors.Is(err, gitops.ErrUnsupportedYAML), github.HasStatus(err, http.StatusNotFound):
		return "", true, nil
	default:
		return "", true, classifyPinError(err)
	}
}

func (p pinWriter) request(req engine.PinRequest) (gitops.Request, error) {
	d := req.Deployment
	target, ok := p.targets[d.Target]
	if !ok {
		return gitops.Request{}, fmt.Errorf("%w: no GitOps target is configured for %s", engine.ErrPermanent, d.Target)
	}
	return gitops.Request{
		Target:           target,
		Digest:           req.Digest,
		Images:           d.Images.Unpinned(),
		Deployment:       d.ID,
		Number:           d.Number,
		Kind:             d.Kind,
		AppCommit:        d.Commit,
		RollbackOf:       d.RollbackOfID,
		RollbackOfNumber: d.RollbackOfNumber,
		Blocks:           req.Blocks,
		Unblocks:         req.Unblocks,
		Repin:            req.Repin,
		PullRequest:      req.PullRequest,
		MergeRequested:   req.MergeRequested,
	}, nil
}

func classifyPinError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, gitops.ErrMergeUnverified):
		return fmt.Errorf("%w: %w", engine.ErrPinUnverified, err)
	case errors.Is(err, gitops.ErrPullRequestTampered), errors.Is(err, gitops.ErrPullRequestMisplaced), errors.Is(err, gitops.ErrPullRequestRetargeted):
		return fmt.Errorf("%w: %w", engine.ErrNeedsAttention, err)
	}
	permanent := []error{
		gitops.ErrInvalidRequest,
		gitops.ErrPinNotFound,
		gitops.ErrAmbiguousPin,
		gitops.ErrUnsupportedYAML,
		gitops.ErrBranchProtected,
		gitops.ErrPinOverwritten,
		gitops.ErrPullRequestClosed,
		github.ErrFileTooLarge,
		github.ErrNotAFile,
	}
	for _, sentinel := range permanent {
		if errors.Is(err, sentinel) {
			return fmt.Errorf("%w: %w", engine.ErrPermanent, err)
		}
	}
	return err
}

const compareMemoSize = 256

type changeChecker struct {
	baselines      deployable.Baselines
	compare        deployable.Compare
	ignorePaths    func(core.Target) []string
	migrationPaths func(core.Target) []string
	promoted       promotedChanges
}

func (c changeChecker) NothingDeployable(ctx context.Context, d core.Deployment, log *slog.Logger) (engine.Skip, bool) {
	if d.Promoted() {
		return c.promoted.unchanged(ctx, d, log)
	}
	skip, ok := deployable.Check(ctx, deployable.Request{
		Target:         d.Target,
		Commit:         d.Commit,
		IgnorePaths:    c.ignorePaths(d.Target),
		MigrationPaths: c.migrationPaths(d.Target),
		Baselines:      c.baselines,
		Compare:        c.compare,
		Logger:         log,
	})
	if !ok {
		return engine.Skip{}, false
	}
	return engine.Skip{Baseline: skip.Baseline, Reason: skip.Reason(), Files: skip.Files()}, true
}

type engineMetrics struct {
	recorder *metrics.Recorder
}

func (m engineMetrics) DeploymentStarted(app string) {
	m.recorder.DeploymentStarted(app)
}

func (m engineMetrics) DeploymentFinished(app string, outcome engine.Outcome, duration time.Duration) {
	m.recorder.DeploymentFinished(app, metrics.Outcome(outcome), duration)
}

func (m engineMetrics) DeploymentRetried(app string, class core.FailureClass) {
	m.recorder.DeploymentRetried(app, metrics.FailureClass(class))
}

func (m engineMetrics) CommitSkipped(app string) {
	m.recorder.CommitSkipped(app)
}

type announcer interface {
	Queued(ctx context.Context, id core.DeploymentID)
	Skipped(ctx context.Context, id core.DeploymentID, reason string)
	Cancelled(ctx context.Context, ids ...core.DeploymentID)
}

func announceContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), announceTimeout)
}

type announcingCommits struct {
	intake.Commits
	announcer announcer
}

func (c announcingCommits) Settle(ctx context.Context, id core.TrackedCommitID, eval core.ChecksEvaluation, enqueue intake.EnqueueFunc) (core.TrackedCommit, bool, error) {
	var skipped bool
	decide := func(ctx context.Context, q intake.Queue, b intake.Blocks) (core.DeploymentID, error) {
		id, err := enqueue(ctx, q, b)
		skipped = errors.Is(err, core.ErrSkipped)
		return id, err
	}
	settled, enqueued, err := c.Commits.Settle(ctx, id, eval, decide)
	if err != nil || settled.DeploymentID == nil {
		return settled, enqueued, err
	}
	switch {
	case enqueued:
		ctx, cancel := announceContext(ctx)
		defer cancel()
		c.announcer.Queued(ctx, *settled.DeploymentID)
	case skipped && settled.SkippedAt != nil:
		ctx, cancel := announceContext(ctx)
		defer cancel()
		c.announcer.Skipped(ctx, *settled.DeploymentID, settled.SkipReason)
	}
	return settled, enqueued, err
}

type rollbackRequester interface {
	Rollback(ctx context.Context, req rollback.Request) (rollback.Result, error)
}

type announcingRollbacks struct {
	rollbacks rollbackRequester
	announcer announcer
}

func (r announcingRollbacks) Rollback(ctx context.Context, req rollback.Request) (rollback.Result, error) {
	result, err := r.rollbacks.Rollback(ctx, req)
	if err != nil {
		return result, err
	}
	ctx, cancel := announceContext(ctx)
	defer cancel()
	r.announcer.Queued(ctx, result.Rollback.ID)
	ids := make([]core.DeploymentID, 0, len(result.Cancelled))
	for _, d := range result.Cancelled {
		ids = append(ids, d.ID)
	}
	r.announcer.Cancelled(ctx, ids...)
	return result, nil
}
