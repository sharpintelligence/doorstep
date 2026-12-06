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

func serve(ctx context.Context, logOutput io.Writer, in serveInput) error {
	cfg := in.config
	logger, err := logging.New(logOutput, cfg.Log.Level, cfg.Log.Format)
	if err != nil {
		return err
	}
	catalog := in.catalog
	if cfg.Staged {
		catalog = stagedCatalog(catalog)
		logger.InfoContext(ctx, "staged mode: no worker, intake, poller, sweep, mirrors or notifier, no outside connections, writes refused")
	} else if err := catalog.CheckSecrets(in.lookupEnv, config.ReadSecretFile); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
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
	var githubApp *github.App
	var watcher *argocd.Watcher
	if !cfg.Staged {
		githubApp, err = newGitHubApp(cfg.GitHub, os.ReadFile, logger)
		if err != nil {
			return err
		}
		logGitHubApp(ctx, logger, cfg.GitHub, githubApp)
		watcher, err = engineWatcher(cfg, catalog, in.lookupEnv, githubApp, logger)
		if err != nil {
			return err
		}
	}

	if cfg.Registry.CredentialsFile != "" && !cfg.Staged {
		creds, err := registry.LoadDockerConfigFile(cfg.Registry.CredentialsFile)
		if err != nil {
			return fmt.Errorf("registry credentials: %w", err)
		}
		logger.InfoContext(ctx, "registry credentials loaded", slog.Int("entries", creds.Len()))
	}

	st, err := openStore(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer st.Close()
	applied, err := st.Migrate(ctx, logger)
	if err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	logger.InfoContext(ctx, "database ready", slog.Any("applied_migrations", migrationVersions(applied)))

	apps := newCatalogApps(catalog)
	q := queue.New(queue.Options{Store: st, MaxBatch: apps.MaxBatch, Shared: apps.SharedApplication, Logger: logger})
	build := buildinfo.Read()
	m := metrics.New(metrics.Options{Logger: logger, Build: build, QueueDepth: q.Depth})
	dispatcher, err := newNotifier(catalog, cfg, in.lookupEnv, githubApp, logger, m.Recorder())
	if err != nil {
		return fmt.Errorf("notifications: %w", err)
	}
	defer drainNotifications(ctx, dispatcher, cfg.Server.ShutdownTimeout, logger)
	locksService, reminder, err := newLocks(st, cfg.Locks, newLockNotifier(dispatcher, catalog), logger)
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

	links, err := notificationLinks(cfg)
	if err != nil {
		return err
	}
	var writer *gitops.Writer
	if githubApp != nil {
		writer = gitops.New(githubApp, gitops.Options{DeploymentURL: links.DeploymentURL, Logger: logger})
	}
	var promotions *promote.Service
	if !cfg.Staged {
		promotions, err = newPromotions(promoteInput{
			catalog:   catalog,
			githubApp: githubApp,
			watcher:   watcher,
			writer:    writer,
			blocks:    st,
			appURL:    appURL(cfg),
			interval:  cfg.Intake.PollInterval,
			logger:    logger,
		})
		if err != nil {
			return err
		}
	}
	rollbackOpts := rollback.Options{
		Repository:    rollback.NewRepository(st),
		Observer:      rollbackMetrics{recorder: m.Recorder()},
		PinsSourceRef: apps.PinsSourceRef,
		Logger:        logger,
	}
	if promotions != nil {
		rollbackOpts.Contents = promotions
	}
	rollbacks, err := rollback.New(rollbackOpts)
	if err != nil {
		return err
	}
	if promotions != nil {
		promotions.RestoreBlocksWith(rollbacks)
	}

	var engineRuns []func(context.Context) error
	var rollbackAPI api.RollbackService = rollbacks
	var commitAnnouncer announcer
	switch {
	case cfg.Staged:
		logger.InfoContext(ctx, "engine not started: staged mode")
	case watcher != nil:
		wiring, err := newEngine(engineInput{
			config:     cfg,
			catalog:    catalog,
			apps:       apps,
			store:      st,
			queue:      q,
			githubApp:  githubApp,
			writer:     writer,
			watcher:    watcher,
			locks:      locksService,
			blocks:     rollbacks,
			rollbacks:  rollbacks,
			promotions: promotions,
			notifier:   dispatcher,
			recorder:   m.Recorder(),
			logger:     logger,
			lookupEnv:  in.lookupEnv,
		})
		if err != nil {
			return fmt.Errorf("engine: %w", err)
		}
		engineRuns = wiring.runs
		defer drainAll(ctx, wiring.drains, cfg.Server.ShutdownTimeout, logger)
		rollbackAPI = announcingRollbacks{rollbacks: rollbacks, announcer: wiring.engine}
		commitAnnouncer = wiring.engine
		logger.InfoContext(ctx, "engine started", slog.Int("apps", len(apps)))
	default:
		logger.InfoContext(ctx, "engine idle: no apps configured")
	}

	intakeWiring := intakeWiring{routes: map[string]http.Handler{}}
	if !cfg.Staged {
		intakeWiring, err = newIntake(ctx, intakeInput{
			config:     cfg,
			catalog:    catalog,
			githubApp:  githubApp,
			store:      st,
			maxBatch:   apps.MaxBatch,
			readFile:   config.ReadSecretFile,
			recorder:   m.Recorder(),
			announcer:  commitAnnouncer,
			promotions: promotions,
			logger:     logger,
		})
		if err != nil {
			return fmt.Errorf("intake: %w", err)
		}
	}
	if promotions != nil && intakeWiring.service != nil && cfg.Intake.PollInterval <= 0 {
		promotions.HandHeadsTo(handHeadsTo(intakeWiring.service))
	}
	var manualDeploys deployService
	if commitAnnouncer != nil && intakeWiring.service != nil {
		manualDeploys, err = newDeploys(deploysInput{
			store:     st,
			catalog:   catalog,
			githubApp: githubApp,
			intake:    intakeWiring.service,
			announcer: commitAnnouncer,
			logger:    logger,
		})
		if err != nil {
			return fmt.Errorf("deploys: %w", err)
		}
	}

	gateReports, err := gates.NewReporter(st, catalog)
	if err != nil {
		return err
	}

	var promotionViews api.Promotions
	if promotions != nil {
		promotionViews = promotions
	}
	authenticator := authService.Authenticator()
	apiHandler := api.New(api.Options{
		Logger:        logger,
		History:       st,
		Queue:         q,
		Apps:          apps,
		Locks:         locksService,
		Rollbacks:     rollbackAPI,
		Blocks:        rollbacks,
		Deploys:       manualDeploys,
		GateReports:   gateReports,
		Promotions:    promotionViews,
		KnownApp:      knownApp(catalog),
		Authenticator: principalAuthenticator{},
		Middleware:    authenticator.RequireRole(core.RoleViewer),
	})

	metricsRoutes := map[string]http.Handler{"GET /metrics": m.Handler()}
	appRoutes := map[string]http.Handler{api.Prefix: apiHandler}
	if h := authService.Handler(); h != nil {
		maps.Copy(appRoutes, h.Routes())
	}
	webRoutes, err := newWeb(webInput{
		config:        cfg,
		catalog:       catalog,
		history:       st,
		queue:         q,
		locks:         locksService,
		lockEvents:    st,
		blockList:     st,
		rollbacks:     webRollbacks{RollbackService: rollbackAPI, eligibility: rollbacks},
		blocks:        rollbacks,
		deploys:       manualDeploys,
		audit:         st,
		tokens:        authService.Tokens(),
		promotions:    promotionViews,
		authenticator: authenticator,
		signIn:        authService.Handler() != nil,
		build:         build,
		logger:        logger,
	})
	if err != nil {
		return fmt.Errorf("web ui: %w", err)
	}
	maps.Copy(appRoutes, webRoutes)
	mainRoutes := wrapRoutes(appRoutes, authenticator.Middleware)
	maps.Copy(mainRoutes, intakeWiring.routes)
	if cfg.Staged {
		mainRoutes = wrapRoutes(mainRoutes, refuseWrites)
	}
	checks := map[string]server.Check{"postgres": st.Ping}
	newServer := func(routes map[string]http.Handler) *server.Server {
		return server.New(server.Options{
			Checks:          checks,
			Logger:          logger,
			ShutdownDelay:   cfg.Server.ShutdownDelay,
			ShutdownTimeout: cfg.Server.ShutdownTimeout,
			Routes:          routes,
		})
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.Server.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Server.ListenAddr, err)
	}
	logger.InfoContext(ctx, "listening",
		slog.String("addr", ln.Addr().String()),
		slog.Any("build", build),
	)

	runs := []func(context.Context) error{}
	if !cfg.Staged {
		runs = append(runs, func(ctx context.Context) error { return reminder.Run(ctx, locks.SweepInterval) })
	}
	runs = append(runs, intakeWiring.runs...)
	if promotions != nil {
		runs = append(runs, promotions.Run)
	}
	runs = append(runs, engineRuns...)
	if cfg.Server.MetricsListenAddr == "" {
		maps.Copy(mainRoutes, metricsRoutes)
	} else {
		metricsLn, err := lc.Listen(ctx, "tcp", cfg.Server.MetricsListenAddr)
		if err != nil {
			return errors.Join(fmt.Errorf("listen on %s: %w", cfg.Server.MetricsListenAddr, err), ln.Close())
		}
		logger.InfoContext(ctx, "metrics listening", slog.String("addr", metricsLn.Addr().String()))
		metricsServer := newServer(metricsRoutes)
		runs = append(runs, func(ctx context.Context) error { return metricsServer.Run(ctx, metricsLn) })
	}
	mainServer := newServer(mainRoutes)
	runs = append(runs, func(ctx context.Context) error { return mainServer.Run(ctx, ln) })

	if err := runServers(ctx, runs...); err != nil {
		return err
	}
	logger.InfoContext(ctx, "stopped")
	return nil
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
