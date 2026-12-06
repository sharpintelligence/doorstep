package argocd

import (
	"context"
	"slices"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type Source struct {
	RepoURL        string
	Repository     string
	Path           string
	TargetRevision string
	Chart          string
	Ref            string
	ValueFiles     []string
	Revision       string
}

func (w *Watcher) Sources(ctx context.Context, t core.Target) ([]Source, error) {
	app, ok := w.apps[t]
	if !ok {
		return nil, unknownTarget(t)
	}
	var obj application
	if err := w.client.Get(ctx, applicationPath(app), nil, &obj); err != nil {
		_, err = apiFailure(app, err)
		return nil, err
	}
	return obj.sources(), nil
}

func (a application) sources() []Source {
	specs := a.Spec.Sources
	revisions := a.Status.Sync.Revisions
	if !a.multiSource() {
		if a.Spec.Source == nil {
			return nil
		}
		specs = []appSource{*a.Spec.Source}
		revisions = []string{a.Status.Sync.Revision}
	}
	out := make([]Source, 0, len(specs))
	for i, s := range specs {
		source := Source{
			RepoURL:        s.RepoURL,
			Repository:     normaliseRepo(s.RepoURL),
			Path:           s.Path,
			TargetRevision: s.TargetRevision,
			Chart:          s.Chart,
			Ref:            s.Ref,
		}
		if s.Helm != nil {
			source.ValueFiles = slices.Clone(s.Helm.ValueFiles)
		}
		if i < len(revisions) {
			source.Revision = revisions[i]
		}
		out = append(out, source)
	}
	return out
}
