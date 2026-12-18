package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/logging"
)

const (
	EnvListenAddr        = "DOORSTEP_LISTEN_ADDR"
	EnvMetricsListenAddr = "DOORSTEP_METRICS_LISTEN_ADDR"
	EnvShutdownTimeout   = "DOORSTEP_SHUTDOWN_TIMEOUT"
	EnvShutdownDelay     = "DOORSTEP_SHUTDOWN_DELAY"
	EnvPublicURL         = "DOORSTEP_PUBLIC_URL"
	EnvLogLevel          = "DOORSTEP_LOG_LEVEL"
	EnvLogFormat         = "DOORSTEP_LOG_FORMAT"
	EnvDatabaseURL       = "DOORSTEP_DATABASE_URL"
	EnvDatabaseURLFile   = "DOORSTEP_DATABASE_URL_FILE"

	EnvRegistryCredentialsFile = "DOORSTEP_REGISTRY_CREDENTIALS_FILE"

	EnvLockReminderInterval = "DOORSTEP_LOCK_REMINDER_INTERVAL"
	EnvPollInterval         = "DOORSTEP_POLL_INTERVAL"
	EnvEngineConcurrency    = "DOORSTEP_ENGINE_CONCURRENCY"

	EnvKubeconfig  = "DOORSTEP_KUBECONFIG"
	EnvKubeContext = "DOORSTEP_KUBE_CONTEXT"

	EnvKubePodDiagnostics = "DOORSTEP_KUBE_POD_DIAGNOSTICS"

	EnvStaged = "DOORSTEP_STAGED"

	MinLockReminderInterval  = time.Minute
	MinPollInterval          = 10 * time.Second
	DefaultEngineConcurrency = 4
	MaxEngineConcurrency     = 256
)

var ErrDatabaseSource = errors.New("set exactly one of " + EnvDatabaseURL + " and " + EnvDatabaseURLFile)

type Config struct {
	Server     Server
	Log        Log
	Database   Database
	GitHub     GitHub
	Registry   Registry
	Locks      Locks
	Kubernetes Kubernetes
	Intake     Intake
	Engine     Engine
	Staged     bool
}

type Server struct {
	ListenAddr        string
	MetricsListenAddr string
	ShutdownDelay     time.Duration
	ShutdownTimeout   time.Duration
	PublicURL         string
}

type Log struct {
	Level  string
	Format string
}

type Database struct {
	URL     string
	URLFile string
}

type Registry struct {
	CredentialsFile string
}

type Locks struct {
	ReminderInterval time.Duration
}

type Kubernetes struct {
	Kubeconfig     string
	Context        string
	PodDiagnostics bool
}

func (k Kubernetes) Validate() error {
	if k.Context != "" && k.Kubeconfig == "" {
		return fmt.Errorf("kubernetes context: %q needs a kubeconfig; in-cluster access has no contexts", k.Context)
	}
	return nil
}

type Intake struct {
	PollInterval time.Duration
}

type Engine struct {
	Concurrency int
}

func Default() Config {
	return Config{
		Server: Server{
			ListenAddr:        ":8080",
			MetricsListenAddr: ":9090",
			ShutdownDelay:     5 * time.Second,
			ShutdownTimeout:   15 * time.Second,
		},
		Log: Log{
			Level:  "info",
			Format: logging.FormatJSON,
		},
		GitHub: defaultGitHub(),
		Locks:  Locks{ReminderInterval: 24 * time.Hour},
		Intake: Intake{PollInterval: time.Minute},
		Engine: Engine{Concurrency: DefaultEngineConcurrency},
	}
}

func FromEnv(base Config, lookup func(string) (string, bool)) (Config, error) {
	cfg := base
	var errs []error
	if v, ok := lookup(EnvListenAddr); ok {
		cfg.Server.ListenAddr = v
	}
	if v, ok := lookup(EnvMetricsListenAddr); ok {
		cfg.Server.MetricsListenAddr = v
	}
	if v, ok := lookup(EnvPublicURL); ok {
		cfg.Server.PublicURL = v
	}
	errs = append(errs,
		lookupDuration(lookup, EnvShutdownDelay, &cfg.Server.ShutdownDelay),
		lookupDuration(lookup, EnvShutdownTimeout, &cfg.Server.ShutdownTimeout),
		lookupDuration(lookup, EnvLockReminderInterval, &cfg.Locks.ReminderInterval),
		lookupDuration(lookup, EnvPollInterval, &cfg.Intake.PollInterval),
		lookupInt(lookup, EnvEngineConcurrency, &cfg.Engine.Concurrency),
		lookupBool(lookup, EnvKubePodDiagnostics, &cfg.Kubernetes.PodDiagnostics),
		lookupBool(lookup, EnvStaged, &cfg.Staged),
	)
	if v, ok := lookup(EnvLogLevel); ok {
		cfg.Log.Level = v
	}
	if v, ok := lookup(EnvLogFormat); ok {
		cfg.Log.Format = v
	}
	url, urlSet := lookup(EnvDatabaseURL)
	urlFile, urlFileSet := lookup(EnvDatabaseURLFile)
	if urlSet || urlFileSet {
		cfg.Database = Database{URL: url, URLFile: urlFile}
	}
	cfg.GitHub = githubFromEnv(cfg.GitHub, lookup)
	if v, ok := lookup(EnvRegistryCredentialsFile); ok {
		cfg.Registry.CredentialsFile = v
	}
	if v, ok := lookup(EnvKubeconfig); ok {
		cfg.Kubernetes.Kubeconfig = v
	}
	if v, ok := lookup(EnvKubeContext); ok {
		cfg.Kubernetes.Context = v
	}
	return cfg, errors.Join(errs...)
}

func lookupDuration(lookup func(string) (string, bool), key string, dst *time.Duration) error {
	v, ok := lookup(key)
	if !ok {
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	*dst = d
	return nil
}

func lookupInt(lookup func(string) (string, bool), key string, dst *int) error {
	v, ok := lookup(key)
	if !ok {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return fmt.Errorf("%s: %q is not a whole number", key, v)
	}
	*dst = n
	return nil
}

func lookupBool(lookup func(string) (string, bool), key string, dst *bool) error {
	v, ok := lookup(key)
	if !ok {
		return nil
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return fmt.Errorf("%s: %q is not true or false", key, v)
	}
	*dst = b
	return nil
}

func (c Config) Validate() error {
	var errs []error
	errs = append(errs, c.ValidateSettings())
	if err := c.Database.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("database: %w", err))
	}
	return errors.Join(errs...)
}

func (c Config) ValidateSettings() error {
	var errs []error
	if err := validateListenAddr(c.Server.ListenAddr); err != nil {
		errs = append(errs, fmt.Errorf("listen address: %w", err))
	}
	if c.Server.MetricsListenAddr != "" {
		if err := validateListenAddr(c.Server.MetricsListenAddr); err != nil {
			errs = append(errs, fmt.Errorf("metrics listen address: %w", err))
		} else if sharesFixedPort(c.Server.ListenAddr, c.Server.MetricsListenAddr) {
			errs = append(errs, fmt.Errorf("metrics listen address: %q must differ from the listen address; leave it empty to serve /metrics on the main listener", c.Server.MetricsListenAddr))
		}
	}
	if c.Server.ShutdownDelay < 0 {
		errs = append(errs, fmt.Errorf("shutdown delay: must not be negative, got %s", c.Server.ShutdownDelay))
	}
	if c.Server.ShutdownTimeout <= 0 {
		errs = append(errs, fmt.Errorf("shutdown timeout: must be positive, got %s", c.Server.ShutdownTimeout))
	}
	if c.Server.PublicURL != "" {
		if err := validatePublicURL(c.Server.PublicURL); err != nil {
			errs = append(errs, fmt.Errorf("public url: %w", err))
		}
	}
	errs = append(errs, c.Log.Validate(), c.Locks.Validate(), c.Kubernetes.Validate(), c.Intake.Validate(), c.Engine.Validate())
	errs = append(errs, c.GitHub.validate()...)
	return errors.Join(errs...)
}

func (l Log) Validate() error {
	var errs []error
	if _, err := logging.ParseLevel(l.Level); err != nil {
		errs = append(errs, fmt.Errorf("log level: %w", err))
	}
	if _, err := logging.ParseFormat(l.Format); err != nil {
		errs = append(errs, fmt.Errorf("log format: %w", err))
	}
	return errors.Join(errs...)
}

func (l Locks) Validate() error {
	switch {
	case l.ReminderInterval < 0:
		return fmt.Errorf("lock reminder interval: must not be negative, got %s", l.ReminderInterval)
	case l.ReminderInterval > 0 && l.ReminderInterval < MinLockReminderInterval:
		return fmt.Errorf("lock reminder interval: must be 0 (disabled) or at least %s, got %s", MinLockReminderInterval, l.ReminderInterval)
	}
	return nil
}

func (i Intake) Validate() error {
	switch {
	case i.PollInterval < 0:
		return fmt.Errorf("poll interval: must not be negative, got %s", i.PollInterval)
	case i.PollInterval > 0 && i.PollInterval < MinPollInterval:
		return fmt.Errorf("poll interval: must be 0 (disabled) or at least %s, got %s", MinPollInterval, i.PollInterval)
	}
	return nil
}

func (e Engine) Validate() error {
	if e.Concurrency < 1 || e.Concurrency > MaxEngineConcurrency {
		return fmt.Errorf("engine concurrency: must be between 1 and %d, got %d", MaxEngineConcurrency, e.Concurrency)
	}
	return nil
}

func (d Database) Validate() error {
	if (d.URL == "") == (d.URLFile == "") {
		return ErrDatabaseSource
	}
	return nil
}

func (d Database) ConnString(readFile func(string) ([]byte, error)) (string, error) {
	if err := d.Validate(); err != nil {
		return "", err
	}
	if d.URL != "" {
		return d.URL, nil
	}
	content, err := readFile(d.URLFile)
	if err != nil {
		return "", fmt.Errorf("read database URL file: %w", err)
	}
	connString := strings.TrimSpace(string(content))
	if connString == "" {
		return "", fmt.Errorf("database URL file %s is empty", d.URLFile)
	}
	return connString, nil
}

func (s Server) PublicBaseURL() string {
	return strings.TrimRight(s.PublicURL, "/")
}

func validatePublicURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return fmt.Errorf("%q is not a valid URL", raw)
	case u.Scheme != "http" && u.Scheme != "https":
		return fmt.Errorf("%q must use http or https", raw)
	case u.Host == "" || u.Opaque != "":
		return fmt.Errorf("%q must be an absolute URL with a host", raw)
	case u.User != nil:
		return fmt.Errorf("%q must not include user information", raw)
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return fmt.Errorf("%q must not include a query string or fragment", raw)
	}
	return nil
}

func validateListenAddr(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return fmt.Errorf("port %q must be a number between 0 and 65535", port)
	}
	return nil
}

func sharesFixedPort(a, b string) bool {
	hostA, portA, errA := net.SplitHostPort(a)
	hostB, portB, errB := net.SplitHostPort(b)
	if errA != nil || errB != nil {
		return false
	}
	if portA == "0" || portB == "0" {
		return false
	}
	if portA != portB {
		return false
	}
	return hostA == hostB || isWildcardHost(hostA) || isWildcardHost(hostB)
}

func isWildcardHost(host string) bool {
	switch host {
	case "", "0.0.0.0", "::":
		return true
	default:
		return false
	}
}
