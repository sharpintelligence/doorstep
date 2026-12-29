package config

import (
	"path"
	"slices"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deployable"
)

const (
	DefaultBranch          = "main"
	DefaultArgoCDNamespace = "argocd"
	DefaultMaxBatch        = 10
	MaxMaxBatch            = 100
)

type Catalog struct {
	Apps          []App
	Notifications []Notification
	Prometheus    []PrometheusServer
	Auth          Auth

	DelegatedMerge *DelegatedMerge
}

func (c Catalog) App(name string) (App, bool) {
	for _, a := range c.Apps {
		if a.Name == name {
			return a, true
		}
	}
	return App{}, false
}

func (c Catalog) Notification(name string) (Notification, bool) {
	for _, n := range c.Notifications {
		if n.Name == name {
			return n, true
		}
	}
	return Notification{}, false
}

func (c Catalog) SecretRefs() []SecretRef {
	var refs []SecretRef
	for _, n := range c.Notifications {
		if endpoint := n.Endpoint(); endpoint.Value == "" {
			refs = append(refs, endpoint)
		}
		if secret, ok := n.SigningSecret(); ok {
			refs = append(refs, secret)
		}
		for _, h := range n.Headers {
			if h.secret() {
				refs = append(refs, n.HeaderValue(h))
			}
		}
	}
	for _, s := range c.Prometheus {
		if token, ok := s.BearerToken(); ok {
			refs = append(refs, token)
		}
		if password, ok := s.Password(); ok {
			refs = append(refs, password)
		}
	}
	for _, a := range c.Apps {
		for _, g := range a.Gates.All() {
			endpoint, ok := g.WebhookEndpoint(a.Name)
			if ok && endpoint.Value == "" {
				refs = append(refs, endpoint)
			}
			if secret, ok := g.WebhookSecret(a.Name); ok {
				refs = append(refs, secret)
			}
		}
	}
	if secret, ok := c.Auth.ClientSecret(); ok {
		refs = append(refs, secret)
	}
	return refs
}

type RepoName string

func (r RepoName) Owner() string {
	owner, _, _ := strings.Cut(string(r), "/")
	return owner
}

func (r RepoName) Name() string {
	_, name, _ := strings.Cut(string(r), "/")
	return name
}

type App struct {
	Name         string      `yaml:"name"`
	Source       Source      `yaml:"source"`
	Image        Image       `yaml:"image"`
	Images       []AppImage  `yaml:"images"`
	GitOps       GitOps      `yaml:"gitops"`
	Pin          Pin         `yaml:"pin"`
	Promote      *Promote    `yaml:"promote"`
	Deploy       Deploy      `yaml:"deploy"`
	ArgoCD       ArgoCD      `yaml:"argocd"`
	Gates        Gates       `yaml:"gates"`
	Staging      Staging     `yaml:"staging"`
	Notify       []string    `yaml:"notify"`
	Migrations   *Migrations `yaml:"migrations"`
	Retry        *Retry      `yaml:"retry"`
	AutoRollback bool        `yaml:"auto_rollback"`
}

const (
	MaxPromotePaths            = 20
	MaxPromoteAfter            = 10
	MaxPromoteImages           = 10
	DefaultPromoteAfterTimeout = time.Hour
	DefaultImageResolveTimeout = 15 * time.Minute
	MaxImageResolveTimeout     = 6 * time.Hour
	WorkflowsPath              = ".github/workflows"
)

type Promote struct {
	Paths        []string       `yaml:"paths"`
	Images       []PromoteImage `yaml:"images"`
	Sync         *PromoteSync   `yaml:"sync"`
	After        []string       `yaml:"after"`
	AfterTimeout *Duration      `yaml:"after_timeout"`
}

type PromoteImage struct {
	Repository     string       `yaml:"repository"`
	Paths          []string     `yaml:"paths"`
	Pin            PromotePin   `yaml:"pin"`
	Pins           []PromotePin `yaml:"pins"`
	ResolveTimeout *Duration    `yaml:"resolve_timeout"`
}

func (i PromoteImage) PinList() []PromotePin {
	if len(i.Pins) > 0 {
		return i.Pins
	}
	return []PromotePin{i.Pin}
}

func (p PromotePin) set() bool {
	return p.Path != "" || p.Kustomize != nil || p.YAML != nil
}

type PromotePin struct {
	Path      string        `yaml:"path"`
	Kustomize *KustomizePin `yaml:"kustomize"`
	YAML      *YAMLPin      `yaml:"yaml"`
}

func (p PromotePin) withDefaults(repository string) PromotePin {
	pin := p.Pin().withDefaults(repository)
	return PromotePin{Path: cleanRelative(p.Path), Kustomize: pin.Kustomize, YAML: pin.YAML}
}

func (p PromotePin) Pin() Pin {
	return Pin{Kustomize: p.Kustomize, YAML: p.YAML}
}

func (p PromotePin) File() (string, bool) {
	switch p.Pin().Strategy() {
	case PinKustomize:
		return path.Join(p.Path, "kustomization.yaml"), true
	case PinYAML:
		return path.Join(p.Path, p.YAML.File), true
	default:
		return "", false
	}
}

func (i PromoteImage) ResolveTimeoutOrDefault() time.Duration {
	return resolveTimeoutOrDefault(i.ResolveTimeout)
}

func (p Promote) VersionPaths() []string {
	out := slices.Clone(p.Paths)
	for _, img := range p.Images {
		for _, dir := range img.Paths {
			if !slices.Contains(out, dir) {
				out = append(out, dir)
			}
		}
	}
	return out
}

func (p Promote) AfterTimeoutOrDefault() time.Duration {
	if p.AfterTimeout == nil {
		return DefaultPromoteAfterTimeout
	}
	return p.AfterTimeout.Std()
}

type PromoteSync struct {
	Check   string    `yaml:"check"`
	Timeout *Duration `yaml:"timeout"`
}

func (s PromoteSync) TimeoutOrDefault() time.Duration {
	if s.Timeout == nil {
		return core.DefaultSyncTimeout
	}
	return s.Timeout.Std()
}

func (a App) Promoted() bool {
	return a.Promote != nil
}

func (a App) CheckSynced() bool {
	return a.Promote != nil && a.Promote.Sync != nil
}

func (a App) SyncTimeout() time.Duration {
	if a.CheckSynced() {
		return a.Promote.Sync.TimeoutOrDefault()
	}
	return a.ArgoCD.Timeout()
}

func (a App) GitOpsRepo() RepoName {
	if a.Promoted() {
		return a.Source.Repo
	}
	return a.GitOps.Repo
}

const (
	DefaultRetryMaxAttempts = 3
	DefaultRetryBackoff     = time.Minute
	DefaultRetryMaxBackoff  = 10 * time.Minute
	MaxRetryAttempts        = 10
	MaxRetryBackoff         = time.Hour
	MaxRetryMaxBackoff      = 6 * time.Hour
)

type Retry struct {
	Enabled     *bool     `yaml:"enabled"`
	MaxAttempts *int      `yaml:"max_attempts"`
	Backoff     *Duration `yaml:"backoff"`
	MaxBackoff  *Duration `yaml:"max_backoff"`
}

type RetryPolicy struct {
	Enabled     bool
	MaxAttempts int
	Backoff     time.Duration
	MaxBackoff  time.Duration
}

func (a App) RetryPolicy() RetryPolicy {
	p := RetryPolicy{Enabled: true, MaxAttempts: DefaultRetryMaxAttempts, Backoff: DefaultRetryBackoff, MaxBackoff: DefaultRetryMaxBackoff}
	r := a.Retry
	if r == nil {
		return p
	}
	if r.Enabled != nil {
		p.Enabled = *r.Enabled
	}
	if r.MaxAttempts != nil {
		p.MaxAttempts = *r.MaxAttempts
	}
	if r.Backoff != nil {
		p.Backoff = r.Backoff.Std()
	}
	if r.MaxBackoff != nil {
		p.MaxBackoff = r.MaxBackoff.Std()
	} else if p.Backoff > p.MaxBackoff {
		p.MaxBackoff = p.Backoff
	}
	return p
}

const (
	MigrationTrailer        = "Doorstep-Migration"
	MaxMigrationLabels      = 10
	MaxMigrationLabelLength = 50
	MaxMigrationPaths       = 50
)

type Migrations struct {
	Labels  []string `yaml:"labels"`
	Trailer *bool    `yaml:"trailer"`
	Paths   []string `yaml:"paths"`
}

func (m Migrations) TrailerEnabled() bool {
	return m.Trailer == nil || *m.Trailer
}

type Source struct {
	Repo               RepoName `yaml:"repo"`
	Branch             string   `yaml:"branch"`
	RequiredChecks     []string `yaml:"required_checks"`
	IgnorePaths        []string `yaml:"ignore_paths"`
	DefaultIgnorePaths *bool    `yaml:"default_ignore_paths"`
	Deployments        *bool    `yaml:"deployments"`
	Statuses           *bool    `yaml:"statuses"`
	StatusMessages     bool     `yaml:"status_messages"`
}

const MaxIgnorePaths = 50

var BuiltinIgnorePaths = deployable.BuiltinIgnorePaths

func (s Source) DefaultIgnorePathsEnabled() bool {
	return s.DefaultIgnorePaths == nil || *s.DefaultIgnorePaths
}

func (s Source) IgnorePatterns() []string {
	var out []string
	if s.DefaultIgnorePathsEnabled() {
		out = append(out, BuiltinIgnorePaths...)
	}
	for _, p := range s.IgnorePaths {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func (s Source) DeploymentsEnabled() bool {
	return s.Deployments == nil || *s.Deployments
}

func (s Source) StatusesEnabled() bool {
	return s.Statuses == nil || *s.Statuses
}

type Image struct {
	Repository string `yaml:"repository"`
}

type AppImage struct {
	Repository     string    `yaml:"repository"`
	Paths          []string  `yaml:"paths"`
	Pin            Pin       `yaml:"pin"`
	ResolveTimeout *Duration `yaml:"resolve_timeout"`
}

func (i AppImage) ResolveTimeoutOrDefault() time.Duration {
	return resolveTimeoutOrDefault(i.ResolveTimeout)
}

func (i AppImage) withDefaults() AppImage {
	var paths []string
	for _, p := range i.Paths {
		paths = append(paths, cleanRelative(p))
	}
	i.Paths = paths
	i.Pin = i.Pin.withDefaults(i.Repository)
	i.ResolveTimeout = new(Duration(i.ResolveTimeoutOrDefault()))
	return i
}

func resolveTimeoutOrDefault(d *Duration) time.Duration {
	if d == nil {
		return DefaultImageResolveTimeout
	}
	return d.Std()
}

func (a App) ImageList() []AppImage {
	switch {
	case a.Promoted():
		return nil
	case len(a.Images) > 0:
		return a.Images
	}
	return []AppImage{{Repository: a.Image.Repository, Pin: a.Pin}}
}

func (a App) ImageRepository() string {
	if images := a.ImageList(); len(images) > 0 {
		return images[0].Repository
	}
	return ""
}

func (a App) firstPin() Pin {
	if images := a.ImageList(); len(images) > 0 {
		return images[0].Pin
	}
	return a.Pin
}

type GitOps struct {
	Repo         RepoName `yaml:"repo"`
	Branch       string   `yaml:"branch"`
	Path         string   `yaml:"path"`
	PinSourceRef bool     `yaml:"pin_source_ref"`
}

type PinStrategy string

const (
	PinKustomize PinStrategy = "kustomize"
	PinYAML      PinStrategy = "yaml"
)

type PinFormat string

const (
	PinFormatDigest    PinFormat = "digest"
	PinFormatReference PinFormat = "reference"
)

type Pin struct {
	Kustomize *KustomizePin `yaml:"kustomize"`
	YAML      *YAMLPin      `yaml:"yaml"`
}

type KustomizePin struct {
	Image string `yaml:"image"`
}

type YAMLPin struct {
	File   string    `yaml:"file"`
	Path   string    `yaml:"path"`
	Format PinFormat `yaml:"format"`
}

func (p Pin) Strategy() PinStrategy {
	switch {
	case p.Kustomize != nil && p.YAML == nil:
		return PinKustomize
	case p.YAML != nil && p.Kustomize == nil:
		return PinYAML
	default:
		return ""
	}
}

func (y YAMLPin) Segments() []string {
	if y.Path == "" {
		return nil
	}
	return strings.Split(y.Path, ".")
}

type DeployMode string

const (
	DeployCommit      DeployMode = "commit"
	DeployPullRequest DeployMode = "pull_request"
)

type Deploy struct {
	Mode     DeployMode `yaml:"mode"`
	MaxBatch *int       `yaml:"max_batch"`
}

func (d Deploy) BatchLimit() int {
	if d.MaxBatch == nil {
		return DefaultMaxBatch
	}
	return *d.MaxBatch
}

type ArgoCD struct {
	Application string    `yaml:"application"`
	Namespace   string    `yaml:"namespace"`
	SyncTimeout *Duration `yaml:"sync_timeout"`
}

func (a ArgoCD) Timeout() time.Duration {
	if a.SyncTimeout == nil {
		return core.DefaultSyncTimeout
	}
	return a.SyncTimeout.Std()
}

const (
	DefaultStagingBranch  = "doorstep-staging"
	PromotedStagingBranch = "doorstep-staging-promoted"
	ImagesStagingBranch   = "doorstep-staging-images"
	DefaultStagingTimeout = 30 * time.Minute
	StagingHealthGate     = "staging-health"
	StagingLockGate       = core.StagingLockGate
)

type Staging struct {
	Enabled bool      `yaml:"enabled"`
	Branch  string    `yaml:"branch"`
	Path    string    `yaml:"path"`
	Timeout *Duration `yaml:"timeout"`
}

func (s Staging) TimeoutOrDefault() time.Duration {
	if s.Timeout == nil {
		return DefaultStagingTimeout
	}
	return s.Timeout.Std()
}

type GateType string

const (
	GateChecks     GateType = "checks"
	GateLock       GateType = "lock"
	GateSchedule   GateType = "schedule"
	GateHealth     GateType = "health"
	GateSoak       GateType = "soak"
	GatePrometheus GateType = "prometheus"
	GateExternal   GateType = "external"
	GateBackup     GateType = "backup"
	GateJob        GateType = "job"
)

type GateWhen string

const (
	GateWhenMigration GateWhen = "migration"
	GateWhenAlways    GateWhen = "always"
)

const (
	DefaultTimeoutAllowance    = 10 * time.Minute
	DefaultExternalGateTimeout = 24 * time.Hour
	DefaultBackupTimeout       = 30 * time.Minute
	DefaultBackupKeep          = 3
)

type GatePhase string

const (
	PhaseBefore  GatePhase = "before"
	PhaseStaging GatePhase = "staging"
	PhaseAfter   GatePhase = "after"
)

type Gates struct {
	Before  []Gate `yaml:"before"`
	Staging []Gate `yaml:"staging"`
	After   []Gate `yaml:"after"`
}

func (g Gates) All() []Gate {
	return slices.Concat(g.Before, g.Staging, g.After)
}

type Gate struct {
	Type             GateType     `yaml:"type"`
	Name             string       `yaml:"name"`
	Timeout          *Duration    `yaml:"timeout"`
	Duration         Duration     `yaml:"duration"`
	Timezone         string       `yaml:"timezone"`
	ApplyToRollbacks bool         `yaml:"apply_to_rollbacks"`
	Windows          []Window     `yaml:"windows"`
	Server           string       `yaml:"server"`
	Query            string       `yaml:"query"`
	Condition        string       `yaml:"condition"`
	Interval         *Duration    `yaml:"interval"`
	InitialDelay     Duration     `yaml:"initial_delay"`
	SuccessThreshold *int         `yaml:"success_threshold"`
	FailureThreshold *int         `yaml:"failure_threshold"`
	NoData           NoDataPolicy `yaml:"no_data"`
	Baseline         *Baseline    `yaml:"baseline"`
	Reporters        []string     `yaml:"reporters"`
	When             GateWhen     `yaml:"when"`
	Webhook          *GateWebhook `yaml:"webhook"`
	CronJob          string       `yaml:"cronjob"`
	CNPG             string       `yaml:"cnpg"`
	Keep             *int         `yaml:"keep"`
	Job              *JobGate     `yaml:"job"`
}

type BackupSourceKind string

const (
	BackupCronJob BackupSourceKind = "cronjob"
	BackupCNPG    BackupSourceKind = "cnpg"
)

type BackupSource struct {
	Kind      BackupSourceKind
	Namespace string
	Name      string
}

func (s BackupSource) String() string {
	return s.Namespace + "/" + s.Name
}

func (g Gate) BackupSource() (BackupSource, bool) {
	kind, ref := BackupCronJob, g.CronJob
	if ref == "" {
		kind, ref = BackupCNPG, g.CNPG
	}
	namespace, name, ok := strings.Cut(ref, "/")
	if !ok {
		return BackupSource{}, false
	}
	return BackupSource{Kind: kind, Namespace: namespace, Name: name}, true
}

func (g Gate) BackupKeep() int {
	if g.Keep == nil {
		return DefaultBackupKeep
	}
	return *g.Keep
}

type GateWebhook struct {
	URL        string `yaml:"url"`
	URLEnv     string `yaml:"url_env"`
	URLFile    string `yaml:"url_file"`
	SecretEnv  string `yaml:"secret_env"`
	SecretFile string `yaml:"secret_file"`
}

func (g Gate) WebhookEndpoint(app string) (SecretRef, bool) {
	if g.Webhook == nil {
		return SecretRef{}, false
	}
	return SecretRef{Label: g.label(app, "url"), Value: g.Webhook.URL, Env: g.Webhook.URLEnv, File: g.Webhook.URLFile}, true
}

func (g Gate) WebhookSecret(app string) (SecretRef, bool) {
	if g.Webhook == nil {
		return SecretRef{}, false
	}
	ref := SecretRef{Label: g.label(app, "secret"), Env: g.Webhook.SecretEnv, File: g.Webhook.SecretFile}
	return ref, ref.Env != "" || ref.File != ""
}

func (g Gate) label(app, field string) string {
	return "app " + app + " gate " + g.Name + " " + field
}

type WindowEffect string

const (
	WindowAllow WindowEffect = "allow"
	WindowDeny  WindowEffect = "deny"
)

type Window struct {
	Effect   WindowEffect `yaml:"effect"`
	Cron     string       `yaml:"cron"`
	Duration Duration     `yaml:"duration"`
	Timezone string       `yaml:"timezone"`
	Name     string       `yaml:"name"`
}

type gateSpec struct {
	phases              []GatePhase
	allowsTimeout       bool
	defaultTimeout      func(Gate) time.Duration
	requiresDuration    bool
	requiresWindows     bool
	allowsRollbackOptIn bool
	prometheus          bool
	allowsReporters     bool
	backup              bool
	requiresJob         bool
}

func gateSpecs() map[GateType]gateSpec {
	before := []GatePhase{PhaseBefore}
	after := []GatePhase{PhaseAfter}
	afterOrStaging := []GatePhase{PhaseStaging, PhaseAfter}
	return map[GateType]gateSpec{
		GateChecks:     {phases: before, allowsTimeout: true, defaultTimeout: fixedTimeout(30 * time.Minute)},
		GateLock:       {phases: before},
		GateSchedule:   {phases: before, requiresWindows: true},
		GateHealth:     {phases: afterOrStaging, allowsTimeout: true, defaultTimeout: fixedTimeout(10 * time.Minute)},
		GateSoak:       {phases: afterOrStaging, allowsTimeout: true, defaultTimeout: soakTimeout, requiresDuration: true},
		GatePrometheus: {phases: after, allowsTimeout: true, defaultTimeout: prometheusTimeout, prometheus: true},
		GateExternal:   {phases: []GatePhase{PhaseBefore, PhaseStaging, PhaseAfter}, allowsTimeout: true, defaultTimeout: fixedTimeout(DefaultExternalGateTimeout), allowsRollbackOptIn: true, allowsReporters: true},
		GateBackup:     {phases: before, allowsTimeout: true, defaultTimeout: fixedTimeout(DefaultBackupTimeout), allowsRollbackOptIn: true, backup: true},
		GateJob:        {phases: afterOrStaging, allowsTimeout: true, defaultTimeout: fixedTimeout(10 * time.Minute), requiresJob: true},
	}
}

func fixedTimeout(d time.Duration) func(Gate) time.Duration {
	return func(Gate) time.Duration { return d }
}

func soakTimeout(g Gate) time.Duration {
	return g.Duration.Std() + DefaultTimeoutAllowance
}

type NotificationType string

const (
	NotifySlack   NotificationType = "slack"
	NotifyWebhook NotificationType = "webhook"
)

type Notification struct {
	Name           string           `yaml:"name"`
	Type           NotificationType `yaml:"type"`
	WebhookURLEnv  string           `yaml:"webhook_url_env"`
	WebhookURLFile string           `yaml:"webhook_url_file"`
	URL            string           `yaml:"url"`
	URLEnv         string           `yaml:"url_env"`
	URLFile        string           `yaml:"url_file"`
	SecretEnv      string           `yaml:"secret_env"`
	SecretFile     string           `yaml:"secret_file"`
	Headers        []Header         `yaml:"headers"`
	AllowHTTPAuth  bool             `yaml:"allow_http_auth"`
	Events         []string         `yaml:"events"`
}

func (n Notification) EventNames() []string {
	if n.Events == nil {
		return DefaultNotificationEvents()
	}
	return slices.Clone(n.Events)
}

func (n Notification) Endpoint() SecretRef {
	if n.Type == NotifySlack {
		return SecretRef{Label: n.label("webhook_url"), Env: n.WebhookURLEnv, File: n.WebhookURLFile}
	}
	return SecretRef{Label: n.label("url"), Value: n.URL, Env: n.URLEnv, File: n.URLFile}
}

func (n Notification) SigningSecret() (SecretRef, bool) {
	ref := SecretRef{Label: n.label("secret"), Env: n.SecretEnv, File: n.SecretFile}
	return ref, ref.Env != "" || ref.File != ""
}

func (n Notification) label(field string) string {
	return "notification " + n.Name + " " + field
}

func (a App) withDefaults() App {
	a.Source.Branch = orDefault(a.Source.Branch, DefaultBranch)
	a.Source.RequiredChecks = slices.Clone(a.Source.RequiredChecks)
	a.Source.IgnorePaths = slices.Clone(a.Source.IgnorePaths)
	if a.Source.DefaultIgnorePaths != nil {
		a.Source.DefaultIgnorePaths = new(*a.Source.DefaultIgnorePaths)
	}
	if a.Source.Deployments != nil {
		a.Source.Deployments = new(*a.Source.Deployments)
	}
	if a.Source.Statuses != nil {
		a.Source.Statuses = new(*a.Source.Statuses)
	}
	if a.Promote != nil {
		paths := make([]string, len(a.Promote.Paths))
		for i, p := range a.Promote.Paths {
			paths[i] = cleanRelative(p)
		}
		promote := Promote{Paths: paths, After: slices.Clone(a.Promote.After)}
		for _, img := range a.Promote.Images {
			promote.Images = append(promote.Images, img.withDefaults())
		}
		if len(promote.After) > 0 {
			promote.AfterTimeout = new(Duration(a.Promote.AfterTimeoutOrDefault()))
		} else if a.Promote.AfterTimeout != nil {
			promote.AfterTimeout = new(*a.Promote.AfterTimeout)
		}
		if a.Promote.Sync != nil {
			sync := *a.Promote.Sync
			sync.Timeout = new(Duration(sync.TimeoutOrDefault()))
			promote.Sync = &sync
		}
		a.Promote = &promote
	} else {
		a.GitOps.Branch = orDefault(a.GitOps.Branch, DefaultBranch)
		a.GitOps.Path = cleanRelative(a.GitOps.Path)
		if len(a.Images) > 0 {
			images := make([]AppImage, 0, len(a.Images))
			for _, img := range a.Images {
				images = append(images, img.withDefaults())
			}
			a.Images = images
		} else {
			a.Pin = a.Pin.withDefaults(a.Image.Repository)
		}
		a.Deploy.Mode = orDefault(a.Deploy.Mode, DeployCommit)
	}
	maxBatch := a.Deploy.BatchLimit()
	a.Deploy.MaxBatch = &maxBatch
	if !a.CheckSynced() {
		a.ArgoCD.Application = orDefault(a.ArgoCD.Application, a.Name)
		a.ArgoCD.Namespace = orDefault(a.ArgoCD.Namespace, DefaultArgoCDNamespace)
		a.ArgoCD.SyncTimeout = new(Duration(a.ArgoCD.Timeout()))
	}
	a.Gates = a.Gates.withDefaults(a.Staging.Enabled, a.CheckSynced())
	a.Staging = a.Staging.withDefaults(a.stagingBranch())
	a.Notify = slices.Clone(a.Notify)
	if a.Migrations != nil {
		m := Migrations{Labels: slices.Clone(a.Migrations.Labels), Trailer: new(a.Migrations.TrailerEnabled()), Paths: slices.Clone(a.Migrations.Paths)}
		a.Migrations = &m
	}
	if a.Retry != nil {
		a.Retry = a.Retry.clone()
	}
	return a
}

func (r Retry) clone() *Retry {
	out := Retry{}
	if r.Enabled != nil {
		out.Enabled = new(*r.Enabled)
	}
	if r.MaxAttempts != nil {
		out.MaxAttempts = new(*r.MaxAttempts)
	}
	if r.Backoff != nil {
		out.Backoff = new(*r.Backoff)
	}
	if r.MaxBackoff != nil {
		out.MaxBackoff = new(*r.MaxBackoff)
	}
	return &out
}

func (i PromoteImage) withDefaults() PromoteImage {
	out := PromoteImage{Repository: i.Repository, ResolveTimeout: new(Duration(i.ResolveTimeoutOrDefault()))}
	for _, p := range i.Paths {
		out.Paths = append(out.Paths, cleanRelative(p))
	}
	if len(i.Pins) > 0 {
		if i.Pin.set() {
			out.Pin = i.Pin
		}
		for _, p := range i.Pins {
			out.Pins = append(out.Pins, p.withDefaults(i.Repository))
		}
		return out
	}
	out.Pin = i.Pin.withDefaults(i.Repository)
	return out
}

func (p Pin) withDefaults(repository string) Pin {
	if p.Kustomize == nil && p.YAML == nil {
		return Pin{Kustomize: &KustomizePin{Image: repository}}
	}
	var out Pin
	if p.Kustomize != nil {
		k := *p.Kustomize
		k.Image = orDefault(k.Image, repository)
		out.Kustomize = &k
	}
	if p.YAML != nil {
		y := *p.YAML
		y.File = cleanRelative(y.File)
		y.Format = orDefault(y.Format, PinFormatDigest)
		out.YAML = &y
	}
	return out
}

func (a App) stagingBranch() string {
	switch {
	case a.Promoted():
		return PromotedStagingBranch
	case len(a.Images) > 0:
		return ImagesStagingBranch
	}
	return DefaultStagingBranch
}

func (s Staging) withDefaults(branch string) Staging {
	s.Branch = orDefault(s.Branch, branch)
	s.Path = cleanRelative(s.Path)
	s.Timeout = new(Duration(s.TimeoutOrDefault()))
	return s
}

func (g Gates) withDefaults(staging, checkSynced bool) Gates {
	specs := gateSpecs()
	var stagingFallback []Gate
	if staging {
		stagingFallback = []Gate{{Type: GateHealth, Name: StagingHealthGate}}
	}
	afterFallback := []Gate{{Type: GateHealth}}
	if checkSynced {
		afterFallback = nil
	}
	return Gates{
		Before:  gatesWithDefaults(g.Before, []Gate{{Type: GateChecks}}, PhaseBefore, specs),
		Staging: gatesWithDefaults(g.Staging, stagingFallback, PhaseStaging, specs),
		After:   gatesWithDefaults(g.After, afterFallback, PhaseAfter, specs),
	}
}

func gatesWithDefaults(gates, fallback []Gate, phase GatePhase, specs map[GateType]gateSpec) []Gate {
	if gates == nil {
		gates = fallback
	}
	if gates == nil {
		return nil
	}
	out := make([]Gate, 0, len(gates))
	for _, g := range gates {
		g.Name = orDefault(g.Name, string(g.Type))
		spec, known := specs[g.Type]
		if known && spec.prometheus {
			g = g.withPrometheusDefaults()
		} else {
			g = g.withCopiedPointers()
		}
		if known && spec.defaultTimeout != nil && g.Timeout == nil && phase != PhaseStaging {
			timeout := Duration(spec.defaultTimeout(g))
			g.Timeout = &timeout
		} else if g.Timeout != nil {
			timeout := *g.Timeout
			g.Timeout = &timeout
		}
		if known && spec.requiresWindows {
			g.Timezone = orDefault(g.Timezone, DefaultScheduleZone)
		}
		g.Reporters = slices.Clone(g.Reporters)
		if known && spec.backup {
			g.When = orDefault(g.When, GateWhenMigration)
		}
		if known && spec.backup && g.CNPG != "" && g.Keep == nil {
			g.Keep = new(DefaultBackupKeep)
		}
		if g.Webhook != nil {
			webhook := *g.Webhook
			g.Webhook = &webhook
		}
		if g.Job != nil {
			job := *g.Job
			g.Job = &job
		}
		g.Windows = slices.Clone(g.Windows)
		for i := range g.Windows {
			g.Windows[i].Timezone = orDefault(g.Windows[i].Timezone, g.Timezone)
		}
		out = append(out, g)
	}
	return out
}

func orDefault[T ~string](v, fallback T) T {
	if v == "" {
		return fallback
	}
	return v
}

func cleanRelative(p string) string {
	if p == "" {
		return ""
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func (p Pin) target(gitops GitOps) (string, bool) {
	file := "kustomization"
	var key string
	switch p.Strategy() {
	case PinKustomize:
		key = "kustomize image " + p.Kustomize.Image
	case PinYAML:
		file = p.YAML.File
		key = "yaml path " + p.YAML.Path
	default:
		return "", false
	}
	return strings.Join([]string{
		strings.ToLower(string(gitops.Repo)),
		gitops.Branch,
		path.Join(gitops.Path, file),
		key,
	}, "\x00"), true
}

func (a App) pinFile() (string, bool) {
	switch a.firstPin().Strategy() {
	case PinKustomize:
		return path.Join(a.GitOps.Path, "kustomization.yaml"), true
	case PinYAML:
		return path.Join(a.GitOps.Path, a.firstPin().YAML.File), true
	default:
		return "", false
	}
}

func (a App) PinFiles() []string {
	file, ok := a.pinFile()
	if !ok {
		return nil
	}
	names := []string{"kustomization.yaml", "kustomization.yml", "Kustomization"}
	if !slices.Contains(names, path.Base(file)) {
		return []string{file}
	}
	for i, name := range names {
		names[i] = path.Join(path.Dir(file), name)
	}
	return names
}

func (a App) kustomizationDir() (string, bool) {
	var dir string
	switch a.firstPin().Strategy() {
	case PinKustomize:
		dir = path.Clean(a.GitOps.Path)
	case PinYAML:
		file := path.Join(a.GitOps.Path, a.firstPin().YAML.File)
		if base := path.Base(file); base != "kustomization.yaml" && base != "kustomization.yml" {
			return "", false
		}
		dir = path.Dir(file)
	default:
		return "", false
	}
	return strings.Join([]string{strings.ToLower(string(a.GitOps.Repo)), a.GitOps.Branch, dir}, "\x00"), true
}
