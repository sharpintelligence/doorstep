package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const (
	GateStatusSinkName       = "github:statuses"
	GateStatusContextPrefix  = core.StatusContextPrefix
	DefaultGateStatusPending = 1024

	maxStatusDescriptionRunes = 140
	gateStatusPermissionHint  = "grant the GitHub App 'Commit statuses: Read and write' on the repository, or set apps[].source.statuses: false; see docs/install.md"
)

type GateStatusApp struct {
	Messages bool
}

type GateResults interface {
	ListGateResults(ctx context.Context, id core.DeploymentID) ([]core.GateResult, error)
	MarkGatePosted(ctx context.Context, id core.DeploymentID, gate string, status core.GateStatus, outcome core.GatePostOutcome) error
}

type GateStatusOptions struct {
	Repos      RepoClients
	Results    GateResults
	Apps       map[string]GateStatusApp
	Links      Links
	Logger     *slog.Logger
	Observer   Observer
	Retry      Policy
	Now        func() time.Time
	MaxPending int
}

type GateStatuses struct {
	repos      RepoClients
	results    GateResults
	apps       map[string]GateStatusApp
	links      Links
	logger     *slog.Logger
	observer   Observer
	retry      Policy
	maxPending int
	warnings   *warnThrottle

	runCtx context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu           sync.Mutex
	wake         *sync.Cond
	latest       map[statusKey]gateStatus
	order        []statusKey
	settled      map[core.DeploymentID]string
	settledOrder []core.DeploymentID
	closed       bool
}

type statusKey struct {
	repository string
	sha        string
	context    string
}

type gateStatus struct {
	owner      string
	repo       string
	repository string
	sha        string
	app        string
	deployment core.DeploymentID
	gate       string
	status     core.GateStatus
	request    github.CommitStatusRequest
}

func NewGateStatuses(opts GateStatusOptions) (*GateStatuses, error) {
	if opts.Repos == nil {
		return nil, errors.New("notify: github commit statuses need a repository client source")
	}
	if opts.Results == nil {
		return nil, errors.New("notify: github commit statuses need the gate results")
	}
	g := &GateStatuses{
		repos:      opts.Repos,
		results:    opts.Results,
		apps:       make(map[string]GateStatusApp, len(opts.Apps)),
		links:      opts.Links,
		logger:     opts.Logger,
		observer:   opts.Observer,
		retry:      opts.Retry.withDefaults(),
		maxPending: opts.MaxPending,
		done:       make(chan struct{}),
		latest:     make(map[statusKey]gateStatus),
		settled:    make(map[core.DeploymentID]string),
	}
	for app, settings := range opts.Apps {
		g.apps[app] = settings
	}
	if g.logger == nil {
		g.logger = slog.New(slog.DiscardHandler)
	}
	if g.observer == nil {
		g.observer = nopObserver{}
	}
	if g.maxPending <= 0 {
		g.maxPending = DefaultGateStatusPending
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	g.warnings = newWarnThrottle(permissionWarnInterval, now)
	g.wake = sync.NewCond(&g.mu)
	g.runCtx, g.cancel = context.WithCancel(context.Background())
	go g.run()
	return g, nil
}

func (g *GateStatuses) GateRecorded(ctx context.Context, d core.Deployment, r core.GateResult) error {
	if st, ok := g.resultStatus(d, r); ok {
		g.enqueue(ctx, st)
	}
	return nil
}

func (g *GateStatuses) resultStatus(d core.Deployment, r core.GateResult) (gateStatus, bool) {
	state, ok := commitStatusState(r.Status)
	if !ok {
		return gateStatus{}, false
	}
	description := fixedGateDescription(r.Status)
	if message := strings.TrimSpace(r.Message); g.apps[d.Target.App].Messages && message != "" && r.Status != core.GateNotEvaluated {
		description = message
	}
	return g.status(d, r, state, description)
}

func (g *GateStatuses) Notify(ctx context.Context, n core.Notification) {
	d := n.Deployment
	if d == nil {
		return
	}
	ending, ok := endedAs(n.Kind)
	if !ok {
		return
	}
	if _, enabled := g.apps[d.Target.App]; !enabled {
		return
	}
	description := g.settle(*d, ending)
	results, err := g.results.ListGateResults(ctx, d.ID)
	if err != nil {
		g.logger.WarnContext(ctx, "cannot settle pending gate commit statuses",
			slog.String("sink", GateStatusSinkName),
			slog.String("app", d.Target.App),
			slog.Int64("deployment_id", int64(d.ID)),
			slog.Any("error", err),
		)
		return
	}
	g.settlePending(ctx, *d, results, description)
}

func (g *GateStatuses) SettleEnded(ctx context.Context, ended []core.PendingGates) int {
	posted := 0
	for _, e := range ended {
		if ctx.Err() != nil {
			break
		}
		d := e.Deployment
		if _, enabled := g.apps[d.Target.App]; !enabled || !d.State.Terminal() {
			continue
		}
		for _, r := range e.Results {
			if r.Status.Terminal() && r.Status != core.GateNotEvaluated {
				if st, ok := g.resultStatus(d, r); ok && g.enqueue(ctx, st) {
					posted++
				}
			}
		}
		if d.State.SettlesGates() {
			posted += g.settlePending(ctx, d, e.Results, g.settle(d, string(d.State)))
		}
	}
	return posted
}

func (g *GateStatuses) settlePending(ctx context.Context, d core.Deployment, results []core.GateResult, description string) int {
	settled := 0
	for _, r := range results {
		if r.Status != core.GatePending && r.Status != core.GateNotEvaluated {
			continue
		}
		if st, ok := g.status(d, r, github.CommitStatusError, description); ok && g.enqueue(ctx, st) {
			settled++
		}
	}
	return settled
}

func (g *GateStatuses) settle(d core.Deployment, ending string) string {
	description := "Not evaluated: deployment " + ending
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, seen := g.settled[d.ID]; !seen {
		if len(g.settledOrder) >= g.maxPending {
			delete(g.settled, g.settledOrder[0])
			g.settledOrder = g.settledOrder[1:]
		}
		g.settledOrder = append(g.settledOrder, d.ID)
	}
	g.settled[d.ID] = gateStatusDescription(d, description)
	return description
}

func (g *GateStatuses) status(d core.Deployment, r core.GateResult, state github.CommitStatusState, description string) (gateStatus, bool) {
	if _, enabled := g.apps[d.Target.App]; !enabled || d.Commit.Validate() != nil || !r.Phase.Valid() || strings.TrimSpace(r.Name) == "" {
		return gateStatus{}, false
	}
	owner, repo, ok := github.SplitRepository(d.Commit.Repository)
	if !ok {
		return gateStatus{}, false
	}
	return gateStatus{
		owner:      owner,
		repo:       repo,
		repository: d.Commit.Repository,
		sha:        d.Commit.SHA,
		app:        d.Target.App,
		deployment: d.ID,
		gate:       r.Name,
		status:     r.Status,
		request: github.CommitStatusRequest{
			State:       state,
			Context:     GateStatusContext(d.Target.App, r.Phase, r.Name),
			Description: gateStatusDescription(d, description),
			TargetURL:   g.links.deployment(&d),
		},
	}, true
}

func (g *GateStatuses) enqueue(ctx context.Context, st gateStatus) bool {
	key := statusKey{repository: strings.ToLower(st.repository), sha: st.sha, context: st.request.Context}
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		g.drop(ctx, st, "mirror is closed")
		return false
	}
	if description, settled := g.settled[st.deployment]; settled && (st.request.State == github.CommitStatusPending || st.request.State == github.CommitStatusError) {
		st.request.State = github.CommitStatusError
		st.request.Description = description
	}
	queued, isQueued := g.latest[key]
	if isQueued && queued.deployment > st.deployment {
		g.mu.Unlock()
		return false
	}
	if !isQueued {
		if len(g.order) >= g.maxPending {
			g.mu.Unlock()
			g.drop(ctx, st, "queue is full")
			return false
		}
		g.order = append(g.order, key)
	}
	g.latest[key] = st
	g.wake.Signal()
	g.mu.Unlock()
	return true
}

func (g *GateStatuses) Close(ctx context.Context) error {
	g.mu.Lock()
	g.closed = true
	g.wake.Broadcast()
	g.mu.Unlock()

	select {
	case <-g.done:
		g.cancel()
		return nil
	case <-ctx.Done():
		g.cancel()
		<-g.done
		return fmt.Errorf("gate commit statuses were not drained before the deadline: %w", ctx.Err())
	}
}

func (g *GateStatuses) run() {
	defer close(g.done)
	for {
		st, ok := g.next()
		if !ok {
			return
		}
		if g.runCtx.Err() != nil {
			g.drop(g.runCtx, st, "mirror stopped before delivery")
			continue
		}
		g.deliver(g.runCtx, st)
	}
}

func (g *GateStatuses) next() (gateStatus, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for len(g.order) == 0 && !g.closed {
		g.wake.Wait()
	}
	if len(g.order) == 0 {
		return gateStatus{}, false
	}
	key := g.order[0]
	g.order = g.order[1:]
	st := g.latest[key]
	delete(g.latest, key)
	return st, true
}

func (g *GateStatuses) deliver(ctx context.Context, st gateStatus) {
	attempts, err := g.retry.Do(ctx, func(ctx context.Context) error { return g.send(ctx, st) })
	attrs := append(gateStatusAttrs(st), slog.Int("attempts", attempts))
	if err == nil {
		g.observer.Delivered(TypeGitHub, ResultSent)
		g.logger.LogAttrs(ctx, slog.LevelDebug, "gate commit status sent", attrs...)
		g.markPosted(ctx, st, core.GatePostAccepted, attrs)
		return
	}
	if _, refused := errors.AsType[permanentError](err); refused {
		g.markPosted(ctx, st, core.GatePostRefused, attrs)
	}
	g.observer.Delivered(TypeGitHub, ResultFailed)
	level := slog.LevelWarn
	if isReported(err) {
		level = slog.LevelDebug
	}
	g.logger.LogAttrs(ctx, level, "gate commit status failed", append(attrs, slog.Any("error", err))...)
}

func (g *GateStatuses) markPosted(ctx context.Context, st gateStatus, outcome core.GatePostOutcome, attrs []slog.Attr) {
	if err := g.results.MarkGatePosted(ctx, st.deployment, st.gate, st.status, outcome); err != nil {
		g.logger.LogAttrs(ctx, slog.LevelWarn, "cannot record a posted gate commit status", append(attrs, slog.Any("error", err))...)
	}
}

func (g *GateStatuses) send(ctx context.Context, st gateStatus) error {
	client, err := g.repos.RepoClient(ctx, st.owner, st.repo)
	if err != nil {
		return g.classify(ctx, st.repository, err)
	}
	if err := client.CreateCommitStatus(ctx, st.owner, st.repo, st.sha, st.request); err != nil {
		return g.classify(ctx, st.repository, err)
	}
	return nil
}

func (g *GateStatuses) classify(ctx context.Context, repository string, err error) error {
	return classifyGitHubError(err, func(err error) {
		if g.warnings.allow(repository) {
			g.logger.WarnContext(ctx, "cannot mirror gates to github",
				slog.String("repository", repository),
				slog.String("hint", gateStatusPermissionHint),
				slog.Any("error", err),
			)
		}
	})
}

func (g *GateStatuses) drop(ctx context.Context, st gateStatus, reason string) {
	g.observer.Delivered(TypeGitHub, ResultDropped)
	g.logger.LogAttrs(ctx, slog.LevelWarn, "gate commit status dropped", append(gateStatusAttrs(st), slog.String("reason", reason))...)
}

func gateStatusAttrs(st gateStatus) []slog.Attr {
	return []slog.Attr{
		slog.String("sink", GateStatusSinkName),
		slog.String("app", st.app),
		slog.Int64("deployment_id", int64(st.deployment)),
		slog.String("repository", st.repository),
		slog.String("sha", st.sha),
		slog.String("context", st.request.Context),
		slog.String("state", string(st.request.State)),
	}
}

func (g *GateStatuses) Apps() []string {
	apps := make([]string, 0, len(g.apps))
	for app := range g.apps {
		apps = append(apps, app)
	}
	slices.Sort(apps)
	return apps
}

func GateStatusContext(app string, phase core.GatePhase, gate string) string {
	return GateStatusContextPrefix + app + "/" + string(phase) + "/" + gate
}

func commitStatusState(status core.GateStatus) (github.CommitStatusState, bool) {
	switch status {
	case core.GatePending:
		return github.CommitStatusPending, true
	case core.GatePassed, core.GateSkipped:
		return github.CommitStatusSuccess, true
	case core.GateFailed:
		return github.CommitStatusFailure, true
	case core.GateNotEvaluated:
		return github.CommitStatusError, true
	}
	return "", false
}

func gateStatusDescription(d core.Deployment, description string) string {
	if d.Kind == core.KindRollback {
		description = "Rollback " + d.Number.Ref() + ": " + description
	}
	if utf8.RuneCountInString(description) <= maxStatusDescriptionRunes {
		return description
	}
	return string([]rune(description)[:maxStatusDescriptionRunes-1]) + "…"
}

func endedAs(kind core.NotificationKind) (string, bool) {
	switch kind {
	case core.NotificationDeployFailed:
		return "failed", true
	case core.NotificationDeployCancelled:
		return "cancelled", true
	case core.NotificationDeploySuperseded:
		return "superseded", true
	case core.NotificationDeploySkipped:
		return "skipped", true
	case core.NotificationDeploySucceeded, core.NotificationDeployRolledBack, core.NotificationDeployQueued,
		core.NotificationDeployStarted, core.NotificationDeployRetrying, core.NotificationLockChanged, core.NotificationLockReminder:
		return "", false
	}
	return "", false
}

func fixedGateDescription(status core.GateStatus) string {
	switch status {
	case core.GatePending:
		return "Gate pending"
	case core.GatePassed:
		return "Gate passed"
	case core.GateSkipped:
		return "Gate skipped"
	case core.GateFailed:
		return "Gate failed"
	case core.GateNotEvaluated:
		return "Not evaluated"
	}
	return string(status)
}
