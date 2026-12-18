package gates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/metrics"
)

const (
	DefaultEvaluationTimeout = 30 * time.Second

	skippedForRollback = "skipped for rollback"
	evaluationErrorTag = "evaluation error: "
)

var (
	ErrNoPlan       = errors.New("no gate plan for app")
	ErrInvalidPhase = errors.New("invalid gate phase")
)

type ResultStore interface {
	RecordGateResult(ctx context.Context, r core.GateResult, leaseHolder string) (core.GateResult, bool, error)
	ListGateResults(ctx context.Context, id core.DeploymentID) ([]core.GateResult, error)
}

type Metrics interface {
	GateEvaluated(app string, gate metrics.GateKind, phase metrics.Phase, result metrics.GateResult, duration time.Duration)
}

type Options struct {
	Store             ResultStore
	Plans             map[string]Plan
	Metrics           Metrics
	Observers         []Observer
	Logger            *slog.Logger
	Now               func() time.Time
	EvaluationTimeout time.Duration
}

type Evaluator struct {
	store             ResultStore
	plans             map[string]Plan
	metrics           Metrics
	observers         []Observer
	logger            *slog.Logger
	now               func() time.Time
	evaluationTimeout time.Duration

	mu        sync.Mutex
	abandoned map[callKey]int
}

type callKey struct {
	deployment core.DeploymentID
	gate       string
}

type callState struct {
	returned  bool
	abandoned bool
}

func NewEvaluator(opts Options) (*Evaluator, error) {
	switch {
	case opts.Store == nil:
		return nil, errors.New("gate evaluator: a result store is required")
	case opts.Logger == nil:
		return nil, errors.New("gate evaluator: a logger is required")
	case opts.EvaluationTimeout < 0:
		return nil, fmt.Errorf("gate evaluator: evaluation timeout %s is negative", opts.EvaluationTimeout)
	}
	e := &Evaluator{
		store:             opts.Store,
		plans:             make(map[string]Plan, len(opts.Plans)),
		metrics:           opts.Metrics,
		observers:         append([]Observer(nil), opts.Observers...),
		logger:            opts.Logger,
		now:               opts.Now,
		evaluationTimeout: opts.EvaluationTimeout,
		abandoned:         map[callKey]int{},
	}
	for app, plan := range opts.Plans {
		e.plans[app] = plan
	}
	if e.metrics == nil {
		e.metrics = discardMetrics{}
	}
	if e.now == nil {
		e.now = time.Now
	}
	if e.evaluationTimeout == 0 {
		e.evaluationTimeout = DefaultEvaluationTimeout
	}
	return e, nil
}

type pass struct {
	deployment  core.Deployment
	leaseHolder string
	rerun       bool
	staging     *core.StagingRun
}

func (e *Evaluator) Evaluate(ctx context.Context, d core.Deployment, phase core.GatePhase, leaseHolder string) (core.GateOutcome, error) {
	return e.evaluate(ctx, phase, pass{deployment: d, leaseHolder: leaseHolder})
}

func (e *Evaluator) Reevaluate(ctx context.Context, d core.Deployment, phase core.GatePhase, leaseHolder string) (core.GateOutcome, error) {
	return e.evaluate(ctx, phase, pass{deployment: d, leaseHolder: leaseHolder, rerun: true})
}

func (e *Evaluator) EvaluateStaging(ctx context.Context, d core.Deployment, run core.StagingRun, leaseHolder string) (core.GateOutcome, error) {
	if err := run.Validate(); err != nil {
		return core.GateOutcome{}, err
	}
	return e.evaluate(ctx, core.GatePhaseStaging, pass{deployment: d, leaseHolder: leaseHolder, staging: &run})
}

func (e *Evaluator) evaluate(ctx context.Context, phase core.GatePhase, p pass) (core.GateOutcome, error) {
	d := p.deployment
	switch {
	case !phase.Valid():
		return core.GateOutcome{}, fmt.Errorf("%w %q", ErrInvalidPhase, phase)
	case (phase == core.GatePhaseStaging) != (p.staging != nil):
		return core.GateOutcome{}, fmt.Errorf("%w: staging gates are evaluated with their staging run only", ErrInvalidPhase)
	}
	plan, ok := e.plans[d.Target.App]
	if !ok {
		return core.GateOutcome{}, fmt.Errorf("%w %s", ErrNoPlan, d.Target.App)
	}
	bindings := plan.Phase(phase)
	if len(bindings) == 0 {
		return core.GateOutcome{Phase: phase, Status: core.AggregateGateStatus(nil), Results: []core.GateResult{}}, nil
	}
	recorded, err := e.store.ListGateResults(ctx, d.ID)
	if err != nil {
		return core.GateOutcome{}, fmt.Errorf("evaluate %s gates of deployment %d: %w", phase, d.ID, err)
	}
	previous := make(map[string]core.GateResult, len(recorded))
	for _, r := range recorded {
		previous[r.Name] = r
	}
	slots := make([]*core.GateResult, len(bindings))
	settled := true
	for _, deferred := range []bool{false, true} {
		for i, b := range bindings {
			if b.Deferred != deferred {
				continue
			}
			if err := ctx.Err(); err != nil {
				return core.GateOutcome{}, err
			}
			result, ok, err := e.settle(ctx, p, b, previous, settled)
			if err != nil {
				return core.GateOutcome{}, err
			}
			if ok {
				slots[i] = &result
			}
			settled = settled && ok && cleared(result.Status)
		}
	}
	results := make([]core.GateResult, 0, len(bindings))
	for _, r := range slots {
		if r != nil {
			results = append(results, *r)
		}
	}
	return core.GateOutcome{Phase: phase, Status: core.AggregateGateStatus(results), Results: results}, nil
}

func (e *Evaluator) settle(ctx context.Context, p pass, b Binding, previous map[string]core.GateResult, settled bool) (core.GateResult, bool, error) {
	prev, found := previous[b.Name]
	if found && prev.Status.Terminal() && !p.rerun {
		return prev, true, nil
	}
	if b.Deferred && !settled {
		return prev, found, nil
	}
	var prevPtr *core.GateResult
	if found {
		prevPtr = &prev
	}
	result, err := e.evaluateGate(ctx, p, b, prevPtr)
	return result, err == nil, err
}

type gateCall struct {
	candidate core.GateResult
	ev        Evaluation
	duration  time.Duration
	err       error
}

func (e *Evaluator) evaluateGate(ctx context.Context, p pass, b Binding, previous *core.GateResult) (core.GateResult, error) {
	d := p.deployment
	c, err := e.callGate(ctx, p, b, previous)
	if err != nil {
		return core.GateResult{}, err
	}
	c.candidate.Message = core.CleanGateMessage(c.candidate.Message)
	stored, err := e.record(ctx, p, b, c.candidate, c.duration)
	if err != nil {
		return core.GateResult{}, err
	}
	log := e.logger.With(
		slog.Int64("deployment_id", int64(d.ID)), slog.String("app", d.Target.App),
		slog.String("gate", b.Name), slog.String("phase", string(b.Phase)),
	)
	if c.err != nil {
		log.WarnContext(ctx, "gate evaluation error", slog.Any("error", c.err))
		e.metrics.GateEvaluated(d.Target.App, b.Kind, metricsPhase(d), metrics.GateResultError, c.duration)
	}
	if message, ok := e.timedOut(stored, b.Timeout); ok {
		return e.failTimedOut(ctx, p, b, previous, c, stored, message, log)
	}
	logProgress(ctx, log, b, previous, stored, c.ev)
	return stored, nil
}

func (e *Evaluator) callGate(ctx context.Context, p pass, b Binding, previous *core.GateResult) (gateCall, error) {
	d := p.deployment
	c := gateCall{candidate: core.GateResult{DeploymentID: d.ID, Name: b.Name, Type: string(b.Type), Phase: b.Phase}}
	if d.Kind == core.KindRollback && b.SkipOnRollback {
		c.candidate.Status = core.GateSkipped
		c.candidate.Message = skippedForRollback
		return c, nil
	}
	c.ev, c.duration, c.err = e.call(ctx, b, Request{Deployment: d, Phase: b.Phase, Previous: previous, Staging: p.staging})
	if err := ctx.Err(); err != nil {
		return gateCall{}, err
	}
	if c.err == nil {
		c.err = validateEvaluation(c.ev)
	}
	if c.err != nil {
		c.candidate.Status = core.GatePending
		c.candidate.Message = evaluationErrorTag + c.err.Error()
		if previous != nil {
			c.candidate.Evidence = previous.Evidence
		}
		return c, nil
	}
	c.candidate.Status = c.ev.Status
	c.candidate.Message = c.ev.Message
	c.candidate.Evidence = c.ev.Evidence
	if c.ev.Status == core.GateFailed {
		c.candidate.FailureClass = c.ev.FailureClass
	}
	return c, nil
}

func (e *Evaluator) failTimedOut(ctx context.Context, p pass, b Binding, previous *core.GateResult, c gateCall, stored core.GateResult, message string, log *slog.Logger) (core.GateResult, error) {
	timedOut := c.candidate
	timedOut.Status = core.GateFailed
	timedOut.Message = message
	timedOut.Evidence = stored.Evidence
	failed, err := e.record(ctx, p, b, timedOut, c.duration)
	if errors.Is(err, core.ErrGateReported) {
		return stored, nil
	}
	if err == nil {
		logProgress(ctx, log, b, previous, failed, Evaluation{})
	}
	return failed, err
}

func logProgress(ctx context.Context, log *slog.Logger, b Binding, previous *core.GateResult, stored core.GateResult, ev Evaluation) {
	switch {
	case stored.Status.Terminal() && (previous == nil || previous.Status != stored.Status):
		attrs := []any{slog.String("verdict", string(stored.Status)), slog.String("message", stored.Message)}
		if stored.FinishedAt != nil {
			attrs = append(attrs, slog.Duration("duration", stored.FinishedAt.Sub(stored.StartedAt)))
		}
		log.InfoContext(ctx, "gate finished", attrs...)
	case stored.Status == core.GatePending && (previous == nil || previous.Status.Terminal()):
		attrs := []any{slog.String("message", stored.Message)}
		if b.Timeout > 0 {
			attrs = append(attrs, slog.Duration("timeout", b.Timeout), slog.Time("deadline", stored.StartedAt.Add(b.Timeout)))
		}
		log.InfoContext(ctx, "gate started", attrs...)
	}
	logOutage(ctx, log, previous, stored)
	if ev.Progress != "" && stored.Status == core.GatePending {
		attrs := []any{}
		if !ev.Deadline.IsZero() {
			attrs = append(attrs, slog.Time("deadline", ev.Deadline))
		}
		log.InfoContext(ctx, ev.Progress, attrs...)
	}
}

func logOutage(ctx context.Context, log *slog.Logger, previous *core.GateResult, stored core.GateResult) {
	before, now := outageOf(previous), outageOf(&stored)
	switch {
	case now.RepositoryUnreachable != "" && before.RepositoryUnreachable == "":
		log.WarnContext(ctx, "gate waiting while Argo CD cannot reach the repository", slog.String("message", now.RepositoryUnreachable))
	case now.RepositoryUnreachable == "" && before.RepositoryUnreachable != "":
		log.InfoContext(ctx, "gate resumed after Argo CD could reach the repository again", slog.String("status", string(stored.Status)))
	}
}

func outageOf(r *core.GateResult) outageEvidence {
	var outage outageEvidence
	if r == nil || json.Unmarshal(r.Evidence, &outage) != nil {
		return outageEvidence{}
	}
	return outage
}

func (e *Evaluator) record(ctx context.Context, p pass, b Binding, candidate core.GateResult, callDuration time.Duration) (core.GateResult, error) {
	stored, changed, err := e.store.RecordGateResult(ctx, candidate, p.leaseHolder)
	if err != nil {
		return core.GateResult{}, fmt.Errorf("record gate %s of deployment %d: %w", b.Name, p.deployment.ID, err)
	}
	if changed {
		e.announce(ctx, p.deployment, b.Kind, stored, callDuration)
	}
	return stored, nil
}

func (e *Evaluator) Recorded(ctx context.Context, d core.Deployment, kind metrics.GateKind, r core.GateResult) {
	e.announce(ctx, d, kind, r, 0)
}

func (e *Evaluator) announce(ctx context.Context, d core.Deployment, kind metrics.GateKind, stored core.GateResult, callDuration time.Duration) {
	if outcome, ok := metricsResult(stored.Status); ok && stored.FinishedAt != nil {
		e.metrics.GateEvaluated(d.Target.App, kind, metricsPhase(d), outcome, stored.FinishedAt.Sub(stored.StartedAt)+callDuration)
	}
	for _, o := range e.observers {
		if err := o.GateRecorded(ctx, d, stored); err != nil {
			e.logger.WarnContext(ctx, "gate observer failed",
				slog.Int64("deployment_id", int64(d.ID)), slog.String("app", d.Target.App),
				slog.String("gate", stored.Name), slog.String("status", string(stored.Status)),
				slog.Any("error", err))
		}
	}
}

type callResult struct {
	evaluation Evaluation
	err        error
}

func (e *Evaluator) call(ctx context.Context, b Binding, req Request) (Evaluation, time.Duration, error) {
	key := callKey{deployment: req.Deployment.ID, gate: b.Name}
	e.mu.Lock()
	stuck := e.abandoned[key] > 0
	e.mu.Unlock()
	if stuck {
		return Evaluation{}, 0, errors.New("previous call has not returned yet")
	}

	callCtx, cancel := context.WithTimeout(ctx, e.evaluationTimeout)
	defer cancel()

	started := e.now()
	state := &callState{}
	done := make(chan callResult, 1)
	go func() {
		var res callResult
		defer func() {
			if r := recover(); r != nil {
				res = callResult{err: fmt.Errorf("gate panicked: %v", r)}
			}
			done <- res
			e.callReturned(key, state)
		}()
		ev, err := b.Gate.Evaluate(callCtx, req)
		res = callResult{evaluation: ev, err: err}
	}()

	var res callResult
	select {
	case res = <-done:
	case <-callCtx.Done():
		res = callResult{err: callCtx.Err()}
		e.abandonCall(ctx, key, state)
	}
	elapsed := e.now().Sub(started)
	if errors.Is(res.err, context.DeadlineExceeded) && ctx.Err() == nil {
		res.err = fmt.Errorf("no verdict within %s", e.evaluationTimeout)
	}
	return res.evaluation, elapsed, res.err
}

func (e *Evaluator) abandonCall(ctx context.Context, key callKey, state *callState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if state.returned {
		return
	}
	state.abandoned = true
	e.abandoned[key]++
	e.logger.WarnContext(ctx, "gate call abandoned while still running",
		slog.Int64("deployment_id", int64(key.deployment)), slog.String("gate", key.gate))
}

func (e *Evaluator) callReturned(key callKey, state *callState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	state.returned = true
	if !state.abandoned {
		return
	}
	if e.abandoned[key]--; e.abandoned[key] <= 0 {
		delete(e.abandoned, key)
	}
}

func (e *Evaluator) timedOut(r core.GateResult, timeout time.Duration) (string, bool) {
	if r.Status != core.GatePending || timeout <= 0 || r.UpdatedAt.Sub(r.StartedAt) < timeout {
		return "", false
	}
	since, ok := parseTimestamp(outageOf(&r).RepositoryUnreachableAt)
	switch {
	case !ok:
		return fmt.Sprintf("timed out after %s", timeout), true
	case e.now().Sub(since) < timeout:
		return "", false
	default:
		return fmt.Sprintf("timed out %s after Argo CD last could not reach the repository", timeout), true
	}
}

func cleared(status core.GateStatus) bool {
	return status == core.GatePassed || status == core.GateSkipped
}

func validateEvaluation(ev Evaluation) error {
	if !ev.Status.Valid() || ev.Status == core.GateNotEvaluated {
		return fmt.Errorf("gate returned unknown status %q", ev.Status)
	}
	if ev.FailureClass != "" && ev.FailureClass != core.FailureConfiguration {
		return fmt.Errorf("gate returned failure class %q", ev.FailureClass)
	}
	return core.ValidateGateEvidence(ev.Evidence)
}

func metricsPhase(d core.Deployment) metrics.Phase {
	if d.Kind == core.KindRollback {
		return metrics.PhaseRollback
	}
	return metrics.PhaseDeploy
}

func metricsResult(status core.GateStatus) (metrics.GateResult, bool) {
	switch status {
	case core.GatePassed:
		return metrics.GateResultPassed, true
	case core.GateFailed:
		return metrics.GateResultFailed, true
	case core.GatePending, core.GateSkipped, core.GateNotEvaluated:
		return "", false
	default:
		return "", false
	}
}

type discardMetrics struct{}

func (discardMetrics) GateEvaluated(string, metrics.GateKind, metrics.Phase, metrics.GateResult, time.Duration) {
}
