package delegatedmerge_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/delegatedmerge"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

const (
	workflowFile = ".github/workflows/ci.yaml"

	settingsConfig = `
delegated_merge:
  approvers: ["token:reviewer"]
  authors: ["id:29139614"]
  never_merge_paths: [infra/**]
  repositories:
`
	promotedNtfy = `
apps:
  - name: ntfy
    source: {repo: example-user/homelab, required_checks: [lint]}
    promote: {paths: [kubernetes/apps/ntfy]}
    migrations: {}
`
	blogApp = `
apps:
  - name: blog
    source: {repo: example-user/homelab}
    image: {repository: ghcr.io/example-user/blog}
    gitops: {repo: example-user/deployments, path: apps/blog}
    pin: {kustomize: {image: ghcr.io/example-user/blog}}
`
	pinnedBlog = `
apps:
  - name: blog
    source: {repo: example-user/blog}
    image: {repository: ghcr.io/example-user/blog}
    gitops: {repo: Example-User/homelab, path: apps/blog}
    pin: {kustomize: {image: ghcr.io/example-user/blog}}
`
	goModules = `    - {repo: Example-User/homelab, paths: [go.mod, go.sum], required_checks: [lint]}
`
)

func repositoryFixture(t *testing.T, entries, apps string, files ...string) *fixture {
	t.Helper()
	f := newFixture(t)
	f.config = settingsConfig + entries + apps
	change := map[string]string{}
	for _, file := range files {
		change[file] = "version: 2\n"
	}
	f.repropose(change)
	return f
}

var dependabot = githubtest.Account{ID: 49699333, Login: "dependabot[bot]"}

func (f *fixture) openedBy(author githubtest.Account) {
	f.repo.SetPullAuthor(1, author)
	f.repo.IdentifyCommit(f.head, githubtest.CommitIdentity{Author: author, Committer: webFlow, Verified: true})
	f.repo.ForgetBranchActivity(branch)
	f.repo.RecordBranchCreation(branch, f.head, author)
}

func TestMergeIntoListedRepositories(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		entries string
		apps    string
		files   []string
		setUp   func(f *fixture)
		title   string
		audited []string
	}{
		{name: "repository doorstep does not deploy", entries: goModules, files: []string{"go.mod", "go.sum"}, title: "Update homelab (#1)"},
		{name: "source repository of an image app", entries: goModules, apps: blogApp, files: []string{"go.mod"}, title: "Update homelab (#1)"},
		{name: "files outside every promoted app", entries: "    - {repo: example-user/homelab, paths: [mise.toml], required_checks: [lint]}\n", apps: promotedNtfy, files: []string{"mise.toml"}, title: "Update homelab (#1)"},
		{name: "file next to an image app's pin", entries: "    - {repo: example-user/homelab, paths: [apps/**], required_checks: [lint]}\n", apps: pinnedBlog, files: []string{"apps/blog/deployment.yaml"}, title: "Update homelab (#1)"},
		{name: "pin file on another branch", entries: "    - {repo: example-user/homelab, paths: [apps/**], required_checks: [lint]}\n", apps: strings.Replace(pinnedBlog, "homelab,", "homelab, branch: next,", 1), files: []string{"apps/blog/kustomization.yaml"}, title: "Update homelab (#1)"},
		{name: "files of an app and of an entry", entries: goModules, apps: promotedNtfy, files: []string{ntfyFile, "go.mod"}, title: "Update ntfy, homelab (#1)", audited: []string{"ntfy"}},
		{name: "files of an app only", entries: goModules, apps: promotedNtfy, files: []string{ntfyFile}, title: "Update ntfy (#1)", audited: []string{"ntfy"}},
		{
			name: "author of this repository", entries: "    - {repo: example-user/homelab, paths: [go.mod], required_checks: [lint], authors: [\"id:49699333\"]}\n", files: []string{"go.mod"},
			setUp: func(f *fixture) { f.openedBy(dependabot) }, title: "Update homelab (#1)",
		},
		{
			name: "lifted built-in paths", entries: "    - {repo: example-user/homelab, paths: [.github/workflows/**, cmd/doorstep/**], required_checks: [lint], default_never_merge_paths: false}\n",
			files: []string{workflowFile, "cmd/doorstep/main.go"}, title: "Update homelab (#1)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := repositoryFixture(t, tt.entries, tt.apps, tt.files...)
			if tt.setUp != nil {
				tt.setUp(f)
			}
			if _, err := f.service().Merge(t.Context(), f.request()); err != nil {
				t.Fatalf("Merge: %v", err)
			}
			if title, _, _ := strings.Cut(f.repo.Commits("main")[0].Message, "\n"); title != tt.title {
				t.Errorf("title = %q, want %q", title, tt.title)
			}
			requests := f.details(core.AuditMergeRequest)
			if len(requests) != 1 || requests[0].Outcome != "accepted" || !slices.Equal(requests[0].Apps, tt.audited) {
				t.Errorf("audited requests = %+v, want one accepted for apps %v", requests, tt.audited)
			}
		})
	}
}

func TestMergeRefusesOutsideWhatARepositoryLists(t *testing.T) {
	t.Parallel()

	const (
		everything    = "    - {repo: example-user/homelab, paths: [\"**\"], required_checks: [lint]}\n"
		lifted        = "    - {repo: example-user/homelab, paths: [\"**\"], required_checks: [lint], default_never_merge_paths: false, never_merge_paths: [secrets]}\n"
		tested        = "    - {repo: example-user/homelab, paths: [go.mod], required_checks: [lint, test]}\n"
		byDependabot  = "    - {repo: example-user/homelab, paths: [go.mod], required_checks: [lint], authors: [\"id:49699333\"]}\n"
		otherBranch   = "    - {repo: example-user/homelab, branch: next, paths: [go.mod], required_checks: [lint]}\n"
		otherRepo     = "    - {repo: acme/shop, paths: [go.mod], required_checks: [lint]}\n"
		promotedInfra = `
apps:
  - name: self
    source: {repo: example-user/homelab, required_checks: [lint]}
    promote: {paths: [kubernetes/doorstep]}
`
	)
	tests := []struct {
		name    string
		entries string
		apps    string
		files   []string
		setUp   func(f *fixture)
		want    delegatedmerge.Code
	}{
		{name: "file no entry covers", entries: goModules, files: []string{"go.mod", "main.go"}, want: delegatedmerge.CodePathNotPromoted},
		{name: "file neither an app nor an entry covers", entries: goModules, apps: promotedNtfy, files: []string{ntfyFile, "mise.toml"}, want: delegatedmerge.CodePathNotPromoted},
		{name: "workflow without the opt-in", entries: everything, files: []string{workflowFile}, want: delegatedmerge.CodePathProtected},
		{name: "path naming doorstep without the opt-in", entries: everything, files: []string{"kubernetes/doorstep/config.yaml"}, want: delegatedmerge.CodePathProtected},
		{name: "listed path of the entry", entries: lifted, files: []string{"secrets/key.yaml"}, want: delegatedmerge.CodePathProtected},
		{name: "path listed for every repository", entries: lifted, files: []string{"infra/network.yaml"}, want: delegatedmerge.CodePathProtected},
		{name: "opt-in where a promoted app also covers the file", entries: lifted, apps: promotedInfra, files: []string{"kubernetes/doorstep/config.yaml"}, want: delegatedmerge.CodePathProtected},
		{name: "opt-in of one of two entries that cover the file", entries: everything + lifted, files: []string{workflowFile}, want: delegatedmerge.CodePathProtected},
		{name: "check of the entry missing", entries: tested, apps: promotedNtfy, files: []string{ntfyFile, "go.mod"}, want: delegatedmerge.CodeChecksPending},
		{name: "author replaced for the repository", entries: byDependabot, files: []string{"go.mod"}, want: delegatedmerge.CodeAuthorNotAllowed},
		{name: "author of the app for the entry's file", entries: byDependabot, apps: promotedNtfy, files: []string{ntfyFile, "go.mod"}, want: delegatedmerge.CodeAuthorNotAllowed},
		{
			name: "author of the entry for the app's file", entries: byDependabot, apps: promotedNtfy, files: []string{ntfyFile, "go.mod"},
			setUp: func(f *fixture) { f.openedBy(dependabot) }, want: delegatedmerge.CodeAuthorNotAllowed,
		},
		{name: "other branch", entries: otherBranch, files: []string{"go.mod"}, want: delegatedmerge.CodeWrongBase},
		{name: "other repository", entries: otherRepo, files: []string{"go.mod"}, want: delegatedmerge.CodeNotFound},
		{name: "image app without an entry", entries: otherRepo, apps: blogApp, files: []string{"go.mod"}, want: delegatedmerge.CodeNotFound},
		{
			name: "push by someone else", entries: goModules, files: []string{"go.mod"},
			setUp: func(f *fixture) { f.push(map[string]string{"go.mod": "version: 3\n"}, byBot, intruder) }, want: delegatedmerge.CodePushedByOther,
		},
		{name: "pin file of an image app", entries: lifted, apps: pinnedBlog, files: []string{"apps/blog/kustomization.yaml"}, want: delegatedmerge.CodePathProtected},
		{name: "app not installed", entries: goModules, files: []string{"go.mod"}, setUp: func(f *fixture) { f.server.Uninstall(1) }, want: delegatedmerge.CodeNotInstalled},
		{name: "installation suspended", entries: goModules, files: []string{"go.mod"}, setUp: func(f *fixture) { f.server.Suspend(1) }, want: delegatedmerge.CodeNotInstalled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := repositoryFixture(t, tt.entries, tt.apps, tt.files...)
			if tt.setUp != nil {
				tt.setUp(f)
			}
			_, err := f.service().Merge(t.Context(), f.request())
			f.assertRefused(err, tt.want)
		})
	}
}

func TestMergeFlagsAMigrationOnlyWhereItIsRead(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		apps  string
		files []string
		want  delegatedmerge.Code
	}{
		{name: "nothing deploys the repository", files: []string{"go.mod"}, want: delegatedmerge.CodeMigrationNotTracked},
		{name: "image app without migrations", apps: blogApp, files: []string{"go.mod"}, want: delegatedmerge.CodeMigrationNotTracked},
		{name: "image app that ignores the trailer", apps: blogApp + "    migrations: {trailer: false, labels: [db]}\n", files: []string{"go.mod"}, want: delegatedmerge.CodeMigrationNotTracked},
		{name: "image app with migrations", apps: blogApp + "    migrations: {}\n", files: []string{"go.mod"}},
		{name: "image app of another branch", apps: strings.Replace(blogApp, "homelab}", "homelab, branch: next}", 1) + "    migrations: {}\n", files: []string{"go.mod"}, want: delegatedmerge.CodeMigrationNotTracked},
		{name: "promoted app that is not changed", apps: promotedNtfy, files: []string{"go.mod"}, want: delegatedmerge.CodeMigrationNotTracked},
		{name: "promoted app changed as well", apps: promotedNtfy, files: []string{"go.mod", ntfyFile}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := repositoryFixture(t, goModules, tt.apps, tt.files...)
			req := f.request()
			req.Migration = true
			result, err := f.service().Merge(t.Context(), req)
			if tt.want != "" {
				f.assertRefused(err, tt.want)
				return
			}
			if err != nil || !result.Migration || !intake.HasMigrationTrailer(f.repo.Commits("main")[0].Message) {
				t.Errorf("result = %+v, %v, want a merge with the migration trailer", result, err)
			}
		})
	}
}

func TestMergeAsksForWorkflowsOnlyWhenNeededAndGranted(t *testing.T) {
	t.Parallel()

	const entry = "    - {repo: example-user/homelab, paths: [go.mod, .github/workflows/**], required_checks: [lint], default_never_merge_paths: false}\n"
	for _, tt := range []struct {
		name    string
		file    string
		granted bool
		want    bool
	}{
		{"workflow with the permission", workflowFile, true, true},
		{"workflow without the permission", workflowFile, false, false},
		{"other file with the permission", "go.mod", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := repositoryFixture(t, entry, "", tt.file)
			if tt.granted {
				permissions := githubtest.DefaultPermissions()
				permissions["workflows"] = "write"
				f.server.SetPermissions(1, permissions)
			}
			if _, err := f.service().Merge(t.Context(), f.request()); err != nil {
				t.Fatalf("Merge: %v", err)
			}
			asked := slices.ContainsFunc(f.server.Mints(), func(mint githubtest.Mint) bool { return mint.Permissions["workflows"] != "" })
			if asked != tt.want {
				t.Errorf("mints = %+v, want workflows asked for = %t", f.server.Mints(), tt.want)
			}
		})
	}
}

func TestMergeIntoAListedRepositoryIsSettledAndAlerted(t *testing.T) {
	t.Parallel()

	f := repositoryFixture(t, strings.ToLower(goModules), "", "go.mod")
	f.repo.CreateBranch("release", "main")
	f.onRequest(http.MethodPut, mergePath, 1, func() {
		f.repo.SetPullBase(1, "release")
		f.repo.FailPullReads(true)
	})
	service := f.service()
	if _, err := service.Merge(t.Context(), f.request()); err == nil {
		t.Fatal("Merge succeeded although GitHub could not be read")
	}
	f.repo.FailPullReads(false)
	service.SettlePending(t.Context())
	results := f.details(core.AuditMergeResult)
	if len(results) == 0 || results[len(results)-1].Outcome != "merged_into_wrong_base" {
		t.Errorf("audited results = %+v, want the last to be merged_into_wrong_base", results)
	}
	if len(f.alerts.merges) != 1 || f.alerts.merges[0].ActualBranch != "release" {
		t.Errorf("alerts = %+v, want one for release", f.alerts.merges)
	}
}
