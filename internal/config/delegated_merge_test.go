package config

import (
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/pathglob"
)

const promotedAppYAML = `
apps:
  - name: ntfy
    source: {repo: example-user/homelab, required_checks: [lint]}
    promote: {paths: [kubernetes/apps/ntfy]}
`

func TestDelegatedMergeIsOffByDefault(t *testing.T) {
	t.Parallel()

	for _, content := range []string{promotedAppYAML, "delegated_merge:\n" + promotedAppYAML} {
		file, err := Parse(strings.NewReader(content))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if catalog := file.Catalog(); catalog.DelegatedMerge != nil || catalog.Validate() != nil {
			t.Errorf("delegated merge = %+v, validation = %v, want off", catalog.DelegatedMerge, catalog.Validate())
		}
	}
}

func TestDelegatedMergeValidation(t *testing.T) {
	t.Parallel()

	const imageApp = `
apps:
  - name: blog
    source: {repo: example-user/blog}
    image: {repository: ghcr.io/example-user/blog}
    gitops: {repo: example-user/homelab, path: apps/blog}
`
	tests := []struct {
		name     string
		settings string
		apps     string
		wantErr  string
	}{
		{name: "valid", settings: `{approvers: ["token:reviewer"], authors: ["id:29139614"]}`},
		{name: "empty", settings: `{}`, wantErr: "delegated_merge: approvers: must not be empty"},
		{name: "no approvers", settings: `{approvers: [], authors: ["id:1"]}`, wantErr: "delegated_merge: approvers: must not be empty"},
		{name: "no authors", settings: `{approvers: ["token:reviewer"]}`, wantErr: "delegated_merge: authors: must not be empty"},
		{name: "user approver", settings: `{approvers: ["user:github:1"], authors: ["id:1"]}`, wantErr: "only API tokens can approve"},
		{name: "nameless approver", settings: `{approvers: ["token:"], authors: ["id:1"]}`, wantErr: "delegated_merge: approvers[0]"},
		{name: "duplicate approver", settings: `{approvers: ["token:a", "token:a"], authors: ["id:1"]}`, wantErr: `delegated_merge: approvers[1]: duplicate entry "token:a"`},
		{name: "author by login", settings: `{approvers: ["token:a"], authors: ["renovate[bot]"]}`, wantErr: "numeric GitHub user ID"},
		{name: "author id 0", settings: `{approvers: ["token:a"], authors: ["id:0"]}`, wantErr: "must not be 0"},
		{name: "negative author id", settings: `{approvers: ["token:a"], authors: ["id:-1"]}`, wantErr: "numeric GitHub user ID"},
		{name: "bad path", settings: `{approvers: ["token:a"], authors: ["id:1"], never_merge_paths: [/etc]}`, wantErr: "delegated_merge: never_merge_paths[0]"},
		{name: "no promoted app", settings: `{approvers: ["token:a"], authors: ["id:1"]}`, apps: imageApp, wantErr: "needs at least one promoted app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			apps := tt.apps
			if apps == "" {
				apps = promotedAppYAML
			}
			file, err := Parse(strings.NewReader("delegated_merge: " + tt.settings + apps))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			err = file.Catalog().Validate()
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("Validate: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Errorf("Validate = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestBuiltinNeverMergePaths(t *testing.T) {
	t.Parallel()

	for path, want := range map[string]bool{
		".github/workflows/ci.yaml":               true,
		"kubernetes/apps/doorstep/config.yaml":    true,
		"kubernetes/apps/doorstep.yaml":           true,
		"clusters/home/my-Doorstep-x/values.yaml": true,
		"doorstep.yaml":                           true,
		"kubernetes/apps/ntfy/app.yaml":           false,
	} {
		if got := pathglob.MatchAny(BuiltinNeverMergePaths, path); got != want {
			t.Errorf("%s matches = %t, want %t", path, got, want)
		}
	}
	for _, tt := range []struct {
		setting *bool
		want    bool
	}{{nil, true}, {new(true), true}, {new(false), false}} {
		everywhere := (&DelegatedMerge{DefaultNeverMergePaths: tt.setting}).DefaultNeverMergePathsEnabled()
		entry := DelegatedRepository{DefaultNeverMergePaths: tt.setting}.DefaultNeverMergePathsEnabled()
		if everywhere != tt.want || entry != tt.want {
			t.Errorf("defaults enabled = %t and %t, want %t", everywhere, entry, tt.want)
		}
	}
}

func TestDelegatedRepositoryDefaults(t *testing.T) {
	t.Parallel()

	file, err := Parse(strings.NewReader(`
delegated_merge:
  approvers: ["token:reviewer"]
  authors: ["id:1"]
  repositories:
    - {repo: acme/shop, paths: [go.mod], required_checks: [test]}
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	catalog := file.Catalog()
	if err := catalog.Validate(); err != nil {
		t.Fatalf("Validate without any app: %v", err)
	}
	entry := catalog.DelegatedMerge.Repositories[0]
	if entry.Branch != "main" || !entry.DefaultNeverMergePathsEnabled() || !entry.PathCovered("go.mod") || entry.PathCovered("main.go") {
		t.Errorf("entry = %+v, want branch main, protected, covering only go.mod", entry)
	}
}

func TestDelegatedRepositoryValidation(t *testing.T) {
	t.Parallel()

	const apps = `
notifications:
  - {name: ops, type: slack, webhook_url_env: SLACK_URL}
apps:
  - name: ntfy
    source: {repo: example-user/homelab, required_checks: [lint]}
    promote: {paths: [kubernetes/apps/ntfy]}
`
	tests := []struct {
		name    string
		entry   string
		wantErr string
	}{
		{name: "full", entry: `{repo: acme/shop, branch: trunk, paths: ["**"], required_checks: [test], authors: ["id:1"], never_merge_paths: [infra], default_never_merge_paths: false, notify: [ops]}`},
		{name: "a deploy branch elsewhere", entry: `{repo: acme/shop, branch: deploy/shop, paths: [a], required_checks: [test]}`},
		{name: "no repository", entry: `{paths: [a], required_checks: [test]}`, wantErr: "delegated_merge.repositories[0]: repo: is required"},
		{name: "bad branch", entry: `{repo: acme/shop, branch: "a b", paths: [a], required_checks: [test]}`, wantErr: "branch:"},
		{name: "deploy branch", entry: `{repo: Example-User/homelab, branch: deploy/ntfy, paths: [a], required_checks: [test]}`, wantErr: "a branch doorstep writes itself"},
		{name: "pin branch", entry: `{repo: example-user/homelab, branch: doorstep/pin, paths: [a], required_checks: [test]}`, wantErr: "a branch doorstep writes itself"},
		{name: "no paths", entry: `{repo: acme/shop, required_checks: [test]}`, wantErr: "(acme/shop): paths: must name the files"},
		{name: "bad path", entry: `{repo: acme/shop, paths: [/a], required_checks: [test]}`, wantErr: "paths[0]"},
		{name: "no checks", entry: `{repo: acme/shop, paths: [a]}`, wantErr: "required_checks: must name at least one check"},
		{name: "empty check", entry: `{repo: acme/shop, paths: [a], required_checks: [""]}`, wantErr: "required_checks[0]: must not be empty"},
		{name: "empty authors", entry: `{repo: acme/shop, paths: [a], required_checks: [test], authors: []}`, wantErr: "leave it out to use delegated_merge.authors"},
		{name: "author by login", entry: `{repo: acme/shop, paths: [a], required_checks: [test], authors: [bot]}`, wantErr: "authors[0]"},
		{name: "bad never-merge path", entry: `{repo: acme/shop, paths: [a], required_checks: [test], never_merge_paths: [/a]}`, wantErr: "never_merge_paths[0]"},
		{name: "unknown target", entry: `{repo: acme/shop, paths: [a], required_checks: [test], notify: [pager]}`, wantErr: `notify[0]: unknown notification "pager"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			file, err := Parse(strings.NewReader("delegated_merge: {approvers: [\"token:a\"], authors: [\"id:1\"], repositories: [" + tt.entry + "]}" + apps))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			err = file.Catalog().Validate()
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("Validate = %v, want %q", err, tt.wantErr)
			}
		})
	}
}
