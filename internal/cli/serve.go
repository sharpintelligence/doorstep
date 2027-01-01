package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/sharpintelligence/doorstep/internal/api"
	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/auth"
	"github.com/sharpintelligence/doorstep/internal/buildinfo"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/delegatedmerge"
	"github.com/sharpintelligence/doorstep/internal/gates"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
	"github.com/sharpintelligence/doorstep/internal/locks"
	"github.com/sharpintelligence/doorstep/internal/logging"
	"github.com/sharpintelligence/doorstep/internal/metrics"
	"github.com/sharpintelligence/doorstep/internal/notify"
	"github.com/sharpintelligence/doorstep/internal/promote"
	"github.com/sharpintelligence/doorstep/internal/queue"
	"github.com/sharpintelligence/doorstep/internal/registry"
	"github.com/sharpintelligence/doorstep/internal/rollback"
	"github.com/sharpintelligence/doorstep/internal/server"
	"github.com/sharpintelligence/doorstep/internal/store"
)

func newServeCommand(lookupEnv LookupEnv) *cobra.Command {
	defaults := config.Default()
	var overrides config.Config
	var configFlag string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the doorstep server",
		Long:  "Run the doorstep server. Pending database migrations are applied before the listener opens.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := resolveConfigPath(cmd.Flags().Changed, configFlag, lookupEnv)
			if err != nil {
				return err
			}
			cfg, catalog, err := resolveServeConfig(cmd.Flags().Changed, overrides, path, lookupEnv)
			if err != nil {
				return err
			}
			return serve(cmd.Context(), cmd.ErrOrStderr(), serveInput{
				config:     cfg,
				catalog:    catalog,
				configPath: path,
				lookupEnv:  lookupEnv,
			})
		},
	}

	addConfigFlag(cmd.Flags(), &configFlag)
	flags := cmd.Flags()
	flags.StringVar(&overrides.Server.ListenAddr, flagListenAddr, defaults.Server.ListenAddr,
		"address to listen on as host:port (env "+config.EnvListenAddr+")")
	flags.StringVar(&overrides.Server.MetricsListenAddr, flagMetricsListenAddr, defaults.Server.MetricsListenAddr,
		"address for the /metrics listener as host:port; empty serves /metrics on the main listener instead (env "+config.EnvMetricsListenAddr+")")
	flags.DurationVar(&overrides.Server.ShutdownDelay, flagShutdownDelay, defaults.Server.ShutdownDelay,
		"time to keep serving while reporting not ready before draining on shutdown (env "+config.EnvShutdownDelay+")")
	flags.DurationVar(&overrides.Server.ShutdownTimeout, flagShutdownTimeout, defaults.Server.ShutdownTimeout,
		"time allowed for in-flight requests on shutdown (env "+config.EnvShutdownTimeout+")")
	flags.StringVar(&overrides.Server.PublicURL, flagPublicURL, defaults.Server.PublicURL,
		"external base URL of doorstep, used for links in notifications and GitHub deployment statuses, and required for sign-in (https unless loopback); links are left out when empty (env "+config.EnvPublicURL+")")
	flags.BoolVar(&overrides.Staged, flagStaged, false,
		"run as a staged copy: serve the UI, API and health endpoints from the database, start no worker, intake, poller, sweep, mirror or notifier, connect to nothing outside and refuse writes (env "+config.EnvStaged+")")
	bindLogFlags(flags, &overrides)
	bindDatabaseFlags(flags, &overrides)
	bindKubernetesFlags(flags, &overrides)
	addRegistryCredentialsFlag(flags, &overrides.Registry.CredentialsFile)
	return cmd
}

func resolveServeConfig(changed func(name string) bool, overrides config.Config, configPath string, lookupEnv LookupEnv) (config.Config, config.Catalog, error) {
	file, err := loadConfigFileAt(configPath)
	if err != nil {
		return config.Config{}, config.Catalog{}, err
	}
	cfg, err := resolveConfig(changed, overrides, file, lookupEnv)
	if err != nil {
		return config.Config{}, config.Catalog{}, err
	}
	if changed(flagStaged) {
		cfg.Staged = overrides.Staged
	}
	if cfg.Staged {
		cfg.GitHub.WebhookSecret, cfg.GitHub.WebhookSecretFile = "", ""
	}
	if changed(flagRegistryAuthFile) {
		cfg.Registry.CredentialsFile = overrides.Registry.CredentialsFile
	}
	catalog := file.Catalog()
	if err := errors.Join(cfg.Validate(), catalog.Validate(), catalog.ValidateWith(cfg)); err != nil {
		return config.Config{}, config.Catalog{}, fmt.Errorf("invalid configuration: %w", err)
	}
	return cfg, catalog, nil
}

type serveInput struct {
	config     config.Config
	catalog    config.Catalog
	configPath string
	lookupEnv  LookupEnv
}

type serveDeps struct {
	config      config.Config
	catalog     config.Catalog
	lookupEnv   LookupEnv
	logger      *slog.Logger
	githubApp   *github.App
	watcher     *argocd.Watcher
	store       *store.Store
	apps        catalogApps
	queue       *queue.Queue
	recorder    *metrics.Recorder
	notifier    *notify.Dispatcher
	deployments *notify.GitHub
	writer      *gitops.Writer
}

func serve(ctx context.Context, logOutput io.Writer, in serveInput) error {
	cfg := in.config
	logger, err := logging.New(logOutput, cfg.Log.Level, cfg.Log.Format)
	if err != nil {
		return err
	}
	catalog, err := serveCatalog(ctx, logger, in)
	if err != nil {
		return err
	}
	d := serveDeps{config: cfg, catalog: catalog, lookupEnv: in.lookupEnv, logger: logger}
	if err := d.connectGitHub(ctx); err != nil {
		return err
	}
	if err := d.loadRegistryCredentials(ctx); err != nil {
		return err
	}

	st, err := waitForStore(ctx, cfg.Database, logger)
	if err != nil {
		return err
	}
	defer st.Close()
	applied, err := st.Migrate(ctx, logger)
	if err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	logger.InfoContext(ctx, "database ready", slog.Any("applied_migrations", migrationVersions(applied)))

	d.store = st
	d.apps = newCatalogApps(catalog)
	d.queue = queue.New(queue.Options{Store: st, MaxBatch: d.apps.MaxBatch, Shared: d.apps.SharedApplication, After: d.apps.PromoteAfter, Logger: logger})
	build := buildinfo.Read()
	m := metrics.New(metrics.Options{Logger: logger, Build: build, QueueDepth: d.queue.Depth, GitHubRateLimits: githubRateLimits(d.githubApp)})
	d.recorder = m.Recorder()
	d.notifier, d.deployments, err = newNotifier(catalog, cfg, in.lookupEnv, d.githubApp, st, logger, d.recorder)
	if err != nil {
		return fmt.Errorf("notifications: %w", err)
	}
	defer drainNotifications(ctx, d.notifier, cfg.Server.ShutdownTimeout, logger)
	locksService, reminder, err := newLocks(st, cfg.Locks, newLockNotifier(d.notifier, catalog), logger)
	if err != nil {
		return err
	}
	authService, err := newAuthService(cfg, catalog.Auth, auth.NewRepository(st), in.lookupEnv, logger)
	if err != nil {
		return fmt.Errorf("authentication: %w", err)
	}
	var background sync.WaitGroup
	defer background.Wait()
	probeCtx, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	if !cfg.Staged {
		probeAuth(probeCtx, &background, logger, authService)
	}

	if err := d.connectGitOps(); err != nil {
		return err
	}
	promotions, err := d.buildPromotions()
	if err != nil {
		return err
	}
	rollbacks, err := d.buildRollbacks(promotions)
	if err != nil {
		return err
	}
	eng, err := d.startEngine(ctx, locksService, rollbacks, promotions)
	if err != nil {
		return err
	}
	defer drainAll(ctx, eng.drains, cfg.Server.ShutdownTimeout, logger)
	incoming, err := d.connectIntake(ctx, eng.announcer, promotions)
	if err != nil {
		return err
	}
	merges, err := d.buildDelegatedMerges(ctx)
	if err != nil {
		return err
	}
	routes, err := d.buildHTTP(httpInput{
		merges:      merges,
		locks:       locksService,
		rollbacks:   rollbacks,
		rollbackAPI: eng.rollbacks,
		deploys:     incoming.deploys,
		promotions:  promotions,
		auth:        authService,
		intake:      incoming.routes,
		metrics:     m,
		build:       build,
	})
	if err != nil {
		return err
	}
	servers, err := d.listen(ctx, routes, build)
	if err != nil {
		return err
	}

	if merges != nil {
		incoming.runs = append(incoming.runs, sweepEvery(delegatedmerge.PendingInterval, merges.SettlePending))
	}
	if err := runServers(ctx, append(d.collectRuns(reminder, incoming.runs, promotions, eng.runs), servers...)...); err != nil {
		return err
	}
	logger.InfoContext(ctx, "stopped")
	return nil
}

func serveCatalog(ctx context.Context, logger *slog.Logger, in serveInput) (config.Catalog, error) {
	catalog := in.catalog
	if in.config.Staged {
		catalog = stagedCatalog(catalog)
		logger.InfoContext(ctx, "staged mode: no worker, intake, poller, sweep, mirrors or notifier, no outside connections, writes refused")
	} else if err := catalog.CheckSecrets(in.lookupEnv, config.ReadSecretFile); err != nil {
		return config.Catalog{}, fmt.Errorf("invalid configuration: %w", err)
	}
	if in.configPath != "" {
		logger.InfoContext(ctx, "configuration loaded",
			slog.String("path", in.configPath),
			slog.Int("apps", len(catalog.Apps)),
			slog.Int("notifications", len(catalog.Notifications)),
		)
	}
	if len(catalog.Apps) == 0 {
		logger.WarnContext(ctx, "no apps configured")
	}
	return catalog, nil
}

func (d *serveDeps) connectGitHub(ctx context.Context) error {
	if d.config.Staged {
		return nil
	}
	githubApp, err := newGitHubApp(d.config.GitHub, os.ReadFile, d.logger)
	if err != nil {
		return err
	}
	logGitHubApp(ctx, d.logger, d.config.GitHub, githubApp)
	watcher, err := engineWatcher(d.config, d.catalog, d.lookupEnv, githubApp, d.logger)
	if err != nil {
		return err
	}
	d.githubApp, d.watcher = githubApp, watcher
	return nil
}

func (d *serveDeps) loadRegistryCredentials(ctx context.Context) error {
	if d.config.Registry.CredentialsFile == "" || d.config.Staged {
		return nil
	}
	creds, err := registry.LoadDockerConfigFile(d.config.Registry.CredentialsFile)
	if err != nil {
		return fmt.Errorf("registry credentials: %w", err)
	}
	d.logger.InfoContext(ctx, "registry credentials loaded", slog.Int("entries", creds.Len()))
	return nil
}

func (d *serveDeps) connectGitOps() error {
	links, err := notificationLinks(d.config)
	if err != nil {
		return err
	}
	if d.githubApp != nil {
		d.writer = gitops.New(d.githubApp, gitops.Options{DeploymentURL: links.DeploymentURL, Logger: d.logger})
	}
	return nil
}

func (d *serveDeps) buildPromotions() (*promote.Service, error) {
	if d.config.Staged {
		return nil, nil
	}
	return newPromotions(promoteInput{
		catalog:   d.catalog,
		githubApp: d.githubApp,
		watcher:   d.watcher,
		writer:    d.writer,
		blocks:    d.store,
		appURL:    appURL(d.config),
		interval:  d.config.Intake.PollInterval,
		logger:    d.logger,
	})
}

func (d *serveDeps) buildRollbacks(promotions *promote.Service) (*rollback.Service, error) {
	opts := rollback.Options{
		Repository:    rollback.NewRepository(d.store),
		Observer:      rollbackMetrics{recorder: d.recorder},
		PinsSourceRef: d.apps.PinsSourceRef,
		Images:        d.apps.Images,
		Logger:        d.logger,
	}
	if promotions != nil {
		opts.Contents = promotions
	}
	rollbacks, err := rollback.New(opts)
	if err != nil {
		return nil, err
	}
	if promotions != nil {
		promotions.RestoreBlocksWith(rollbacks)
	}
	return rollbacks, nil
}

type engineStart struct {
	runs      []func(context.Context) error
	drains    []func(context.Context) error
	rollbacks api.RollbackService
	announcer announcer
}

func (d *serveDeps) startEngine(ctx context.Context, locksService *locks.Service, rollbacks *rollback.Service, promotions *promote.Service) (engineStart, error) {
	switch {
	case d.config.Staged:
		d.logger.InfoContext(ctx, "engine not started: staged mode")
		return engineStart{rollbacks: rollbacks}, nil
	case d.watcher == nil:
		d.logger.InfoContext(ctx, "engine idle: no apps configured")
		return engineStart{rollbacks: rollbacks}, nil
	}
	wiring, err := newEngine(engineInput{
		config:     d.config,
		catalog:    d.catalog,
		apps:       d.apps,
		store:      d.store,
		queue:      d.queue,
		githubApp:  d.githubApp,
		writer:     d.writer,
		watcher:    d.watcher,
		locks:      locksService,
		blocks:     rollbacks,
		rollbacks:  rollbacks,
		promotions: promotions,
		notifier:   d.notifier,
		recorder:   d.recorder,
		logger:     d.logger,
		lookupEnv:  d.lookupEnv,
	})
	if err != nil {
		return engineStart{}, fmt.Errorf("engine: %w", err)
	}
	d.logger.InfoContext(ctx, "engine started", slog.Int("apps", len(d.apps)))
	return engineStart{
		runs:      wiring.runs,
		drains:    wiring.drains,
		rollbacks: announcingRollbacks{rollbacks: rollbacks, announcer: wiring.engine},
		announcer: wiring.engine,
	}, nil
}

type intakeStart struct {
	intakeWiring
	deploys deployService
}

func (d *serveDeps) connectIntake(ctx context.Context, commits announcer, promotions *promote.Service) (intakeStart, error) {
	start := intakeStart{intakeWiring: intakeWiring{routes: map[string]http.Handler{}}}
	if !d.config.Staged {
		wiring, err := newIntake(ctx, intakeInput{
			config:     d.config,
			catalog:    d.catalog,
			githubApp:  d.githubApp,
			store:      d.store,
			maxBatch:   d.apps.MaxBatch,
			readFile:   config.ReadSecretFile,
			recorder:   d.recorder,
			announcer:  commits,
			promotions: promotions,
			logger:     d.logger,
		})
		if err != nil {
			return intakeStart{}, fmt.Errorf("intake: %w", err)
		}
		start.intakeWiring = wiring
	}
	if promotions != nil && start.service != nil && d.config.Intake.PollInterval <= 0 {
		promotions.HandHeadsTo(handHeadsTo(start.service))
	}
	if commits != nil && start.service != nil {
		deploys, err := newDeploys(deploysInput{
			store:     d.store,
			catalog:   d.catalog,
			githubApp: d.githubApp,
			intake:    start.service,
			announcer: commits,
			logger:    d.logger,
		})
		if err != nil {
			return intakeStart{}, fmt.Errorf("deploys: %w", err)
		}
		start.deploys = deploys
	}
	return start, nil
}

type httpInput struct {
	merges      *delegatedmerge.Service
	locks       *locks.Service
	rollbacks   *rollback.Service
	rollbackAPI api.RollbackService
	deploys     deployService
	promotions  *promote.Service
	auth        *auth.Service
	intake      map[string]http.Handler
	metrics     *metrics.Metrics
	build       buildinfo.Info
}

type httpRoutes struct {
	main    map[string]http.Handler
	metrics map[string]http.Handler
}

func (d *serveDeps) buildHTTP(in httpInput) (httpRoutes, error) {
	gateReports, err := gates.NewReporter(d.store, d.catalog)
	if err != nil {
		return httpRoutes{}, err
	}

	var delegatedMerges api.DelegatedMerges
	if in.merges != nil {
		delegatedMerges = in.merges
	}
	var promotionViews api.Promotions
	if in.promotions != nil {
		promotionViews = in.promotions
	}
	authenticator := in.auth.Authenticator()
	apiHandler := api.New(api.Options{
		Logger:        d.logger,
		History:       d.store,
		Queue:         d.queue,
		Apps:          d.apps,
		Locks:         in.locks,
		Rollbacks:     in.rollbackAPI,
		Blocks:        in.rollbacks,
		Deploys:       in.deploys,
		GateReports:   gateReports,
		Promotions:    promotionViews,
		Merges:        delegatedMerges,
		KnownApp:      knownApp(d.catalog),
		Authenticator: principalAuthenticator{},
		Middleware:    authenticator.RequireRole(core.RoleViewer),
	})

	metricsRoutes := map[string]http.Handler{"GET /metrics": in.metrics.Handler()}
	appRoutes := map[string]http.Handler{api.Prefix: apiHandler}
	if h := in.auth.Handler(); h != nil {
		maps.Copy(appRoutes, h.Routes())
	}
	webRoutes, err := newWeb(webInput{
		config:        d.config,
		catalog:       d.catalog,
		history:       d.store,
		queue:         d.queue,
		locks:         in.locks,
		lockEvents:    d.store,
		blockList:     d.store,
		rollbacks:     webRollbacks{RollbackService: in.rollbackAPI, eligibility: in.rollbacks},
		blocks:        in.rollbacks,
		deploys:       in.deploys,
		audit:         d.store,
		tokens:        in.auth.Tokens(),
		promotions:    promotionViews,
		authenticator: authenticator,
		signIn:        in.auth.Handler() != nil,
		build:         in.build,
		logger:        d.logger,
	})
	if err != nil {
		return httpRoutes{}, fmt.Errorf("web ui: %w", err)
	}
	maps.Copy(appRoutes, webRoutes)
	mainRoutes := wrapRoutes(appRoutes, authenticator.Middleware)
	maps.Copy(mainRoutes, in.intake)
	if d.config.Staged {
		mainRoutes = wrapRoutes(mainRoutes, refuseWrites)
	}
	return httpRoutes{main: mainRoutes, metrics: metricsRoutes}, nil
}

func (d *serveDeps) listen(ctx context.Context, routes httpRoutes, build buildinfo.Info) ([]func(context.Context) error, error) {
	checks := map[string]server.Check{"postgres": d.store.Ping}
	newServer := func(routes map[string]http.Handler) *server.Server {
		return server.New(server.Options{
			Checks:          checks,
			Logger:          d.logger,
			ShutdownDelay:   d.config.Server.ShutdownDelay,
			ShutdownTimeout: d.config.Server.ShutdownTimeout,
			Routes:          routes,
		})
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", d.config.Server.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", d.config.Server.ListenAddr, err)
	}
	d.logger.InfoContext(ctx, "listening",
		slog.String("addr", ln.Addr().String()),
		slog.Any("build", build),
	)

	var runs []func(context.Context) error
	if d.config.Server.MetricsListenAddr == "" {
		maps.Copy(routes.main, routes.metrics)
	} else {
		metricsLn, err := lc.Listen(ctx, "tcp", d.config.Server.MetricsListenAddr)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("listen on %s: %w", d.config.Server.MetricsListenAddr, err), ln.Close())
		}
		d.logger.InfoContext(ctx, "metrics listening", slog.String("addr", metricsLn.Addr().String()))
		metricsServer := newServer(routes.metrics)
		runs = append(runs, func(ctx context.Context) error { return metricsServer.Run(ctx, metricsLn) })
	}
	mainServer := newServer(routes.main)
	return append(runs, func(ctx context.Context) error { return mainServer.Run(ctx, ln) }), nil
}

func (d *serveDeps) collectRuns(reminder *locks.Reminder, intakeRuns []func(context.Context) error, promotions *promote.Service, engineRuns []func(context.Context) error) []func(context.Context) error {
	runs := []func(context.Context) error{}
	if !d.config.Staged {
		runs = append(runs, func(ctx context.Context) error { return reminder.Run(ctx, locks.SweepInterval) })
	}
	runs = append(runs, intakeRuns...)
	if promotions != nil {
		runs = append(runs, promotions.Run)
	}
	if d.deployments != nil {
		runs = append(runs, sweepEvery(endedSweepInterval, func(ctx context.Context) { reportEnded(ctx, d.deployments, d.store, d.logger) }))
	}
	return append(runs, engineRuns...)
}

func engineWatcher(cfg config.Config, catalog config.Catalog, lookupEnv LookupEnv, githubApp *github.App, logger *slog.Logger) (*argocd.Watcher, error) {
	if len(catalog.Apps) == 0 {
		return nil, nil
	}
	if githubApp == nil {
		return nil, fmt.Errorf("engine: %d apps are configured but the GitHub App is not; doorstep needs it to pin digests in the GitOps repository: set %s and %s or %s",
			len(catalog.Apps), config.EnvGitHubAppID, config.EnvGitHubAppPrivateKey, config.EnvGitHubAppPrivateKeyFile)
	}
	watcher, err := newSyncWatcher(cfg, catalog, lookupEnv, githubApp, logger)
	if err != nil {
		return nil, fmt.Errorf("engine: %d apps are configured, so doorstep must read their Argo CD Applications: %w", len(catalog.Apps), err)
	}
	return watcher, nil
}

func drainAll(ctx context.Context, drains []func(context.Context) error, timeout time.Duration, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	for _, drain := range drains {
		if err := drain(ctx); err != nil {
			logger.WarnContext(ctx, "drain gate commit statuses", slog.String("error", err.Error()))
		}
	}
}

func drainNotifications(ctx context.Context, dispatcher *notify.Dispatcher, timeout time.Duration, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if err := dispatcher.Close(ctx); err != nil {
		logger.WarnContext(ctx, "close notifications", slog.String("error", err.Error()))
	}
}

func newLocks(st *store.Store, cfg config.Locks, notifier locks.Notifier, logger *slog.Logger) (*locks.Service, *locks.Reminder, error) {
	service, err := locks.New(locks.Options{Repository: locks.NewRepository(st), Notifier: notifier, Logger: logger})
	if err != nil {
		return nil, nil, err
	}
	reminder, err := locks.NewReminder(locks.ReminderOptions{Repository: st, Notifier: notifier, Logger: logger, Every: cfg.ReminderInterval})
	if err != nil {
		return nil, nil, err
	}
	return service, reminder, nil
}

type principalAuthenticator struct{}

func (principalAuthenticator) Authenticate(r *http.Request, required core.Role) (api.Caller, error) {
	principal, ok := auth.PrincipalFrom(r.Context())
	switch {
	case !ok:
		return api.Caller{}, api.ErrUnauthenticated
	case !principal.Allows(required):
		return api.Caller{}, api.ErrForbidden
	}
	return api.Caller{Actor: principal.Actor, Role: principal.Role}, nil
}

type rollbackMetrics struct {
	recorder *metrics.Recorder
}

func (o rollbackMetrics) RollbackRequested(app string, trigger rollback.Trigger) {
	o.recorder.Rollback(app, rollbackReason(trigger))
}

func rollbackReason(trigger rollback.Trigger) metrics.RollbackReason {
	switch trigger {
	case rollback.TriggerGateFailed:
		return metrics.RollbackReasonGateFailed
	case rollback.TriggerSyncFailed:
		return metrics.RollbackReasonSyncFailed
	case rollback.TriggerManual:
		return metrics.RollbackReasonManual
	}
	return metrics.RollbackReason(trigger)
}

func knownApp(catalog config.Catalog) api.KnownApp {
	return func(app string) bool {
		_, ok := catalog.App(app)
		return ok
	}
}

func stagedCatalog(c config.Catalog) config.Catalog {
	c.Notifications = nil
	c.Auth.OIDC = nil
	c.Auth.GitHub = nil
	c.Apps = slices.Clone(c.Apps)
	for i := range c.Apps {
		c.Apps[i].Notify = nil
	}
	if c.DelegatedMerge != nil {
		merges := *c.DelegatedMerge
		merges.Repositories = slices.Clone(merges.Repositories)
		for i := range merges.Repositories {
			merges.Repositories[i].Notify = nil
		}
		c.DelegatedMerge = &merges
	}
	return c
}

func refuseWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
		default:
			if strings.HasPrefix(r.URL.Path, api.Prefix) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"code":"staged_read_only","message":"staged mode is read-only"}}`+"\n")
				return
			}
			http.Error(w, "staged mode is read-only", http.StatusForbidden)
		}
	})
}

func wrapRoutes(routes map[string]http.Handler, middleware func(http.Handler) http.Handler) map[string]http.Handler {
	wrapped := make(map[string]http.Handler, len(routes))
	for pattern, handler := range routes {
		wrapped[pattern] = middleware(handler)
	}
	return wrapped
}

func runServers(ctx context.Context, runs ...func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errs := make([]error, len(runs))
	var wg sync.WaitGroup
	for i, run := range runs {
		wg.Go(func() {
			defer cancel()
			errs[i] = run(ctx)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

type webRollbacks struct {
	api.RollbackService
	eligibility *rollback.Service
}

func (w webRollbacks) Eligible(current *core.Deployment, to core.Deployment, blocks []core.Block) bool {
	return w.eligibility.Eligible(current, to, blocks)
}
