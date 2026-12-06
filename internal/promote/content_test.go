package promote

import (
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

type fakeTrees struct {
	trees map[string][]github.TreeEntry
}

func (f fakeTrees) ReadCommit(_ context.Context, _ gitops.DeployBranch, sha string) (github.GitCommit, error) {
	return github.GitCommit{SHA: sha, Tree: "root"}, nil
}

func (f fakeTrees) ReadTree(_ context.Context, _ gitops.DeployBranch, sha string) ([]github.TreeEntry, error) {
	return f.trees[sha], nil
}

func blobEntry(name string, c byte) github.TreeEntry {
	return github.TreeEntry{Path: name, Type: github.TreeTypeBlob, SHA: strings.Repeat(string(c), 40)}
}

func treeEntry(name, sha string) github.TreeEntry {
	return github.TreeEntry{Path: name, Type: github.TreeTypeTree, SHA: sha}
}

func TestContentReadsTheAppPathsWithoutIgnoredFiles(t *testing.T) {
	t.Parallel()

	trees := fakeTrees{trees: map[string][]github.TreeEntry{
		"root":     {treeEntry("kubernetes", "k8s"), blobEntry("README.md", '0')},
		"k8s":      {treeEntry("apps", "apps"), treeEntry("app-baseline", "baseline")},
		"apps":     {treeEntry("ntfy", "ntfy"), treeEntry("grafana", "grafana")},
		"ntfy":     {blobEntry("app.yaml", '1'), blobEntry("README.md", '2'), treeEntry("templates", "tpl")},
		"tpl":      {blobEntry("deploy.yaml", '3')},
		"baseline": {blobEntry("netpol.yaml", '4'), blobEntry("limits.yaml", '5')},
		"grafana":  {blobEntry("values.yaml", '6')},
	}}
	svc, err := New(Options{
		Apps: []App{{
			Target:      ntfy,
			Branch:      gitops.DeployBranch{App: "ntfy", Repository: homelab, Main: "main"},
			Paths:       []string{"kubernetes/apps/ntfy", "kubernetes/app-baseline/netpol.yaml", "kubernetes/missing"},
			IgnorePaths: []string{"**/*.md"},
		}},
		Branches:     &fakeBranches{},
		Trees:        trees,
		Applications: fakeApplications{},
		Git:          fakeGit{},
		Compare:      (&fakeCompare{}).compare,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got, err := svc.Content(t.Context(), ntfy, shaA)
	if err != nil {
		t.Fatalf("Content: %v", err)
	}
	want := core.Content{
		"kubernetes/apps/ntfy/app.yaml":              strings.Repeat("1", 40),
		"kubernetes/apps/ntfy/templates/deploy.yaml": strings.Repeat("3", 40),
		"kubernetes/app-baseline/netpol.yaml":        strings.Repeat("4", 40),
	}
	if !maps.Equal(got, want) {
		t.Errorf("Content() = %v, want %v", got, want)
	}
	if !svc.Promoted(ntfy) || svc.Promoted(core.AppTarget("grafana")) {
		t.Error("Promoted() does not match the configured apps")
	}
}
