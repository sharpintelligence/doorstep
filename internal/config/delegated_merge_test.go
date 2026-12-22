package config

import (
	"slices"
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
		{name: "configured viewer approver", settings: `{approvers: ["token:reviewer"], authors: ["id:1"]}`, apps: "\napi_tokens: [{name: reviewer, role: viewer, sha256_file: /run/reviewer}]" + promotedAppYAML},
		{name: "configured admin approver", settings: `{approvers: ["token:other", "token:reviewer"], authors: ["id:1"]}`, apps: "\napi_tokens: [{name: reviewer, role: admin, sha256_file: /run/reviewer}]" + promotedAppYAML, wantErr: `delegated_merge: approvers[1]: api_tokens gives reviewer the role "admin"`},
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

func TestNeverMergePatterns(t *testing.T) {
	t.Parallel()

	settings := &DelegatedMerge{NeverMergePaths: []string{"infra/**"}}
	patterns := settings.NeverMergePatterns()
	for path, want := range map[string]bool{
		".github/workflows/ci.yaml":               true,
		"kubernetes/apps/doorstep/config.yaml":    true,
		"kubernetes/apps/doorstep.yaml":           true,
		"clusters/home/my-Doorstep-x/values.yaml": true,
		"doorstep.yaml":                           true,
		"infra/network.yaml":                      true,
		"kubernetes/apps/ntfy/app.yaml":           false,
	} {
		if got := pathglob.MatchAny(patterns, path); got != want {
			t.Errorf("%s matches = %t, want %t", path, got, want)
		}
	}
	settings.DefaultNeverMergePaths = new(false)
	if got := settings.NeverMergePatterns(); !slices.Equal(got, []string{"infra/**"}) {
		t.Errorf("patterns without the defaults = %v", got)
	}
}
