package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/clocktest"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
)

const (
	appSHA     = "0123456789abcdef0123456789abcdef01234567"
	pinSHA     = "89abcdef0123456789abcdef0123456789abcdef"
	repinSHA   = "fedcba9876543210fedcba9876543210fedcba98"
	argoSHA    = "1111111111111111111111111111111111111111"
	gitopsRepo = "example-user/homelab"
	worker     = "worker-1"

	digestNew = core.Digest("sha256:2222222222222222222222222222222222222222222222222222222222222222")
	digestOld = core.Digest("sha256:1111111111111111111111111111111111111111111111111111111111111111")
	digestBad = core.Digest("sha256:3333333333333333333333333333333333333333333333333333333333333333")

	syncTimeout = 10 * time.Minute
)

var (
	target = core.AppTarget("blog")
	epoch  = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
)

type enteredKey struct {
	id    core.DeploymentID
	state core.State
}

type fakeStore struct {
	pinReadErr error
	clock      *clocktest.Clock

	mu           sync.Mutex
	nextID       core.DeploymentID
	deployments  map[core.DeploymentID]core.Deployment
	entered      map[enteredKey]time.Time
	transitions  []engine.Transition
	lineage      []core.Lineage
	failGet      error
	failRetry    error
	failBaseline error
	gateResults  []core.GateResult
	leaseHolder  string
	notes        []recordedNote
}

type recordedNote struct {
	id      core.DeploymentID
	holder  string
	message string
	data    map[string]any
}

func newFakeStore(c *clocktest.Clock) *fakeStore {
	return &fakeStore{
		clock:       c,
		deployments: map[core.DeploymentID]core.Deployment{},
		entered:     map[enteredKey]time.Time{},
		leaseHolder: worker,
	}
}

func (s *fakeStore) add(d core.Deployment) core.Deployment {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	if d.ID == 0 {
		d.ID = s.nextID + 100
	}
	if d.Number == 0 {
		d.Number = core.DeploymentNumber(s.nextID)
	}
	if d.State == "" {
		d.State = core.StateQueued
	}
	now := s.clock.Now()
	d.CreatedAt = now
	if d.State.Active() || d.State.Terminal() {
		d.StartedAt = &now
	}
	s.deployments[d.ID] = d
	s.entered[enteredKey{d.ID, d.State}] = now
	if d.State == core.StateSyncing || d.State == core.StateVerifying {
		s.entered[enteredKey{d.ID, core.StatePinning}] = now
	}
	return d
}

func (s *fakeStore) setState(id core.DeploymentID, state core.State) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.deployments[id]
	d.State = state
	if state.Terminal() {
		now := s.clock.Now()
		d.FinishedAt = &now
	}
	s.deployments[id] = d
}

func (s *fakeStore) takeOver() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leaseHolder = "worker-2"
}

func (s *fakeStore) checkLease(id core.DeploymentID, holder string) error {
	if holder != s.leaseHolder {
		return fmt.Errorf("%w: %q no longer holds deployment %d", core.ErrLeaseLost, holder, id)
	}
	return nil
}

func (s *fakeStore) lineages() []core.Lineage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lineage)
}

func (s *fakeStore) holdsLease(id core.DeploymentID, holder string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checkLease(id, holder)
}

func (s *fakeStore) deployment(id core.DeploymentID) core.Deployment {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deployments[id]
}

func (s *fakeStore) recorded() []engine.Transition {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]engine.Transition(nil), s.transitions...)
}

func (s *fakeStore) PinPullRequest(_ context.Context, id core.DeploymentID) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pinReadErr != nil {
		return 0, s.pinReadErr
	}
	number := 0
	for _, note := range s.notes {
		if note.id == id && note.data["step"] == string(core.NotePinMerge) {
			number = int(note.data["pull_request"].(float64))
		}
	}
	return number, nil
}

func (s *fakeStore) RecordStrayPin(_ context.Context, id core.DeploymentID, message string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, note := range s.notes {
		if note.id == id && note.data["step"] == string(core.NotePinStray) {
			return false, nil
		}
	}
	s.notes = append(s.notes, recordedNote{id: id, message: message, data: map[string]any{"step": string(core.NotePinStray)}})
	return true, nil
}

func (s *fakeStore) RecordNote(_ context.Context, id core.DeploymentID, leaseHolder, message string, data json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLease(id, leaseHolder); err != nil {
		return err
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	s.notes = append(s.notes, recordedNote{id: id, holder: leaseHolder, message: message, data: decoded})
	return nil
}

func (s *fakeStore) recordedNotes() []recordedNote {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.notes)
}

func (s *fakeStore) states() []core.State {
	var states []core.State
	for _, tr := range s.recorded() {
		states = append(states, tr.To)
	}
	return states
}

func (s *fakeStore) Get(_ context.Context, id core.DeploymentID) (core.Deployment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failGet != nil {
		return core.Deployment{}, s.failGet
	}
	d, ok := s.deployments[id]
	if !ok {
		return core.Deployment{}, fmt.Errorf("deployment %d: %w", id, core.ErrNotFound)
	}
	return d, nil
}

func (s *fakeStore) Transition(_ context.Context, t engine.Transition) (core.Deployment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLease(t.ID, t.LeaseHolder); err != nil {
		return core.Deployment{}, err
	}
	d, ok := s.deployments[t.ID]
	switch {
	case !ok:
		return core.Deployment{}, core.ErrNotFound
	case d.State != t.From:
		return core.Deployment{}, fmt.Errorf("%w: deployment %d is %s, expected %s", core.ErrStateConflict, t.ID, d.State, t.From)
	case t.ExpectRetries != nil && s.retryState(t.ID).Retries != *t.ExpectRetries:
		return core.Deployment{}, fmt.Errorf("%w: deployment %d has %d retries, expected %d", core.ErrStateConflict, t.ID, s.retryState(t.ID).Retries, *t.ExpectRetries)
	}
	if err := t.From.Transition(t.To); err != nil {
		return core.Deployment{}, err
	}
	if (t.To == core.StateFailed) != (t.FailureReason != "") {
		return core.Deployment{}, errors.New("failure reason only on failed transitions")
	}
	if err := t.Lineage.Validate(); err != nil {
		return core.Deployment{}, err
	}
	now := s.clock.Now()
	d.State = t.To
	applyLineage(&d, t.Lineage)
	if t.To.Active() && d.StartedAt == nil {
		d.StartedAt = &now
	}
	if t.To.Terminal() {
		d.FinishedAt = &now
	}
	if t.FailureReason != "" {
		d.FailureReason = t.FailureReason
	}
	if (t.To == core.StateSuperseded) != (t.SupersededByID != nil) {
		return core.Deployment{}, errors.New("superseded by only on superseded transitions")
	}
	if t.SupersededByID != nil {
		d.SupersededByID = new(*t.SupersededByID)
	}
	s.deployments[t.ID] = d
	s.entered[enteredKey{t.ID, t.To}] = now
	s.transitions = append(s.transitions, t)
	return d, nil
}

func (s *fakeStore) DeployBaseline(_ context.Context, t core.Target) (core.Deployment, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failBaseline != nil {
		return core.Deployment{}, false, s.failBaseline
	}
	var newest core.Deployment
	for _, d := range s.deployments {
		if d.Target == t && d.State == core.StateSucceeded && d.ID > newest.ID {
			newest = d
		}
	}
	return newest, newest.ID != 0, nil
}

func (s *fakeStore) SetLineage(_ context.Context, id core.DeploymentID, l core.Lineage, _, leaseHolder string) (core.Deployment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkLease(id, leaseHolder); err != nil {
		return core.Deployment{}, err
	}
	d, ok := s.deployments[id]
	switch {
	case !ok:
		return core.Deployment{}, core.ErrNotFound
	case d.State.Terminal():
		return core.Deployment{}, core.ErrStateConflict
	case l.IsZero():
		return core.Deployment{}, errors.New("empty lineage")
	}
	applyLineage(&d, l)
	s.deployments[id] = d
	s.lineage = append(s.lineage, l)
	return d, nil
}

func (s *fakeStore) TimeInState(_ context.Context, id core.DeploymentID, state core.State) (time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.entered[enteredKey{id, state}]
	if !ok {
		return 0, core.ErrNotFound
	}
	return s.clock.Now().Sub(at), nil
}

func (s *fakeStore) RetryState(_ context.Context, id core.DeploymentID) (engine.RetryState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failRetry != nil {
		return engine.RetryState{}, s.failRetry
	}
	return s.retryState(id), nil
}

func (s *fakeStore) ListGateResults(_ context.Context, id core.DeploymentID) ([]core.GateResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var results []core.GateResult
	for _, r := range s.gateResults {
		if r.DeploymentID == id {
			results = append(results, r)
		}
	}
	return results, nil
}

func (s *fakeStore) StagingRun(_ context.Context, id core.DeploymentID) (core.StagingRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.transitions) - 1; i >= 0; i-- {
		tr := s.transitions[i]
		if tr.ID != id || tr.To != core.StateStaging {
			continue
		}
		var data map[string]string
		if err := json.Unmarshal(tr.Data, &data); err != nil {
			return core.StagingRun{}, err
		}
		run := core.StagingRun{
			App:        s.deployments[id].Target.App,
			Deployment: id,
			Nonce:      data[core.StagingNonceEventKey],
			Location:   core.StagingLocation{Repository: data[core.StagingRepositoryEventKey], Branch: data[core.StagingBranchEventKey]},
		}
		return run, run.Validate()
	}
	return core.StagingRun{}, fmt.Errorf("deployment %d never staged: %w", id, core.ErrNotFound)
}

func (s *fakeStore) StagingLocations(context.Context, time.Duration) ([]core.StagingLocation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.StagingLocation
	for _, tr := range s.transitions {
		if tr.To != core.StateStaging {
			continue
		}
		var data map[string]string
		if err := json.Unmarshal(tr.Data, &data); err != nil {
			return nil, err
		}
		l := core.StagingLocation{Repository: data[core.StagingRepositoryEventKey], Branch: data[core.StagingBranchEventKey]}
		if !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out, nil
}

func (s *fakeStore) retryState(id core.DeploymentID) engine.RetryState {
	var state engine.RetryState
	for _, tr := range s.transitions {
		if tr.ID != id || tr.From != tr.To {
			continue
		}
		var data struct {
			SyncReason core.SyncFailureReason `json:"sync_reason"`
			Retry      *struct {
				DelayMS     int64 `json:"delay_ms"`
				MaxAttempts int   `json:"max_attempts"`
			} `json:"retry"`
		}
		if err := json.Unmarshal(tr.Data, &data); err != nil || data.Retry == nil {
			continue
		}
		state.Retries++
		if data.SyncReason == core.SyncReasonRepoUnreachable {
			state.Unreachable++
		}
		state.Delay = time.Duration(data.Retry.DelayMS) * time.Millisecond
		state.MaxAttempts = data.Retry.MaxAttempts
	}
	return state
}

func applyLineage(d *core.Deployment, l core.Lineage) {
	set := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	if l.Digest != "" {
		d.Digest = l.Digest
	}
	if l.PreviousDigest != "" {
		d.PreviousDigest = l.PreviousDigest
	}
	if len(l.Images) > 0 {
		d.Images = l.Images
	}
	set(&d.GitOpsRepository, l.GitOpsRepository)
	set(&d.PinCommitSHA, l.PinCommitSHA)
	set(&d.ArgoCDRevision, l.ArgoCDRevision)
	set(&d.ContentVersion, l.ContentVersion)
}

type fakeResolver struct {
	mu    sync.Mutex
	refs  []core.ImageRef
	steps []func() (core.Digest, error)
}

func (r *fakeResolver) Resolve(_ context.Context, ref core.ImageRef) (core.Digest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refs = append(r.refs, ref)
	if len(r.steps) == 0 {
		return digestNew, nil
	}
	next := r.steps[0]
	if len(r.steps) > 1 {
		r.steps = r.steps[1:]
	}
	return next()
}

func (r *fakeResolver) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.refs)
}

type fakePins struct {
	mu         sync.Mutex
	pins       []engine.PinRequest
	abandons   []engine.PinRequest
	abandonErr error
	pinFn      func(ctx context.Context, n int, req engine.PinRequest) (engine.PinResult, error)
	current    func(d core.Deployment) (core.Digest, error)
	images     core.ImageSet
	refs       func(d core.Deployment, revision string) (string, bool, error)
}

func (p *fakePins) Pin(ctx context.Context, req engine.PinRequest) (engine.PinResult, error) {
	p.mu.Lock()
	p.pins = append(p.pins, req)
	n := len(p.pins)
	fn := p.pinFn
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, n, req)
	}
	return engine.PinResult{Commit: core.Commit{Repository: gitopsRepo, SHA: pinSHA}, Previous: digestOld, Changed: !req.Repin}, nil
}

func (p *fakePins) Abandon(_ context.Context, req engine.PinRequest) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.abandons = append(p.abandons, req)
	return p.abandonErr
}

func (p *fakePins) Current(_ context.Context, d core.Deployment) (core.ImageSet, error) {
	p.mu.Lock()
	fn := p.current
	p.mu.Unlock()
	if fn != nil {
		digest, err := fn(d)
		return core.ImageSet{{Repository: d.Image.Repository, Digest: digest}}, err
	}
	if p.images != nil {
		return p.images, nil
	}
	return d.Deployed(), nil
}

func (p *fakePins) SourceRef(_ context.Context, d core.Deployment, revision string) (string, bool, error) {
	p.mu.Lock()
	fn := p.refs
	p.mu.Unlock()
	if fn != nil {
		return fn(d, revision)
	}
	return "", false, nil
}

func (p *fakePins) pinRequests() []engine.PinRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]engine.PinRequest(nil), p.pins...)
}

func (p *fakePins) abandoned() []engine.PinRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]engine.PinRequest(nil), p.abandons...)
}

type waitCall struct {
	revision string
	digest   core.Digest
	since    time.Time
	timeout  time.Duration
}

type fakeSync struct {
	mu      sync.Mutex
	waits   []waitCall
	waitFn  func(ctx context.Context, revision string, digest core.Digest) (core.SyncStatus, error)
	seen    []core.SyncStatus
	checkFn func(revision string) (core.SyncStatus, error)
	checked []string
	health  []core.Health
	healthE error
	checks  int
}

func (s *fakeSync) WaitSynced(ctx context.Context, req engine.SyncRequest, observe func(core.SyncStatus)) (core.SyncStatus, error) {
	revision, digest := req.Revision, core.Digest("")
	if len(req.Digests) > 0 {
		digest = req.Digests[0]
	}
	call := waitCall{revision: revision, digest: digest, since: req.Since}
	if deadline, ok := ctx.Deadline(); ok {
		call.timeout = time.Until(deadline)
	}
	s.mu.Lock()
	s.waits = append(s.waits, call)
	fn, seen := s.waitFn, slices.Clone(s.seen)
	s.mu.Unlock()
	for _, status := range seen {
		observe(status)
	}
	if fn != nil {
		return fn(ctx, revision, digest)
	}
	return syncedStatus(), nil
}

func (s *fakeSync) Check(_ context.Context, req engine.SyncRequest) (core.SyncStatus, error) {
	revision := req.Revision
	s.mu.Lock()
	s.checked = append(s.checked, revision)
	fn := s.checkFn
	s.mu.Unlock()
	if fn != nil {
		return fn(revision)
	}
	return syncedStatus(), nil
}

func syncedStatus() core.SyncStatus {
	return core.SyncStatus{State: core.SyncSynced, Revision: argoSHA, Reached: true, Health: core.Health{Status: core.HealthHealthy}}
}

func (s *fakeSync) Health(context.Context, core.Target) (core.Health, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks++
	if s.healthE != nil {
		return core.Health{}, s.healthE
	}
	if len(s.health) == 0 {
		return core.Health{Status: core.HealthHealthy}, nil
	}
	next := s.health[0]
	if len(s.health) > 1 {
		s.health = s.health[1:]
	}
	return next, nil
}

func (s *fakeSync) waitCalls() []waitCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]waitCall(nil), s.waits...)
}

type fakeGates struct {
	mu          sync.Mutex
	runs        []core.StagingRun
	phases      []core.GatePhase
	outcomes    map[core.GatePhase][]core.GateOutcome
	err         error
	reevaluated []core.Deployment
	rerun       *core.GateOutcome
	reErr       error
	store       *fakeStore
	evaluateFn  func()
	rerunFn     func()
}

func (g *fakeGates) Reevaluate(_ context.Context, d core.Deployment, phase core.GatePhase, leaseHolder string) (core.GateOutcome, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reevaluated = append(g.reevaluated, d)
	if err := g.record(d, leaseHolder); err != nil {
		return core.GateOutcome{}, err
	}
	if g.reErr != nil {
		return core.GateOutcome{}, g.reErr
	}
	outcome := core.GateOutcome{Status: core.GatePassed}
	if g.rerun != nil {
		outcome = *g.rerun
	}
	outcome.Phase = phase
	if g.outcomes == nil {
		g.outcomes = map[core.GatePhase][]core.GateOutcome{}
	}
	g.outcomes[phase] = []core.GateOutcome{outcome}
	if g.rerunFn != nil {
		g.rerunFn()
	}
	return outcome, nil
}

func (g *fakeGates) reevaluations() []core.Deployment {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]core.Deployment(nil), g.reevaluated...)
}

func (g *fakeGates) record(d core.Deployment, leaseHolder string) error {
	if g.evaluateFn != nil {
		g.evaluateFn()
	}
	return g.store.holdsLease(d.ID, leaseHolder)
}

func (g *fakeGates) Evaluate(_ context.Context, d core.Deployment, phase core.GatePhase, leaseHolder string) (core.GateOutcome, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.phases = append(g.phases, phase)
	if err := g.record(d, leaseHolder); err != nil {
		return core.GateOutcome{}, err
	}
	if g.err != nil {
		return core.GateOutcome{}, g.err
	}
	queue := g.outcomes[phase]
	if len(queue) == 0 {
		return core.GateOutcome{Phase: phase, Status: core.GatePassed}, nil
	}
	next := queue[0]
	if len(queue) > 1 {
		g.outcomes[phase] = queue[1:]
	}
	next.Phase = phase
	return next, nil
}

func (g *fakeGates) EvaluateStaging(ctx context.Context, d core.Deployment, run core.StagingRun, leaseHolder string) (core.GateOutcome, error) {
	g.mu.Lock()
	g.runs = append(g.runs, run)
	g.mu.Unlock()
	return g.Evaluate(ctx, d, core.GatePhaseStaging, leaseHolder)
}

func (g *fakeGates) set(phase core.GatePhase, outcomes ...core.GateOutcome) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.outcomes == nil {
		g.outcomes = map[core.GatePhase][]core.GateOutcome{}
	}
	g.outcomes[phase] = outcomes
}

func (g *fakeGates) evaluated() []core.GatePhase {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]core.GatePhase(nil), g.phases...)
}

type mirrorCall struct {
	trailers core.BlockTrailers
	commit   core.Commit
}

type fakeBlocks struct {
	store      *fakeStore
	mu         sync.Mutex
	blocked    *core.Block
	blockedErr error
	digest     core.Digest
	refs       []core.BlockRef
	content    []core.Block
	checked    int
	trailers   core.BlockTrailers
	trailerErr error
	mirrored   []mirrorCall
	markErr    error
	held       []core.BlockID
}

func (b *fakeBlocks) Blocked(_ context.Context, _ core.Target, commit core.Commit, digest core.Digest) (core.Block, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.checked++
	b.refs = append(b.refs, core.BlockRef{Digest: digest, CommitSHA: commit.SHA})
	if b.digest != "" {
		return core.Block{Target: target, Digest: b.digest, CreatedBy: "user:bob"}, digest == b.digest, nil
	}
	if b.blockedErr != nil {
		return core.Block{}, false, b.blockedErr
	}
	if b.blocked == nil {
		return core.Block{}, false, nil
	}
	return *b.blocked, true, nil
}

func (b *fakeBlocks) Holding(_ context.Context, _ core.Target, content core.Content) (core.Block, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, block := range b.content {
		if block.Holds(content) {
			return block, true, nil
		}
	}
	return core.Block{}, false, nil
}

func (b *fakeBlocks) MarkHeld(_ context.Context, id core.BlockID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.held = append(b.held, id)
	return nil
}

func (b *fakeBlocks) PendingTrailers(context.Context, core.Target) (core.BlockTrailers, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.trailers, b.trailerErr
}

func (b *fakeBlocks) MarkMirrored(_ context.Context, _ core.Target, trailers core.BlockTrailers, commit core.Commit, id core.DeploymentID, leaseHolder string) error {
	if err := b.store.holdsLease(id, leaseHolder); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mirrored = append(b.mirrored, mirrorCall{trailers: trailers, commit: commit})
	return b.markErr
}

func (b *fakeBlocks) checks() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.checked
}

type fakeNotifier struct {
	mu    sync.Mutex
	notes []core.Notification
}

func (n *fakeNotifier) Notify(_ context.Context, note core.Notification) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := note.Validate(); err != nil {
		panic(fmt.Sprintf("invalid notification %s: %v", note.Kind, err))
	}
	n.notes = append(n.notes, note)
}

func (n *fakeNotifier) kinds() []core.NotificationKind {
	n.mu.Lock()
	defer n.mu.Unlock()
	var kinds []core.NotificationKind
	for _, note := range n.notes {
		kinds = append(kinds, note.Kind)
	}
	return kinds
}

func (n *fakeNotifier) all() []core.Notification {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]core.Notification(nil), n.notes...)
}

type finished struct {
	app      string
	outcome  engine.Outcome
	duration time.Duration
}

type fakeMetrics struct {
	mu       sync.Mutex
	started  []string
	finished []finished
	retried  []core.FailureClass
	skipped  []string
}

func (m *fakeMetrics) CommitSkipped(app string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.skipped = append(m.skipped, app)
}

func (m *fakeMetrics) skippedApps() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.skipped...)
}

func (m *fakeMetrics) DeploymentRetried(_ string, class core.FailureClass) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retried = append(m.retried, class)
}

func (m *fakeMetrics) retries() []core.FailureClass {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]core.FailureClass(nil), m.retried...)
}

func (m *fakeMetrics) DeploymentStarted(app string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.started = append(m.started, app)
}

func (m *fakeMetrics) DeploymentFinished(app string, outcome engine.Outcome, duration time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finished = append(m.finished, finished{app: app, outcome: outcome, duration: duration})
}

func (m *fakeMetrics) outcomes() []engine.Outcome {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []engine.Outcome
	for _, f := range m.finished {
		out = append(out, f.outcome)
	}
	return out
}

func (m *fakeMetrics) startedApps() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.started...)
}

type fakePolicy struct {
	mu       sync.Mutex
	failures []engine.Failure
	action   engine.FailureAction
	err      error
	decide   func(f engine.Failure) engine.Decision
}

func (p *fakePolicy) Decide(ctx context.Context, f engine.Failure) (engine.Decision, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failures = append(p.failures, f)
	switch {
	case p.err != nil:
		return engine.Decision{}, p.err
	case p.decide != nil:
		return p.decide(f), nil
	case p.action != "":
		return engine.Decision{Action: p.action}, nil
	default:
		return engine.FailPolicy{}.Decide(ctx, f)
	}
}

func (p *fakePolicy) decided() []engine.Failure {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]engine.Failure(nil), p.failures...)
}

type harness struct {
	clock    *clocktest.Clock
	store    *fakeStore
	resolver *fakeResolver
	pins     *fakePins
	sync     *fakeSync
	gates    *fakeGates
	blocks   *fakeBlocks
	notifier *fakeNotifier
	metrics  *fakeMetrics
	policy   *fakePolicy
	stager   *fakeStager
	lock     *fakeStagingLock
	apps     map[core.Target]time.Duration
	staged   map[core.Target]engine.StagingSettings
	options  engine.Options
}

func newHarness() *harness {
	c := clocktest.New(epoch)
	st := newFakeStore(c)
	return &harness{
		clock:    c,
		store:    st,
		resolver: &fakeResolver{},
		pins:     &fakePins{},
		sync:     &fakeSync{},
		gates:    &fakeGates{store: st},
		blocks:   &fakeBlocks{store: st},
		notifier: &fakeNotifier{},
		metrics:  &fakeMetrics{},
		policy:   &fakePolicy{},
		stager:   &fakeStager{ready: true},
		apps:     map[core.Target]time.Duration{target: syncTimeout},
		staged:   map[core.Target]engine.StagingSettings{},
	}
}

func (h *harness) engine(t *testing.T) *engine.Engine {
	t.Helper()
	opts := h.options
	opts.Store = h.store
	opts.Resolver = h.resolver
	opts.Pins = h.pins
	opts.Sync = h.sync
	opts.Gates = h.gates
	opts.Blocks = h.blocks
	opts.Notifier = h.notifier
	opts.Metrics = h.metrics
	opts.Policy = h.policy
	apps := maps.Clone(h.apps)
	opts.SyncTimeout = func(t core.Target) (time.Duration, bool) {
		d, ok := apps[t]
		return d, ok
	}
	staged := maps.Clone(h.staged)
	opts.Staging = func(t core.Target) engine.StagingSettings { return staged[t] }
	opts.Stager = h.stager
	if h.lock == nil {
		h.lock = &fakeStagingLock{store: h.store}
	}
	opts.StagingLock = h.lock
	opts.Now = h.clock.Now
	e, err := engine.New(opts)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	return e
}

func (h *harness) run(t *testing.T, ctx context.Context, id core.DeploymentID, superseded ...core.DeploymentID) (engine.Result, error) {
	t.Helper()
	return h.engine(t).Handle(ctx, engine.Claim{Deployment: h.store.deployment(id), Attempt: 1, Superseded: superseded, LeaseHolder: worker})
}

func deploy() core.Deployment {
	return core.Deployment{
		Target:      target,
		Kind:        core.KindDeploy,
		Source:      core.SourceWebhook,
		RequestedBy: "octocat",
		Commit:      core.Commit{Repository: "example-user/blog", SHA: appSHA},
		Image:       core.ImageRef{Repository: "ghcr.io/example-user/blog", Tag: appSHA},
	}
}

func in(state core.State, d core.Deployment) core.Deployment {
	d.State = state
	if state != core.StateQueued && state != core.StateResolving && d.Digest == "" {
		d.Digest = digestNew
	}
	if state == core.StateSyncing || state == core.StateVerifying {
		d.PinCommitSHA = pinSHA
		d.GitOpsRepository = gitopsRepo
	}
	return d
}

func failedGate(name, message string) core.GateOutcome {
	return core.GateOutcome{Status: core.GateFailed, Results: []core.GateResult{
		{Name: "ok", Status: core.GatePassed},
		{Name: name, Status: core.GateFailed, Message: message},
	}}
}

func pending() core.GateOutcome {
	return core.GateOutcome{Status: core.GatePending}
}

type fakeRollbacks struct {
	store *fakeStore

	mu        sync.Mutex
	enabled   bool
	plan      engine.RollbackPlan
	cancelled []core.DeploymentID
	err       error
	requests  []engine.AutoRollbackRequest
	asked     []core.Target
}

func (r *fakeRollbacks) Enabled(t core.Target) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, t)
	return r.enabled
}

func (r *fakeRollbacks) FailAndRollBack(ctx context.Context, req engine.AutoRollbackRequest) (engine.AutoRollbackResult, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	plan, cancelled, err := r.plan, r.cancelled, r.err
	r.mu.Unlock()
	if err != nil {
		return engine.AutoRollbackResult{}, err
	}
	if plan.Rollback != nil {
		rb := r.store.add(*plan.Rollback)
		plan.Rollback = &rb
	}
	t, err := req.Fail(plan)
	if err != nil {
		return engine.AutoRollbackResult{}, err
	}
	failed, err := r.store.Transition(ctx, t)
	if err != nil {
		return engine.AutoRollbackResult{}, err
	}
	return engine.AutoRollbackResult{Plan: plan, Failed: failed, Cancelled: cancelled}, nil
}

func (r *fakeRollbacks) received() []engine.AutoRollbackRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]engine.AutoRollbackRequest(nil), r.requests...)
}

type fakeStager struct {
	mu        sync.Mutex
	onReady   func()
	missing   bool
	ready     bool
	detail    string
	stageErr  error
	readyErr  error
	staged    []core.StagingRun
	unstaged  []core.StagingRun
	files     []engine.StagedFile
	listed    []core.StagingLocation
	liveErr   error
	removed   []engine.StagedFile
	removeErr error
}

var stagingLocation = core.StagingLocation{Repository: gitopsRepo, Branch: "doorstep-staging"}

func (s *fakeStager) Location(core.Deployment) (core.StagingLocation, error) {
	return stagingLocation, nil
}

func (s *fakeStager) Stage(_ context.Context, d core.Deployment, run core.StagingRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case d.Promoted() && (d.ContentVersion == "" || d.Digest != ""):
		return errors.New("staged a promoted app without its content version")
	case !d.Promoted() && d.Digest == "":
		return errors.New("staged without a digest")
	}
	s.staged = append(s.staged, run)
	return s.stageErr
}

func (s *fakeStager) Unstage(_ context.Context, _ core.Deployment, run core.StagingRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unstaged = append(s.unstaged, run)
	return nil
}

func (s *fakeStager) Ready(context.Context, core.Deployment, core.StagingRun) (engine.StagingStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.onReady != nil {
		s.onReady()
	}
	exists := len(s.staged) > 0 && !s.missing
	return engine.StagingStatus{Exists: exists, Ready: exists && s.ready, Detail: s.detail}, s.readyErr
}

func (s *fakeStager) Live(_ context.Context, recorded []core.StagingLocation) ([]engine.StagedFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listed = slices.Clone(recorded)
	return slices.Clone(s.files), s.liveErr
}

func (s *fakeStager) Remove(_ context.Context, f engine.StagedFile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.removeErr != nil {
		return s.removeErr
	}
	s.removed = append(s.removed, f)
	return nil
}

func (s *fakeStager) setReady(ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ready = ready
}

func (s *fakeStager) calls() (staged, unstaged []core.StagingRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.staged), slices.Clone(s.unstaged)
}

func (s *fakeStager) removals() []engine.StagedFile {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.removed)
}

type fakeStagingLock struct {
	store *fakeStore

	mu       sync.Mutex
	frozen   bool
	held     map[core.DeploymentID]bool
	releases int
}

func (l *fakeStagingLock) Held(_ context.Context, id core.DeploymentID) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held[id], nil
}

func (l *fakeStagingLock) Release(ctx context.Context, d core.Deployment, t engine.Transition) (core.Deployment, bool, error) {
	l.mu.Lock()
	l.releases++
	if l.held == nil {
		l.held = map[core.DeploymentID]bool{}
	}
	l.held[d.ID] = true
	frozen := l.frozen
	l.mu.Unlock()
	if frozen {
		return d, false, nil
	}
	released, err := l.store.Transition(ctx, t)
	return released, err == nil, err
}

func (l *fakeStagingLock) freeze(frozen bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.frozen = frozen
}
