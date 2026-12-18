package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const (
	GitHubSinkName = "github:deployments"

	githubTask             = "deploy"
	defaultCacheSize       = 1024
	permissionWarnInterval = time.Hour
	reportTimeout          = 10 * time.Second
	permissionHint         = "grant the GitHub App 'Deployments: Read and write' on the repository, or set apps[].source.deployments: false; see docs/install.md"
)

var errNoGitHubDeployment = errors.New("no github deployment to update")

type RepoClients interface {
	RepoClient(ctx context.Context, owner, repo string, permissions github.Permissions) (*github.Client, error)
}

type GitHubReports interface {
	MarkGitHubReported(ctx context.Context, id core.DeploymentID) error
	SucceededSince(ctx context.Context, id core.DeploymentID) (bool, error)
}

type GitHubOptions struct {
	Repos     RepoClients
	Reports   GitHubReports
	Apps      map[string]bool
	Links     Links
	Logger    *slog.Logger
	Now       func() time.Time
	CacheSize int
}

type GitHub struct {
	repos     RepoClients
	reports   GitHubReports
	apps      map[string]bool
	links     Links
	logger    *slog.Logger
	now       func() time.Time
	cacheSize int

	warnings *accessWarnings

	mu  sync.Mutex
	ids map[string]int64
}

type githubPayload struct {
	DoorstepDeploymentID     int64  `json:"doorstep_deployment_id"`
	DoorstepDeploymentNumber int64  `json:"doorstep_deployment_number,omitempty"`
	Kind                     string `json:"kind"`
	RollbackOfID             *int64 `json:"rollback_of_id,omitempty"`
	RollbackOfNumber         int64  `json:"rollback_of_number,omitempty"`
}

func NewGitHub(opts GitHubOptions) (*GitHub, error) {
	if opts.Repos == nil {
		return nil, errors.New("notify: github sink needs a repository client source")
	}
	g := &GitHub{
		repos:     opts.Repos,
		reports:   opts.Reports,
		apps:      make(map[string]bool, len(opts.Apps)),
		links:     opts.Links,
		logger:    opts.Logger,
		now:       opts.Now,
		cacheSize: opts.CacheSize,
		ids:       make(map[string]int64),
	}
	for app, enabled := range opts.Apps {
		g.apps[app] = enabled
	}
	if g.logger == nil {
		g.logger = slog.New(slog.DiscardHandler)
	}
	if g.now == nil {
		g.now = time.Now
	}
	if g.cacheSize <= 0 {
		g.cacheSize = defaultCacheSize
	}
	g.warnings = newAccessWarnings(g.logger, g.now, "cannot report deployments to github", permissionHint)
	return g, nil
}

func (g *GitHub) Name() string { return GitHubSinkName }

func (g *GitHub) Type() string { return TypeGitHub }

func (g *GitHub) Accepts(n core.Notification) bool {
	if _, ok := githubState(n.Kind); !ok || !g.apps[n.Target.App] || n.Deployment == nil || n.Deployment.ID == 0 {
		return false
	}
	if n.Deployment.Commit.Validate() != nil {
		return false
	}
	_, _, ok := github.SplitRepository(n.Deployment.Commit.Repository)
	return ok
}

func (g *GitHub) Prepare(n core.Notification) Delivery {
	return func(ctx context.Context) error {
		err := g.report(ctx, n)
		if isTerminal(n.Kind) && settled(err) {
			g.markReported(ctx, n.Deployment.ID)
		}
		return err
	}
}

func (g *GitHub) Apps() []string {
	var apps []string
	for app, enabled := range g.apps {
		if enabled {
			apps = append(apps, app)
		}
	}
	slices.Sort(apps)
	return apps
}

func (g *GitHub) ReportEnded(ctx context.Context, ended []core.Deployment) (posted, failed int) {
	for _, d := range ended {
		if ctx.Err() != nil {
			break
		}
		n, ok := endedNotification(d)
		if !ok {
			continue
		}
		if !g.Accepts(n) {
			g.markReported(ctx, d.ID)
			continue
		}
		sent, err := g.finishEnded(ctx, n)
		if settled(err) {
			g.markReported(ctx, d.ID)
		}
		switch {
		case sent:
			posted++
		case err != nil:
			failed++
			g.logger.DebugContext(ctx, "cannot report an ended deployment to github",
				slog.Int64("deployment_id", int64(d.ID)),
				slog.String("app", d.Target.App),
				slog.Any("error", err),
			)
		}
	}
	return posted, failed
}

func (g *GitHub) finishEnded(ctx context.Context, n core.Notification) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	state, _ := githubState(n.Kind)
	d := n.Deployment
	ref, err := g.locate(ctx, n)
	if err != nil {
		return false, err
	}
	defer g.forget(ref.key)
	client, owner, repo, repository := ref.client, ref.owner, ref.repo, ref.repository
	id, found, err := g.existingDeployment(ctx, client, owner, repo, ref.key, n)
	if err != nil {
		return false, g.warnings.classify(ctx, repository, err)
	}
	if !found {
		return false, nil
	}
	latest, err := client.LatestDeploymentStatus(ctx, owner, repo, id)
	if err != nil {
		return false, g.warnings.classify(ctx, repository, err)
	}
	if latest.Terminal() {
		return false, nil
	}
	req := g.statusRequest(n, state)
	if state == github.DeploymentSuccess && g.reports != nil {
		replaced, err := g.reports.SucceededSince(ctx, d.ID)
		if err != nil {
			return false, err
		}
		if replaced {
			req.State, req.AutoInactive = github.DeploymentInactive, false
		}
	}
	if err := client.CreateDeploymentStatus(ctx, owner, repo, id, req); err != nil {
		return false, g.warnings.classify(ctx, repository, err)
	}
	return true, nil
}

func (g *GitHub) markReported(ctx context.Context, id core.DeploymentID) {
	if g.reports == nil {
		return
	}
	if err := g.reports.MarkGitHubReported(ctx, id); err != nil {
		g.logger.WarnContext(ctx, "cannot record that a deployment was reported to github",
			slog.Int64("deployment_id", int64(id)),
			slog.Any("error", err),
		)
	}
}

func settled(err error) bool {
	_, refused := errors.AsType[permanentError](err)
	return err == nil || refused
}

func endedNotification(d core.Deployment) (core.Notification, bool) {
	var kind core.NotificationKind
	switch d.State {
	case core.StateSucceeded:
		kind = core.NotificationDeploySucceeded
		if d.Kind == core.KindRollback {
			kind = core.NotificationDeployRolledBack
		}
	case core.StateFailed:
		kind = core.NotificationDeployFailed
	case core.StateCancelled:
		kind = core.NotificationDeployCancelled
	case core.StateSuperseded:
		kind = core.NotificationDeploySuperseded
	case core.StateSkipped:
		kind = core.NotificationDeploySkipped
	case core.StateQueued, core.StateResolving, core.StateStaging, core.StatePinning, core.StateSyncing, core.StateVerifying:
		return core.Notification{}, false
	default:
		return core.Notification{}, false
	}
	return core.Notification{Kind: kind, Target: d.Target, Deployment: &d}, true
}

func (g *GitHub) report(ctx context.Context, n core.Notification) error {
	state, ok := githubState(n.Kind)
	if !ok {
		return nil
	}
	ref, err := g.locate(ctx, n)
	if err != nil {
		return err
	}
	client, owner, repo, repository, key := ref.client, ref.owner, ref.repo, ref.repository, ref.key
	id, err := g.deploymentID(ctx, client, owner, repo, key, n)
	if errors.Is(err, errNoGitHubDeployment) {
		return nil
	}
	if err != nil {
		return g.warnings.classify(ctx, repository, err)
	}
	err = client.CreateDeploymentStatus(ctx, owner, repo, id, g.statusRequest(n, state))
	if err != nil || isTerminal(n.Kind) {
		g.forget(key)
	}
	if err != nil {
		return g.warnings.classify(ctx, repository, err)
	}
	return nil
}

type located struct {
	client     *github.Client
	owner      string
	repo       string
	repository string
	key        string
}

func (g *GitHub) locate(ctx context.Context, n core.Notification) (located, error) {
	repository := n.Deployment.Commit.Repository
	owner, repo, ok := github.SplitRepository(repository)
	if !ok {
		return located{}, permanent(fmt.Errorf("%w: %q", github.ErrInvalidRepository, repository))
	}
	client, err := g.repos.RepoClient(ctx, owner, repo, github.WriteDeployments)
	if err != nil {
		return located{}, g.warnings.classify(ctx, repository, err)
	}
	return located{client: client, owner: owner, repo: repo, repository: repository, key: cacheKey(repository, n.Deployment.ID)}, nil
}

func (g *GitHub) statusRequest(n core.Notification, state github.DeploymentState) github.DeploymentStatusRequest {
	return github.DeploymentStatusRequest{
		State:        state,
		Description:  statusDescription(n),
		LogURL:       g.links.deployment(n.Deployment),
		AutoInactive: true,
	}
}

func (g *GitHub) existingDeployment(ctx context.Context, client *github.Client, owner, repo, key string, n core.Notification) (int64, bool, error) {
	if id, ok := g.cached(key); ok {
		return id, true, nil
	}
	d := n.Deployment
	existing, err := client.ListDeployments(ctx, owner, repo, github.DeploymentFilter{
		SHA:         d.Commit.SHA,
		Environment: n.Target.App,
		Task:        githubTask,
	})
	if err != nil {
		return 0, false, err
	}
	for _, e := range existing {
		var payload githubPayload
		if json.Unmarshal(e.Payload, &payload) == nil && payload.DoorstepDeploymentID == int64(d.ID) {
			g.remember(key, e.ID)
			return e.ID, true, nil
		}
	}
	return 0, false, nil
}

func (g *GitHub) deploymentID(ctx context.Context, client *github.Client, owner, repo, key string, n core.Notification) (int64, error) {
	id, found, err := g.existingDeployment(ctx, client, owner, repo, key, n)
	if err != nil || found {
		return id, err
	}
	d := n.Deployment
	if n.Kind == core.NotificationDeploySkipped {
		return 0, errNoGitHubDeployment
	}
	payload := githubPayload{DoorstepDeploymentID: int64(d.ID), DoorstepDeploymentNumber: int64(d.Number), Kind: string(d.Kind)}
	if of, ok := rollbackOf(n); ok {
		payload.RollbackOfID = new(int64(of.ID))
		payload.RollbackOfNumber = int64(of.Number)
	}
	created, err := client.CreateDeployment(ctx, owner, repo, github.DeploymentRequest{
		Ref:         d.Commit.SHA,
		Environment: n.Target.App,
		Task:        githubTask,
		Description: deploymentDescription(n),
		Payload:     payload,
	})
	if err != nil {
		return 0, err
	}
	g.remember(key, created.ID)
	return created.ID, nil
}

func classifyGitHubError(err error, denied func(error)) error {
	switch {
	case isRateLimited(err):
		return err
	case errors.Is(err, github.ErrNotInstalled), errors.Is(err, github.ErrInstallationSuspended),
		hasAPIStatus(err, http.StatusForbidden), hasAPIStatus(err, http.StatusNotFound):
		denied(err)
		return reported(permanent(err))
	case errors.Is(err, github.ErrInvalidRepository), errors.Is(err, github.ErrInvalidCommitSHA),
		hasAPIStatus(err, http.StatusUnprocessableEntity), hasAPIStatus(err, http.StatusConflict):
		return permanent(err)
	default:
		return err
	}
}

type accessWarnings struct {
	logger  *slog.Logger
	now     func() time.Time
	message string
	hint    string

	mu     sync.Mutex
	warned map[string]time.Time
}

func newAccessWarnings(logger *slog.Logger, now func() time.Time, message, hint string) *accessWarnings {
	return &accessWarnings{logger: logger, now: now, message: message, hint: hint, warned: make(map[string]time.Time)}
}

func (w *accessWarnings) classify(ctx context.Context, repository string, err error) error {
	return classifyGitHubError(err, func(err error) {
		if w.allow(repository) {
			w.logger.WarnContext(ctx, w.message,
				slog.String("repository", repository),
				slog.String("hint", w.hint),
				slog.Any("error", err),
			)
		}
	})
}

func (w *accessWarnings) allow(repository string) bool {
	key := strings.ToLower(repository)
	now := w.now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if last, seen := w.warned[key]; seen && now.Sub(last) < permissionWarnInterval {
		return false
	}
	w.warned[key] = now
	return true
}

func (g *GitHub) cached(key string) (int64, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	id, ok := g.ids[key]
	return id, ok
}

func (g *GitHub) remember(key string, id int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.ids[key]; !ok && len(g.ids) >= g.cacheSize {
		for evict := range g.ids {
			delete(g.ids, evict)
			break
		}
	}
	g.ids[key] = id
}

func (g *GitHub) forget(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.ids, key)
}

func cacheKey(repository string, id core.DeploymentID) string {
	return fmt.Sprintf("%s#%d", strings.ToLower(repository), id)
}

func hasAPIStatus(err error, status int) bool {
	apiErr, ok := errors.AsType[*github.APIError](err)
	return ok && apiErr.StatusCode == status
}

func githubState(kind core.NotificationKind) (github.DeploymentState, bool) {
	switch kind {
	case core.NotificationDeployQueued:
		return github.DeploymentQueued, true
	case core.NotificationDeployStarted:
		return github.DeploymentInProgress, true
	case core.NotificationDeploySucceeded, core.NotificationDeployRolledBack:
		return github.DeploymentSuccess, true
	case core.NotificationDeployFailed:
		return github.DeploymentFailure, true
	case core.NotificationDeployCancelled, core.NotificationDeploySuperseded, core.NotificationDeploySkipped:
		return github.DeploymentInactive, true
	case core.NotificationDeployRetrying, core.NotificationLockChanged, core.NotificationLockReminder, core.NotificationMergeMisplaced:
		return "", false
	}
	return "", false
}

func isTerminal(kind core.NotificationKind) bool {
	switch kind {
	case core.NotificationDeploySucceeded, core.NotificationDeployRolledBack, core.NotificationDeployFailed,
		core.NotificationDeployCancelled, core.NotificationDeploySuperseded, core.NotificationDeploySkipped:
		return true
	case core.NotificationDeployQueued, core.NotificationDeployStarted, core.NotificationDeployRetrying, core.NotificationLockChanged, core.NotificationLockReminder, core.NotificationMergeMisplaced:
		return false
	}
	return false
}

func deploymentDescription(n core.Notification) string {
	if of, ok := rollbackOf(n); ok {
		return "Rollback of " + of.Number.Ref()
	}
	return "doorstep " + deploymentNoun(n.Deployment)
}

func statusDescription(n core.Notification) string {
	d := n.Deployment
	switch n.Kind {
	case core.NotificationDeployQueued:
		return "Queued"
	case core.NotificationDeployStarted:
		if d.Kind == core.KindRollback {
			return "Rolling back"
		}
		return "Deploying"
	case core.NotificationDeploySucceeded:
		return "Deployed"
	case core.NotificationDeployRolledBack:
		if of, ok := rollbackOf(n); ok {
			return "Rolled back " + of.Number.Ref()
		}
		return "Rolled back"
	case core.NotificationDeployFailed:
		if d.Kind == core.KindRollback {
			return "Rollback failed"
		}
		return "Failed"
	case core.NotificationDeployCancelled:
		return "Cancelled"
	case core.NotificationDeploySuperseded:
		if d.SupersededByNumber != 0 {
			return "Superseded by " + d.SupersededByNumber.Ref()
		}
		return "Superseded"
	case core.NotificationDeploySkipped:
		return "Skipped: no code changes"
	case core.NotificationDeployRetrying, core.NotificationLockChanged, core.NotificationLockReminder, core.NotificationMergeMisplaced:
		return ""
	}
	return ""
}
