package engine

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	Actor = "doorstep"

	DefaultBeforePollInterval   = 30 * time.Second
	DefaultVerifyPollInterval   = 10 * time.Second
	DefaultResolveRetryInterval = 15 * time.Second
	DefaultResolveTimeout       = 15 * time.Minute
	DefaultPinTimeout           = 45 * time.Minute
	DefaultVerifyTimeout        = time.Hour
	DefaultSyncGrace            = 10 * time.Second
	DefaultCleanupTimeout       = 15 * time.Second
	DefaultOrderPollInterval    = 5 * time.Second
)

type Options struct {
	Store       DeploymentStore
	Resolver    DigestResolver
	Images      ImageResolver
	Pins        PinWriter
	Promoter    Promoter
	Sync        SyncWatcher
	Shared      SharedApplications
	Order       PromotionOrder
	Gates       GateEvaluator
	Blocks      BlockList
	Rollbacks   AutoRollbacker
	Changes     ChangeChecker
	Notifier    Notifier
	Metrics     Metrics
	Policy      FailurePolicy
	SyncTimeout func(core.Target) (time.Duration, bool)
	Staging     func(core.Target) StagingSettings
	Stager      Stager
	StagingLock StagingLock
	Logger      *slog.Logger
	Now         func() time.Time

	BeforePollInterval   time.Duration
	VerifyPollInterval   time.Duration
	ResolveRetryInterval time.Duration
	ResolveTimeout       time.Duration
	PinTimeout           time.Duration
	VerifyTimeout        time.Duration
	SyncGrace            time.Duration
	CleanupTimeout       time.Duration
}

type Engine struct {
	store       DeploymentStore
	resolver    DigestResolver
	images      ImageResolver
	pins        PinWriter
	promoter    Promoter
	sync        SyncWatcher
	shared      SharedApplications
	order       PromotionOrder
	gates       GateEvaluator
	blocks      BlockList
	rollbacks   AutoRollbacker
	changes     ChangeChecker
	notifier    Notifier
	metrics     Metrics
	policy      FailurePolicy
	syncTimeout func(core.Target) (time.Duration, bool)
	staging     func(core.Target) StagingSettings
	stager      Stager
	stagingLock StagingLock
	logger      *slog.Logger
	now         func() time.Time
	leaseHolder string

	beforePoll     time.Duration
	verifyPoll     time.Duration
	resolveRetry   time.Duration
	resolveTimeout time.Duration
	pinTimeout     time.Duration
	verifyTimeout  time.Duration
	syncGrace      time.Duration
	cleanupTimeout time.Duration
}

type step func(ctx context.Context, d core.Deployment) (core.Deployment, Result, error)

func New(opts Options) (*Engine, error) {
	var errs []error
	required := []struct {
		missing bool
		name    string
	}{
		{opts.Store == nil, "a deployment store"},
		{opts.Resolver == nil, "a digest resolver"},
		{opts.Pins == nil, "a pin writer"},
		{opts.Sync == nil, "a sync watcher"},
		{opts.Gates == nil, "a gate evaluator"},
		{opts.Blocks == nil, "a block list"},
		{opts.SyncTimeout == nil, "the sync timeout of each app"},
		{opts.Staging != nil && opts.Stager == nil, "a stager for apps that stage"},
		{opts.Staging != nil && opts.StagingLock == nil, "a staging lock for apps that stage"},
	}
	for _, r := range required {
		if r.missing {
			errs = append(errs, errors.New("engine: "+r.name+" is required"))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	e := &Engine{
		store:          opts.Store,
		resolver:       opts.Resolver,
		images:         opts.Images,
		pins:           opts.Pins,
		promoter:       opts.Promoter,
		sync:           opts.Sync,
		shared:         opts.Shared,
		order:          opts.Order,
		gates:          opts.Gates,
		blocks:         opts.Blocks,
		rollbacks:      opts.Rollbacks,
		changes:        opts.Changes,
		notifier:       opts.Notifier,
		metrics:        opts.Metrics,
		policy:         opts.Policy,
		syncTimeout:    opts.SyncTimeout,
		staging:        opts.Staging,
		stager:         opts.Stager,
		stagingLock:    opts.StagingLock,
		logger:         opts.Logger,
		now:            opts.Now,
		beforePoll:     orDefault(opts.BeforePollInterval, DefaultBeforePollInterval),
		verifyPoll:     orDefault(opts.VerifyPollInterval, DefaultVerifyPollInterval),
		resolveRetry:   orDefault(opts.ResolveRetryInterval, DefaultResolveRetryInterval),
		resolveTimeout: orDefault(opts.ResolveTimeout, DefaultResolveTimeout),
		pinTimeout:     orDefault(opts.PinTimeout, DefaultPinTimeout),
		verifyTimeout:  orDefault(opts.VerifyTimeout, DefaultVerifyTimeout),
		syncGrace:      orDefault(opts.SyncGrace, DefaultSyncGrace),
		cleanupTimeout: orDefault(opts.CleanupTimeout, DefaultCleanupTimeout),
	}
	if e.notifier == nil {
		e.notifier = nopNotifier{}
	}
	if e.metrics == nil {
		e.metrics = nopMetrics{}
	}
	if e.policy == nil {
		e.policy = FailPolicy{}
	}
	if e.logger == nil {
		e.logger = slog.New(slog.DiscardHandler)
	}
	if e.now == nil {
		e.now = time.Now
	}
	return e, nil
}

func orDefault(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
}

func (e *Engine) Handle(ctx context.Context, c Claim) (Result, error) {
	claimed := *e
	claimed.leaseHolder = c.LeaseHolder
	return claimed.handle(ctx, c)
}

func (e *Engine) handle(ctx context.Context, c Claim) (Result, error) {
	for _, id := range c.Superseded {
		e.announceSuperseded(ctx, id)
	}
	d := c.Deployment
	if e.mayNotDeploy(c) {
		skipped, err := e.skipIfNothingDeployable(ctx, d)
		if err != nil || ctx.Err() != nil {
			return e.interrupted(ctx, d, err)
		}
		d = skipped
	}
	for !d.State.Terminal() {
		run, ok := e.stepFor(d.State)
		if !ok {
			return Result{}, errors.New("engine: no step for state " + string(d.State))
		}
		next, result, err := run(ctx, d)
		if err != nil || ctx.Err() != nil {
			return e.interrupted(ctx, d, err)
		}
		if result.RequeueAfter > 0 {
			return result, nil
		}
		d = next
	}
	return Result{}, nil
}

func (e *Engine) stepFor(state core.State) (step, bool) {
	switch state {
	case core.StateQueued:
		return e.admit, true
	case core.StateResolving:
		return e.resolve, true
	case core.StateStaging:
		return e.stage, true
	case core.StatePinning:
		return e.pin, true
	case core.StateSyncing:
		return e.syncStep, true
	case core.StateVerifying:
		return e.verify, true
	case core.StateSucceeded, core.StateFailed, core.StateCancelled, core.StateSuperseded, core.StateSkipped:
		return nil, false
	default:
		return nil, false
	}
}

func (e *Engine) interrupted(ctx context.Context, d core.Deployment, err error) (Result, error) {
	conflict := errors.Is(err, core.ErrStateConflict)
	leaseLost := errors.Is(err, core.ErrLeaseLost)
	if conflict || leaseLost || errors.Is(context.Cause(ctx), core.ErrLeaseLost) {
		e.cleanUpIfStopped(ctx, d)
	}
	switch {
	case ctx.Err() != nil:
		return Result{}, ctx.Err()
	case conflict:
		e.logFor(d).InfoContext(ctx, "deployment changed by someone else; stopping", slog.String("error", err.Error()))
		return Result{}, nil
	case leaseLost:
		e.logFor(d).WarnContext(ctx, "queue lease lost; stopping", slog.String("error", err.Error()))
		return Result{}, nil
	default:
		return Result{}, err
	}
}

func (e *Engine) cleanUpIfStopped(ctx context.Context, d core.Deployment) {
	if d.State != core.StatePinning && d.State != core.StateStaging {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.cleanupTimeout)
	defer cancel()
	current, err := e.store.Get(ctx, d.ID)
	if err != nil {
		e.logger.WarnContext(ctx, "reload interrupted deployment", slog.Int64("deployment_id", int64(d.ID)), slog.String("error", err.Error()))
		return
	}
	if current.State != core.StateCancelled && current.State != core.StateSuperseded {
		return
	}
	if d.State == core.StateStaging {
		e.unstageStopped(ctx, current)
		return
	}
	e.reportStrayPin(ctx, current, e.abandon(ctx, current))
}

// abandon closes the pin pull request of a stopped deployment. It returns why a
// person must check the pin, once, or nothing.
func (e *Engine) abandon(ctx context.Context, d core.Deployment) string {
	if d.Digest == "" {
		return ""
	}
	requested, err := e.store.PinPullRequest(ctx, d.ID)
	if err != nil {
		return e.strayPin(ctx, d, "the pin pull request of this deployment could not be looked up, so it was left alone: "+cleanReason(err.Error()))
	}
	err = e.pins.Abandon(ctx, PinRequest{Deployment: d, Digest: d.Digest, PullRequest: requested})
	switch {
	case err == nil:
	case errors.Is(err, ErrNeedsAttention), errors.Is(err, ErrPinUnverified):
		return e.strayPin(ctx, d, cleanReason(err.Error()))
	default:
		e.logFor(d).WarnContext(ctx, "abandon pin", slog.String("error", err.Error()))
	}
	return ""
}

func (e *Engine) strayPin(ctx context.Context, d core.Deployment, reason string) string {
	first, err := e.store.RecordStrayPin(ctx, d.ID, reason)
	if err != nil {
		e.logFor(d).ErrorContext(ctx, "stray pin was not recorded, so it can be reported again", slog.String("error", err.Error()))
	}
	if !first && err == nil {
		return ""
	}
	e.logFor(d).ErrorContext(ctx, "the pin of a stopped deployment must be checked by a person", slog.String("reason", reason))
	return reason
}

func (e *Engine) reportStrayPin(ctx context.Context, d core.Deployment, reason string) {
	if reason == "" {
		return
	}
	d.FailureReason = reason
	e.notify(ctx, core.NotificationDeployFailed, d, "The deployment was "+string(d.State)+", but its pin must be checked.")
}

func (e *Engine) transition(ctx context.Context, d core.Deployment, to core.State, message string, lineage core.Lineage) (core.Deployment, error) {
	return e.move(ctx, Transition{ID: d.ID, From: d.State, To: to, Actor: Actor, Message: message, Lineage: lineage})
}

func (e *Engine) move(ctx context.Context, t Transition) (core.Deployment, error) {
	t.LeaseHolder = e.leaseHolder
	return e.store.Transition(ctx, t)
}

func (e *Engine) elapsed(ctx context.Context, d core.Deployment) (time.Duration, error) {
	return e.store.TimeInState(ctx, d.ID, d.State)
}

func (e *Engine) logFor(d core.Deployment) *slog.Logger {
	return e.logger.With(
		slog.Int64("deployment_id", int64(d.ID)),
		slog.String("app", d.Target.App),
		slog.String("target", d.Target.String()),
		slog.String("kind", string(d.Kind)),
		slog.String("state", string(d.State)),
	)
}

func runDuration(d core.Deployment) time.Duration {
	if d.StartedAt == nil || d.FinishedAt == nil {
		return 0
	}
	return max(d.FinishedAt.Sub(*d.StartedAt), 0)
}
