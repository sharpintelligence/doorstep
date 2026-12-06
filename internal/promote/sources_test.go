package promote

import (
	"errors"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/argocd"
)

func TestCheckSources(t *testing.T) {
	t.Parallel()

	gitops := func(path, revision string) argocd.Source {
		return argocd.Source{RepoURL: "git@github.com:example-user/homelab.git", Repository: homelab, Path: path, TargetRevision: revision}
	}
	tests := []struct {
		name    string
		sources []argocd.Source
		want    []string
	}{
		{name: "single source", sources: []argocd.Source{gitops("kubernetes/apps/ntfy", "deploy/ntfy")}},
		{
			name: "app and baseline with values from a ref",
			sources: []argocd.Source{
				func() argocd.Source {
					s := gitops("kubernetes/apps/ntfy/chart", "deploy/ntfy")
					s.ValueFiles = []string{"$values/kubernetes/apps/ntfy/values.yaml", "values-prod.yaml"}
					return s
				}(),
				gitops("kubernetes/app-baseline", "deploy/ntfy"),
				{RepoURL: "https://github.com/example-user/homelab", Repository: homelab, TargetRevision: "deploy/ntfy", Ref: "values"},
			},
		},
		{name: "no sources", want: []string{"no sources"}},
		{name: "tracks main", sources: []argocd.Source{gitops("kubernetes/apps/ntfy", "main")}, want: []string{`tracks "main" instead of deploy/ntfy`}},
		{name: "path not covered", sources: []argocd.Source{gitops("kubernetes/apps/grafana", "deploy/ntfy")}, want: []string{"reads kubernetes/apps/grafana"}},
		{name: "whole repository", sources: []argocd.Source{gitops("", "deploy/ntfy")}, want: []string{"reads the whole repository"}},
		{name: "helm repository chart", sources: []argocd.Source{gitops("kubernetes/apps/ntfy", "deploy/ntfy"), {RepoURL: "https://charts.example.com", Chart: "ntfy", TargetRevision: "1.0.0"}}, want: []string{"is not the GitOps repository"}},
		{name: "other git repository", sources: []argocd.Source{{RepoURL: "https://github.com/acme/charts", Repository: "acme/charts", Path: "ntfy", TargetRevision: "deploy/ntfy"}}, want: []string{"is not the GitOps repository"}},
		{
			name: "values outside the paths",
			sources: []argocd.Source{func() argocd.Source {
				s := gitops("kubernetes/apps/ntfy", "deploy/ntfy")
				s.ValueFiles = []string{"../shared/values.yaml", "$missing/x.yaml", "https://example.com/values.yaml", "/charts/shared/values.yaml"}
				return s
			}()},
			want: []string{"values file ../shared/values.yaml", "values file $missing/x.yaml", "values file https://example.com/values.yaml", "values file /charts/shared/values.yaml"},
		},
		{
			name: "absolute values file from the repository root",
			sources: []argocd.Source{func() argocd.Source {
				s := gitops("kubernetes/apps/ntfy/chart", "deploy/ntfy")
				s.ValueFiles = []string{"/kubernetes/app-baseline/values.yaml"}
				return s
			}()},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := CheckSources(ntfyApp(), tt.sources)
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatalf("CheckSources() = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, ErrUnpromotable) {
				t.Fatalf("CheckSources() = %v, want ErrUnpromotable", err)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("CheckSources() = %v, want it to contain %q", err, want)
				}
			}
		})
	}
}
