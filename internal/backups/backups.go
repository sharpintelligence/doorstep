package backups

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/kube"
)

type Kind string

const (
	KindCronJob Kind = "cronjob"
	KindCNPG    Kind = "cnpg"
)

type State string

const (
	StateRunning   State = "running"
	StateSucceeded State = "succeeded"
	StateFailed    State = "failed"
)

const (
	instantiateAnnotation = "cronjob.kubernetes.io/instantiate"
	conditionTrue         = "True"
	pluginMethod          = "plugin"
	barmanMethod          = "barmanObjectStore"
	snapshotMethod        = "volumeSnapshot"
	phaseCompleted        = "completed"
)

var (
	ErrNotFound       = errors.New("backup run not found")
	ErrSourceNotFound = errors.New("backup source not found")
	ErrNoMethod       = errors.New("cluster has no backup configured")
	ErrForeign        = errors.New("name already used by another run")
	ErrRejected       = errors.New("kubernetes rejected the request")
)

type Client interface {
	Get(ctx context.Context, path string, query url.Values, out any) error
	Create(ctx context.Context, path string, in, out any) error
	Delete(ctx context.Context, path string, options any) error
}

type Runner struct {
	client Client
}

type Run struct {
	Kind      Kind
	Namespace string
	Source    string
	Name      string
	Labels    map[string]string
}

type Status struct {
	State  State
	Detail string
}

func New(client Client) (*Runner, error) {
	if client == nil {
		return nil, errors.New("backups: a kubernetes client is required")
	}
	return &Runner{client: client}, nil
}

func (r *Runner) Start(ctx context.Context, run Run) (Status, error) {
	if err := run.validate(); err != nil {
		return Status{}, err
	}
	var (
		body any
		err  error
	)
	switch run.Kind {
	case KindCronJob:
		body, err = r.jobFromCronJob(ctx, run)
	case KindCNPG:
		body, err = r.clusterBackup(ctx, run)
	}
	if err != nil {
		return Status{}, err
	}
	err = r.client.Create(ctx, run.collection(), body, &json.RawMessage{})
	switch {
	case kube.IsAlreadyExists(err):
		return r.Status(ctx, run)
	case rejected(err):
		return Status{}, fmt.Errorf("create %s: %w: %w", run.describe(), ErrRejected, err)
	case err != nil:
		return Status{}, fmt.Errorf("create %s: %w", run.describe(), err)
	}
	return Status{State: StateRunning}, nil
}

func (r *Runner) Status(ctx context.Context, run Run) (Status, error) {
	if err := run.validate(); err != nil {
		return Status{}, err
	}
	path := run.collection() + "/" + url.PathEscape(run.Name)
	var (
		status Status
		labels map[string]string
		err    error
	)
	switch run.Kind {
	case KindCronJob:
		var job jobObject
		err = r.client.Get(ctx, path, nil, &job)
		status, labels = job.status(), job.Metadata.Labels
	case KindCNPG:
		var backup backupObject
		err = r.client.Get(ctx, path, nil, &backup)
		status, labels = backup.status(), backup.Metadata.Labels
	}
	switch {
	case kube.IsNotFound(err):
		return Status{}, fmt.Errorf("%s: %w: %w", run.describe(), ErrNotFound, err)
	case err != nil:
		return Status{}, fmt.Errorf("read %s: %w", run.describe(), err)
	}
	for key, want := range run.Labels {
		if labels[key] != want {
			return Status{}, fmt.Errorf("%s: %w: label %s is %q, want %q", run.describe(), ErrForeign, key, labels[key], want)
		}
	}
	return status, nil
}

func rejected(err error) bool {
	status, ok := errors.AsType[*kube.StatusError](err)
	if !ok || status.Code < http.StatusBadRequest || status.Code >= http.StatusInternalServerError {
		return false
	}
	switch status.Code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests:
		return false
	default:
		return true
	}
}

func (run Run) validate() error {
	for _, s := range []string{run.Namespace, run.Source, run.Name} {
		if s == "" || s == "." || s == ".." || strings.Contains(s, "/") {
			return fmt.Errorf("backups: invalid reference %q/%q run %q", run.Namespace, run.Source, run.Name)
		}
	}
	switch run.Kind {
	case KindCronJob, KindCNPG:
		return nil
	default:
		return fmt.Errorf("backups: unknown kind %q", run.Kind)
	}
}

func (run Run) collection() string {
	ns := url.PathEscape(run.Namespace)
	if run.Kind == KindCNPG {
		return "/apis/postgresql.cnpg.io/v1/namespaces/" + ns + "/backups"
	}
	return "/apis/batch/v1/namespaces/" + ns + "/jobs"
}

func (run Run) describe() string {
	if run.Kind == KindCNPG {
		return "Backup " + run.Namespace + "/" + run.Name
	}
	return "Job " + run.Namespace + "/" + run.Name
}

type metadata struct {
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace"`
	Labels          map[string]string `json:"labels,omitempty"`
	Annotations     map[string]string `json:"annotations,omitempty"`
	OwnerReferences []ownerReference  `json:"ownerReferences,omitempty"`
}

type ownerReference struct {
	APIVersion         string `json:"apiVersion"`
	Kind               string `json:"kind"`
	Name               string `json:"name"`
	UID                string `json:"uid"`
	Controller         bool   `json:"controller"`
	BlockOwnerDeletion bool   `json:"blockOwnerDeletion"`
}

type cronJobObject struct {
	Metadata struct {
		UID string `json:"uid"`
	} `json:"metadata"`
	Spec struct {
		JobTemplate struct {
			Metadata struct {
				Labels      map[string]string `json:"labels"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec json.RawMessage `json:"spec"`
		} `json:"jobTemplate"`
	} `json:"spec"`
}

type jobManifest struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Metadata   metadata        `json:"metadata"`
	Spec       json.RawMessage `json:"spec"`
}

func (r *Runner) jobFromCronJob(ctx context.Context, run Run) (jobManifest, error) {
	var cron cronJobObject
	path := "/apis/batch/v1/namespaces/" + url.PathEscape(run.Namespace) + "/cronjobs/" + url.PathEscape(run.Source)
	err := r.client.Get(ctx, path, nil, &cron)
	switch {
	case kube.IsNotFound(err):
		return jobManifest{}, fmt.Errorf("CronJob %s/%s: %w: %w", run.Namespace, run.Source, ErrSourceNotFound, err)
	case err != nil:
		return jobManifest{}, fmt.Errorf("read CronJob %s/%s: %w", run.Namespace, run.Source, err)
	}
	template := cron.Spec.JobTemplate
	if len(template.Spec) == 0 {
		return jobManifest{}, fmt.Errorf("CronJob %s/%s has no job template", run.Namespace, run.Source)
	}
	annotations := maps.Clone(template.Metadata.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[instantiateAnnotation] = "manual"
	return jobManifest{
		APIVersion: "batch/v1",
		Kind:       "Job",
		Metadata: metadata{
			Name:        run.Name,
			Namespace:   run.Namespace,
			Labels:      merged(template.Metadata.Labels, run.Labels),
			Annotations: annotations,
			OwnerReferences: []ownerReference{{
				APIVersion: "batch/v1", Kind: "CronJob", Name: run.Source, UID: cron.Metadata.UID,
				Controller: true, BlockOwnerDeletion: false,
			}},
		},
		Spec: template.Spec,
	}, nil
}

type clusterObject struct {
	Spec struct {
		Backup *struct {
			BarmanObjectStore json.RawMessage `json:"barmanObjectStore"`
			VolumeSnapshot    json.RawMessage `json:"volumeSnapshot"`
		} `json:"backup"`
		Plugins []struct {
			Name          string `json:"name"`
			Enabled       *bool  `json:"enabled"`
			IsWALArchiver *bool  `json:"isWALArchiver"`
		} `json:"plugins"`
	} `json:"spec"`
}

type backupManifest struct {
	APIVersion string     `json:"apiVersion"`
	Kind       string     `json:"kind"`
	Metadata   metadata   `json:"metadata"`
	Spec       backupSpec `json:"spec"`
}

type backupSpec struct {
	Cluster             localReference  `json:"cluster"`
	Method              string          `json:"method,omitempty"`
	PluginConfiguration *localReference `json:"pluginConfiguration,omitempty"`
}

type localReference struct {
	Name string `json:"name"`
}

func (r *Runner) clusterBackup(ctx context.Context, run Run) (backupManifest, error) {
	var cluster clusterObject
	path := "/apis/postgresql.cnpg.io/v1/namespaces/" + url.PathEscape(run.Namespace) + "/clusters/" + url.PathEscape(run.Source)
	err := r.client.Get(ctx, path, nil, &cluster)
	switch {
	case kube.IsNotFound(err):
		return backupManifest{}, fmt.Errorf("CloudNativePG cluster %s/%s: %w: %w", run.Namespace, run.Source, ErrSourceNotFound, err)
	case err != nil:
		return backupManifest{}, fmt.Errorf("read CloudNativePG cluster %s/%s: %w", run.Namespace, run.Source, err)
	}
	spec := backupSpec{Cluster: localReference{Name: run.Source}}
	switch plugin, ok := cluster.walArchiver(); {
	case ok:
		spec.Method = pluginMethod
		spec.PluginConfiguration = &localReference{Name: plugin}
	case cluster.Spec.Backup != nil && present(cluster.Spec.Backup.BarmanObjectStore):
		spec.Method = barmanMethod
	case cluster.Spec.Backup != nil && present(cluster.Spec.Backup.VolumeSnapshot):
		spec.Method = snapshotMethod
	default:
		return backupManifest{}, fmt.Errorf("CloudNativePG cluster %s/%s: %w", run.Namespace, run.Source, ErrNoMethod)
	}
	return backupManifest{
		APIVersion: "postgresql.cnpg.io/v1",
		Kind:       "Backup",
		Metadata:   metadata{Name: run.Name, Namespace: run.Namespace, Labels: maps.Clone(run.Labels)},
		Spec:       spec,
	}, nil
}

func (c clusterObject) walArchiver() (string, bool) {
	for _, p := range c.Spec.Plugins {
		if p.Name != "" && p.IsWALArchiver != nil && *p.IsWALArchiver && (p.Enabled == nil || *p.Enabled) {
			return p.Name, true
		}
	}
	return "", false
}

func present(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

func merged(base, overlay map[string]string) map[string]string {
	out := maps.Clone(base)
	if out == nil {
		out = map[string]string{}
	}
	maps.Copy(out, overlay)
	return out
}

type objectLabels struct {
	Labels map[string]string `json:"labels"`
}

type jobObject struct {
	Metadata objectLabels `json:"metadata"`
	Status   struct {
		Active     int32 `json:"active"`
		Failed     int32 `json:"failed"`
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

func (j jobObject) status() Status {
	for _, c := range j.Status.Conditions {
		if c.Status != conditionTrue {
			continue
		}
		switch c.Type {
		case "Complete":
			return Status{State: StateSucceeded}
		case "Failed":
			return Status{State: StateFailed, Detail: joinDetail(c.Reason, c.Message)}
		}
	}
	return Status{State: StateRunning, Detail: strconv.Itoa(int(j.Status.Active)) + " active, " + strconv.Itoa(int(j.Status.Failed)) + " failed"}
}

type backupObject struct {
	Metadata objectLabels `json:"metadata"`
	Status   struct {
		Phase string `json:"phase"`
		Error string `json:"error"`
	} `json:"status"`
}

func (b backupObject) status() Status {
	switch phase := b.Status.Phase; phase {
	case phaseCompleted:
		return Status{State: StateSucceeded}
	case "failed", "walArchivingFailing":
		return Status{State: StateFailed, Detail: joinDetail(phase, b.Status.Error)}
	case "":
		return Status{State: StateRunning, Detail: "new"}
	default:
		return Status{State: StateRunning, Detail: phase}
	}
}

func joinDetail(reason, message string) string {
	switch {
	case reason == "":
		return message
	case message == "":
		return reason
	default:
		return reason + ": " + message
	}
}
