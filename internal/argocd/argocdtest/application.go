package argocdtest

import (
	"strconv"
	"time"
)

type Application struct {
	Namespace      string
	Name           string
	RepoURL        string
	TargetRevision string
	Sources        []string
	SourceSpecs    []Source
	Automated      bool
	Sync           string
	Revision       string
	Revisions      []string
	Health         string
	HealthMessage  string
	Operation      *Operation
	Conditions     []Condition
	Resources      []Resource
	ReconciledAt   time.Time
}

type Source struct {
	RepoURL        string
	Path           string
	TargetRevision string
	Chart          string
	Ref            string
	ValueFiles     []string
}

func (s Source) object() map[string]any {
	out := map[string]any{"repoURL": s.RepoURL, "targetRevision": s.TargetRevision}
	for key, value := range map[string]string{"path": s.Path, "chart": s.Chart, "ref": s.Ref} {
		if value != "" {
			out[key] = value
		}
	}
	if len(s.ValueFiles) > 0 {
		out["helm"] = map[string]any{"valueFiles": s.ValueFiles}
	}
	return out
}

type Operation struct {
	Phase         string
	Message       string
	Revision      string
	Revisions     []string
	Resources     []SyncResource
	StartedAt     time.Time
	FinishedAt    time.Time
	WithoutResult bool
}

type SyncResource struct {
	Group     string
	Kind      string
	Namespace string
	Name      string
	Status    string
	Message   string
	HookPhase string
}

type Condition struct {
	Type    string
	Message string
}

type Resource struct {
	Group         string
	Kind          string
	Namespace     string
	Name          string
	Status        string
	Health        string
	HealthMessage string
}

func Synced(namespace, name, repoURL, revision string) Application {
	return Application{
		Namespace: namespace,
		Name:      name,
		RepoURL:   repoURL,
		Automated: true,
		Sync:      "Synced",
		Revision:  revision,
		Health:    "Healthy",
		Operation: &Operation{Phase: "Succeeded", Message: "successfully synced (all tasks run)", Revision: revision},
	}
}

func (a Application) Clone() Application {
	out := a
	out.Sources = append([]string(nil), a.Sources...)
	out.SourceSpecs = append([]Source(nil), a.SourceSpecs...)
	out.Revisions = append([]string(nil), a.Revisions...)
	out.Conditions = append([]Condition(nil), a.Conditions...)
	out.Resources = append([]Resource(nil), a.Resources...)
	if a.Operation != nil {
		op := *a.Operation
		op.Revisions = append([]string(nil), a.Operation.Revisions...)
		op.Resources = append([]SyncResource(nil), a.Operation.Resources...)
		out.Operation = &op
	}
	return out
}

func (a Application) Object(resourceVersion int) map[string]any {
	spec := map[string]any{"project": "default", "destination": map[string]any{"server": "https://kubernetes.default.svc", "namespace": a.Name}}
	revision := a.TargetRevision
	if revision == "" {
		revision = "main"
	}
	switch {
	case len(a.SourceSpecs) > 0:
		sources := make([]any, 0, len(a.SourceSpecs))
		for _, source := range a.SourceSpecs {
			sources = append(sources, source.object())
		}
		spec["sources"] = sources
	case len(a.Sources) > 0:
		sources := make([]any, 0, len(a.Sources))
		for _, repoURL := range a.Sources {
			sources = append(sources, map[string]any{"repoURL": repoURL, "targetRevision": revision})
		}
		spec["sources"] = sources
	default:
		spec["source"] = map[string]any{"repoURL": a.RepoURL, "path": "apps/" + a.Name, "targetRevision": revision}
	}
	if a.Automated {
		spec["syncPolicy"] = map[string]any{"automated": map[string]any{"prune": true, "selfHeal": true}}
	}

	multi := len(a.Sources) > 0 || len(a.SourceSpecs) > 0
	sync := map[string]any{"status": a.Sync}
	if multi {
		sync["revisions"] = a.Revisions
	} else {
		sync["revision"] = a.Revision
	}
	status := map[string]any{
		"sync":   sync,
		"health": map[string]any{"status": a.Health, "message": a.HealthMessage},
	}
	if !a.ReconciledAt.IsZero() {
		status["reconciledAt"] = a.ReconciledAt.UTC().Format(time.RFC3339)
	}
	if a.Operation != nil {
		results := make([]any, 0, len(a.Operation.Resources))
		for _, r := range a.Operation.Resources {
			results = append(results, map[string]any{
				"group": r.Group, "kind": r.Kind, "namespace": r.Namespace, "name": r.Name,
				"status": r.Status, "message": r.Message, "hookPhase": r.HookPhase,
			})
		}
		result := map[string]any{"resources": results}
		requested := map[string]any{"revision": a.Operation.Revision}
		if multi {
			result["revisions"] = a.Operation.Revisions
			requested = map[string]any{"revisions": a.Operation.Revisions}
		} else {
			result["revision"] = a.Operation.Revision
		}
		started := "2026-01-01T00:00:00Z"
		if !a.Operation.StartedAt.IsZero() {
			started = a.Operation.StartedAt.UTC().Format(time.RFC3339)
		}
		state := map[string]any{
			"phase":     a.Operation.Phase,
			"message":   a.Operation.Message,
			"startedAt": started,
			"operation": map[string]any{"sync": requested},
		}
		if !a.Operation.WithoutResult {
			state["syncResult"] = result
		}
		if !a.Operation.FinishedAt.IsZero() {
			state["finishedAt"] = a.Operation.FinishedAt.UTC().Format(time.RFC3339)
		}
		status["operationState"] = state
	}
	if len(a.Conditions) > 0 {
		conditions := make([]any, 0, len(a.Conditions))
		for _, c := range a.Conditions {
			conditions = append(conditions, map[string]any{"type": c.Type, "message": c.Message})
		}
		status["conditions"] = conditions
	}
	if len(a.Resources) > 0 {
		resources := make([]any, 0, len(a.Resources))
		for _, r := range a.Resources {
			resource := map[string]any{
				"group": r.Group, "version": "v1", "kind": r.Kind, "namespace": r.Namespace, "name": r.Name, "status": r.Status,
			}
			if r.Health != "" {
				resource["health"] = map[string]any{"status": r.Health, "message": r.HealthMessage}
			}
			resources = append(resources, resource)
		}
		status["resources"] = resources
	}
	return map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata": map[string]any{
			"name":            a.Name,
			"namespace":       a.Namespace,
			"resourceVersion": strconv.Itoa(resourceVersion),
		},
		"spec":   spec,
		"status": status,
	}
}
