package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"

	"go.yaml.in/yaml/v3"
)

const (
	EnvConfig    = "DOORSTEP_CONFIG"
	maxFileBytes = 1 << 20
)

type File struct {
	Server        FileServer         `yaml:"server"`
	Log           FileLog            `yaml:"log"`
	Database      FileDatabase       `yaml:"database"`
	GitHub        FileGitHub         `yaml:"github"`
	Registry      FileRegistry       `yaml:"registry"`
	Locks         FileLocks          `yaml:"locks"`
	Kubernetes    FileKubernetes     `yaml:"kubernetes"`
	Intake        FileIntake         `yaml:"intake"`
	Engine        FileEngine         `yaml:"engine"`
	Auth          Auth               `yaml:"auth"`
	Notifications []Notification     `yaml:"notifications"`
	Prometheus    []PrometheusServer `yaml:"prometheus"`
	Apps          []App              `yaml:"apps"`
	APITokens     []APIToken         `yaml:"api_tokens"`

	DelegatedMerge *DelegatedMerge `yaml:"delegated_merge"`
}

type FileServer struct {
	ListenAddr        *string   `yaml:"listen_addr"`
	MetricsListenAddr *string   `yaml:"metrics_listen_addr"`
	ShutdownDelay     *Duration `yaml:"shutdown_delay"`
	ShutdownTimeout   *Duration `yaml:"shutdown_timeout"`
	PublicURL         *string   `yaml:"public_url"`
}

type FileLog struct {
	Level  *string `yaml:"level"`
	Format *string `yaml:"format"`
}

type FileDatabase struct {
	URLFile *string `yaml:"url_file"`
}

type FileGitHub struct {
	AppID             *string `yaml:"app_id"`
	PrivateKeyFile    *string `yaml:"private_key_file"`
	APIURL            *string `yaml:"api_url"`
	WebhookSecretFile *string `yaml:"webhook_secret_file"`
}

type FileRegistry struct {
	CredentialsFile *string `yaml:"credentials_file"`
}

type FileLocks struct {
	ReminderInterval *Duration `yaml:"reminder_interval"`
}

type FileKubernetes struct {
	Kubeconfig     *string `yaml:"kubeconfig"`
	Context        *string `yaml:"context"`
	PodDiagnostics *bool   `yaml:"pod_diagnostics"`
}

type FileIntake struct {
	PollInterval *Duration `yaml:"poll_interval"`
}

type FileEngine struct {
	Concurrency *int `yaml:"concurrency"`
}

func Parse(r io.Reader) (File, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxFileBytes+1))
	if err != nil {
		return File{}, err
	}
	if len(data) > maxFileBytes {
		return File{}, fmt.Errorf("file is larger than the %d byte limit", maxFileBytes)
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var f File
	if err := dec.Decode(&f); err != nil {
		if errors.Is(err, io.EOF) {
			return File{}, nil
		}
		return File{}, err
	}
	var next yaml.Node
	switch err := dec.Decode(&next); {
	case errors.Is(err, io.EOF):
		return f, nil
	case err != nil:
		return File{}, err
	default:
		return File{}, errors.New("multiple YAML documents are not supported")
	}
}

func (f File) Apply(base Config) Config {
	cfg := base
	if f.Server.ListenAddr != nil {
		cfg.Server.ListenAddr = *f.Server.ListenAddr
	}
	if f.Server.MetricsListenAddr != nil {
		cfg.Server.MetricsListenAddr = *f.Server.MetricsListenAddr
	}
	if f.Server.ShutdownDelay != nil {
		cfg.Server.ShutdownDelay = f.Server.ShutdownDelay.Std()
	}
	if f.Server.ShutdownTimeout != nil {
		cfg.Server.ShutdownTimeout = f.Server.ShutdownTimeout.Std()
	}
	if f.Server.PublicURL != nil {
		cfg.Server.PublicURL = *f.Server.PublicURL
	}
	if f.Log.Level != nil {
		cfg.Log.Level = *f.Log.Level
	}
	if f.Log.Format != nil {
		cfg.Log.Format = *f.Log.Format
	}
	if f.Database.URLFile != nil {
		cfg.Database = Database{URLFile: *f.Database.URLFile}
	}
	if f.GitHub.AppID != nil {
		cfg.GitHub.AppID = *f.GitHub.AppID
	}
	if f.GitHub.PrivateKeyFile != nil {
		cfg.GitHub.PrivateKey = ""
		cfg.GitHub.PrivateKeyFile = *f.GitHub.PrivateKeyFile
	}
	if f.GitHub.APIURL != nil {
		cfg.GitHub.APIURL = *f.GitHub.APIURL
	}
	if f.GitHub.WebhookSecretFile != nil {
		cfg.GitHub.WebhookSecret = ""
		cfg.GitHub.WebhookSecretFile = *f.GitHub.WebhookSecretFile
	}
	if f.Registry.CredentialsFile != nil {
		cfg.Registry.CredentialsFile = *f.Registry.CredentialsFile
	}
	if f.Locks.ReminderInterval != nil {
		cfg.Locks.ReminderInterval = f.Locks.ReminderInterval.Std()
	}
	if f.Kubernetes.Kubeconfig != nil {
		cfg.Kubernetes.Kubeconfig = *f.Kubernetes.Kubeconfig
	}
	if f.Kubernetes.Context != nil {
		cfg.Kubernetes.Context = *f.Kubernetes.Context
	}
	if f.Kubernetes.PodDiagnostics != nil {
		cfg.Kubernetes.PodDiagnostics = *f.Kubernetes.PodDiagnostics
	}
	if f.Intake.PollInterval != nil {
		cfg.Intake.PollInterval = f.Intake.PollInterval.Std()
	}
	if f.Engine.Concurrency != nil {
		cfg.Engine.Concurrency = *f.Engine.Concurrency
	}
	return cfg
}

func (f File) Catalog() Catalog {
	c := Catalog{Notifications: slices.Clone(f.Notifications), Auth: f.Auth.withDefaults(), DelegatedMerge: f.DelegatedMerge.clone(), APITokens: slices.Clone(f.APITokens)}
	for i := range c.Notifications {
		c.Notifications[i].Events = slices.Clone(c.Notifications[i].Events)
		c.Notifications[i].Headers = slices.Clone(c.Notifications[i].Headers)
	}
	c.Prometheus = slices.Clone(f.Prometheus)
	for _, a := range f.Apps {
		c.Apps = append(c.Apps, a.withDefaults())
	}
	if len(c.Prometheus) == 1 {
		c.fillPrometheusServer(c.Prometheus[0].Name)
	}
	return c
}
