package delegatedmerge_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/delegatedmerge"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest/apptest"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

const (
	owner       = "example-user"
	repoName    = "homelab"
	ntfyFile    = "kubernetes/apps/ntfy/app.yaml"
	grafanaFile = "kubernetes/apps/grafana/Chart.yaml"
	branch      = "renovate/ntfy"
	mergePath   = "/repos/example-user/homelab/pulls/1/merge"
	pullPath    = "/repos/example-user/homelab/pulls/1"

	delegatedConfig = `
delegated_merge:
  approvers: ["token:reviewer"]
  authors: ["id:29139614"]
  never_merge_paths: [kubernetes/apps/ntfy/secrets/**]
apps:
  - name: ntfy
    source:
      repo: example-user/homelab
      required_checks: [lint]
    promote:
      paths: [kubernetes/apps/ntfy, kubernetes/doorstep, .github/ntfy]
    migrations: {}
  - name: grafana
    source:
      repo: example-user/homelab
      required_checks: [lint, render]
    promote:
      paths: [kubernetes/apps/grafana]
  - name: untested
    source:
      repo: example-user/homelab
    promote:
      paths: [kubernetes/apps/untested]
`
)

var (
	bot      = githubtest.Account{ID: 29139614, Login: "renovate[bot]"}
	intruder = githubtest.Account{ID: 666, Login: "mallory"}
	webFlow  = githubtest.Account{ID: 19864447, Login: "web-flow"}
	byBot    = githubtest.CommitIdentity{Author: bot, Committer: webFlow, Verified: true}
	reviewer = core.Actor{Kind: core.ActorToken, ID: "reviewer", Name: "reviewer"}
	green    = githubtest.CheckRun{ID: 1, Name: "lint", Status: "completed", Conclusion: "success"}
	lintOnly = []githubtest.CheckRun{green}

	acceptedAt = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
)

type recordedAudit struct {
	mu      sync.Mutex
	entries []core.AuditEntry
	fail    bool
}

func (a *recordedAudit) RecordAudit(_ context.Context, entry core.AuditEntry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail {
		return errors.New("database is down")
	}
	if err := entry.Validate(); err != nil {
		return err
	}
	a.entries = append(a.entries, entry)
	return nil
}

func (a *recordedAudit) RecordAuditOnce(ctx context.Context, entry core.AuditEntry, match json.RawMessage) (bool, error) {
	var want map[string]any
	if err := json.Unmarshal(match, &want); err != nil {
		return false, err
	}
	a.mu.Lock()
	for _, existing := range a.entries {
		var have map[string]any
		if json.Unmarshal(existing.Detail, &have) == nil && existing.Action == entry.Action && contains(have, want) {
			a.mu.Unlock()
			return false, nil
		}
	}
	a.mu.Unlock()
	err := a.RecordAudit(ctx, entry)
	return err == nil, err
}

func contains(have, want map[string]any) bool {
	for key, value := range want {
		if have[key] != value {
			return false
		}
	}
	return true
}

func (a *recordedAudit) PendingMerges(_ context.Context, f core.PendingMergeFilter) ([]core.AuditEntry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	settled := map[string]bool{}
	var pending []core.AuditEntry
	for _, entry := range slices.Backward(a.entries) {
		var d detail
		if err := json.Unmarshal(entry.Detail, &d); err != nil {
			return nil, err
		}
		switch {
		case entry.Action == core.AuditMergeResult && slices.Contains(f.FinalOutcomes, d.Outcome):
			settled[d.Attempt] = true
		case entry.Action == core.AuditMergeRequest && d.Outcome == "accepted" && !settled[d.Attempt]:
			entry.OccurredAt = acceptedAt
			pending = append(pending, entry)
		}
	}
	return pending, nil
}

func (a *recordedAudit) setFail(fail bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fail = fail
}

type detail struct {
	Attempt        string   `json:"attempt"`
	Repository     string   `json:"repository"`
	PullRequest    int      `json:"pull_request"`
	HeadSHA        string   `json:"head_sha"`
	Outcome        string   `json:"outcome"`
	Code           string   `json:"code"`
	Reason         string   `json:"reason"`
	PolicyVersion  string   `json:"policy_version"`
	EvidenceURL    string   `json:"evidence_url"`
	Apps           []string `json:"apps"`
	BaseSHA        string   `json:"base_sha"`
	MergedOntoSHA  string   `json:"merged_onto_sha"`
	MergedInto     string   `json:"merged_into"`
	MergeCommitSHA string   `json:"merge_commit_sha"`
}

type recordedAlerts struct {
	mu     sync.Mutex
	merges []core.MisplacedMerge
	before func()
}

func (a *recordedAlerts) MergeMisplaced(_ context.Context, merge core.MisplacedMerge, _ core.Actor) {
	if a.before != nil {
		a.before()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.merges = append(a.merges, merge)
}

type tokenRoles struct {
	role core.Role
	err  error
}

func (t *tokenRoles) APITokenRole(context.Context, string) (core.Role, error) {
	return t.role, t.err
}

type fixture struct {
	t      *testing.T
	server *githubtest.Server
	repo   *githubtest.Repo
	audit  *recordedAudit
	tokens *tokenRoles
	alerts *recordedAlerts
	age    time.Duration
	config string
	base   string
	head   string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, server: githubtest.NewServer(t), audit: &recordedAudit{}, tokens: &tokenRoles{role: core.RoleViewer}, alerts: &recordedAlerts{}, config: delegatedConfig}
	f.repo = f.server.AddRepo(owner, repoName, 1)
	f.base = f.repo.Commit("main", "seed", map[string]string{
		ntfyFile:                                 "image: ntfy:1\n",
		grafanaFile:                              "version: 1\n",
		"kubernetes/apps/untested/app.yaml":      "image: untested:1\n",
		"kubernetes/doorstep/config.yaml":        "apps: []\n",
		"kubernetes/apps/unmanaged/app.yaml":     "image: unmanaged:1\n",
		"kubernetes/apps/ntfy/secrets/user.yaml": "user: alice\n",
		"kubernetes/apps/ntfy/obsolete.yaml":     "kind: ConfigMap\n",
	})
	f.propose(map[string]string{ntfyFile: "image: ntfy:2\n"})
	return f
}

func (f *fixture) propose(files map[string]string) {
	f.head = f.repo.Commit(branch, "bump", files)
	f.openByBot()
}

func (f *fixture) openByBot() {
	if len(f.repo.Pulls()) == 0 {
		f.repo.AddPull(githubtest.PullRequest{Title: "Update ntfy to v2", Body: "Release notes", Head: branch})
		f.repo.SetPullAuthor(1, bot)
	}
	f.repo.IdentifyCommit(f.head, byBot)
	f.repo.ForgetBranchActivity(branch)
	f.repo.RecordBranchCreation(branch, f.head, bot)
	f.server.SetCheckRuns(owner, repoName, f.head, lintOnly...)
}

func (f *fixture) repropose(files map[string]string) {
	f.repo.CreateBranch(branch, "main")
	f.propose(files)
}

func (f *fixture) push(files map[string]string, identity githubtest.CommitIdentity, pusher githubtest.Account) {
	before := f.head
	f.head = f.repo.Commit(branch, "more", files)
	f.repo.IdentifyCommit(f.head, identity)
	f.repo.RecordBranchUpdate(branch, "push", before, f.head, pusher)
	f.server.SetCheckRuns(owner, repoName, f.head, lintOnly...)
}

func (f *fixture) service() *delegatedmerge.Service {
	f.t.Helper()
	return f.serviceVia(nil)
}

func (f *fixture) updateFromAnotherBase(identity githubtest.CommitIdentity) {
	f.t.Helper()
	const otherBase = "other"
	f.repo.CreateBranch(otherBase, "main")
	other := f.repo.Commit(otherBase, "more", map[string]string{"kubernetes/apps/ntfy/more.yaml": "a: 1\n"})
	f.repo.SetPullBase(1, otherBase)
	repo, err := apptest.New(f.t, f.server).Repo(f.t.Context(), owner, repoName, github.WriteGitOps)
	if err == nil {
		err = repo.UpdatePullRequestBranch(f.t.Context(), 1, f.head)
	}
	if err != nil {
		f.t.Fatalf("update branch: %v", err)
	}
	before := f.head
	f.head, _ = f.repo.BranchSHA(branch)
	f.repo.IdentifyCommit(other, identity)
	f.repo.IdentifyCommit(f.head, identity)
	f.repo.RecordBranchUpdate(branch, "push", before, f.head, intruder)
	f.server.SetCheckRuns(owner, repoName, f.head, lintOnly...)
	f.repo.SetPullBase(1, "main")
}

func (f *fixture) serviceVia(transport http.RoundTripper) *delegatedmerge.Service {
	f.t.Helper()
	file, err := config.Parse(strings.NewReader(f.config))
	if err != nil {
		f.t.Fatalf("parse configuration: %v", err)
	}
	catalog := file.Catalog()
	if err := catalog.Validate(); err != nil {
		f.t.Fatalf("validate configuration: %v", err)
	}
	app := apptest.NewWithTransport(f.t, f.server, transport)
	service, err := delegatedmerge.New(delegatedmerge.Options{
		Catalog: catalog,
		GitHub:  app,
		Checks:  intake.LiveChecks{Source: intake.GitHub{Clients: app}},
		Audit:   f.audit,
		Tokens:  f.tokens,
		Alerts:  f.alerts,
		Wait:    func(context.Context, time.Duration) error { return nil },
		Now:     func() time.Time { return acceptedAt.Add(f.age) },
	})
	if err != nil {
		f.t.Fatalf("New: %v", err)
	}
	return service
}

func (f *fixture) request() delegatedmerge.Request {
	base, _ := f.repo.BranchSHA("main")
	return delegatedmerge.Request{
		Repository:    owner + "/" + repoName,
		PullRequest:   1,
		HeadSHA:       f.head,
		BaseSHA:       base,
		Reason:        "minor release, changelog reviewed",
		PolicyVersion: "policy-2026.1",
		EvidenceURL:   "https://reviews.example.com/runs/42",
		Actor:         reviewer,
		Role:          core.RoleViewer,
	}
}

func (f *fixture) details(action core.AuditAction) []detail {
	f.t.Helper()
	f.audit.mu.Lock()
	defer f.audit.mu.Unlock()
	var out []detail
	for _, entry := range f.audit.entries {
		if entry.Action != action {
			continue
		}
		var d detail
		if err := json.Unmarshal(entry.Detail, &d); err != nil {
			f.t.Fatalf("decode audit detail: %v", err)
		}
		out = append(out, d)
	}
	return out
}

func (f *fixture) assertNotMerged() {
	f.t.Helper()
	if f.repo.Pulls()[0].Merged {
		f.t.Error("the pull request was merged")
	}
}

func (f *fixture) assertRefused(err error, want delegatedmerge.Code) {
	f.t.Helper()
	refusal, ok := errors.AsType[*delegatedmerge.Refusal](err)
	if !ok || refusal.Code != want {
		f.t.Fatalf("error = %v, want a refusal with code %s", err, want)
	}
	f.assertNotMerged()
	requests := f.details(core.AuditMergeRequest)
	if len(requests) != 1 || requests[0].Outcome != "refused" || requests[0].Code != string(want) {
		f.t.Errorf("audited requests = %+v, want one refusal with code %s", requests, want)
	}
	if results := f.details(core.AuditMergeResult); len(results) != 0 {
		f.t.Errorf("audited results = %+v, want none", results)
	}
}

func (f *fixture) onRequest(method, path string, occurrence int, act func()) {
	var mu sync.Mutex
	seen := 0
	f.repo.OnRequest(func(gotMethod, gotPath string) {
		if gotMethod != method || gotPath != path {
			return
		}
		mu.Lock()
		seen++
		due := seen == occurrence
		mu.Unlock()
		if due {
			act()
		}
	})
}

func manyFiles(count int) map[string]string {
	files := make(map[string]string, count)
	for i := range count {
		files[fmt.Sprintf("kubernetes/apps/ntfy/generated/%d.yaml", i)] = fmt.Sprintf("a: %d\n", i)
	}
	return files
}

func failOnce(method, path string, status int, afterServing bool) http.RoundTripper {
	var once sync.Once
	return roundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method != method || req.URL.Path != path {
			return http.DefaultTransport.RoundTrip(req)
		}
		fail := false
		once.Do(func() { fail = true })
		if !fail {
			return http.DefaultTransport.RoundTrip(req)
		}
		if afterServing {
			resp, err := http.DefaultTransport.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			_ = resp.Body.Close()
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func answerMerge(status int, message string) http.RoundTripper {
	return roundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPut || req.URL.Path != mergePath {
			return http.DefaultTransport.RoundTrip(req)
		}
		body := io.NopCloser(strings.NewReader(`{"message":"` + message + `"}`))
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: body, Request: req}, nil
	})
}
