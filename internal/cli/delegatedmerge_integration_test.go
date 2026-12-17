package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const (
	delegatedMergeConfig = `
delegated_merge:
  approvers: ["token:engine-viewer"]
  authors: ["id:29139614"]
` + promotedConfig + `
    migrations: {}
`
	delegatedMergePath = "/api/v1/repos/example-user/homelab/pulls/1/merge"
)

func (s *engineServe) call(method, path, token, body string) (int, string) {
	s.t.Helper()
	req, err := http.NewRequestWithContext(s.t.Context(), method, "http://"+s.addr+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp.StatusCode, string(answer)
}

func openNtfyPull(f *engineFixture) string {
	bot := githubtest.Account{ID: 29139614, Login: "renovate[bot]"}
	head := f.homelab.Commit("renovate/ntfy", "bump ntfy", map[string]string{"kubernetes/apps/ntfy/app.yaml": "image: binwiederhier/ntfy:v2.34.0\n"})
	number := f.homelab.AddPull(githubtest.PullRequest{Title: "bump ntfy", Head: "renovate/ntfy"})
	f.homelab.SetPullAuthor(number, bot)
	f.homelab.IdentifyCommit(head, githubtest.CommitIdentity{Author: bot, Committer: githubtest.Account{ID: 19864447, Login: "web-flow"}, Verified: true})
	f.homelab.RecordBranchCreation("renovate/ntfy", head, bot)
	f.github.SetCheckRuns("example-user", "homelab", head, githubtest.CheckRun{ID: 1, Name: "lint", Status: "completed", Conclusion: "success"})
	return head
}

func TestDelegatedMergeIsPromotedAsAMigration(t *testing.T) {
	t.Parallel()

	f := newEngineFixture(t)
	onboarded := f.homelab.Commit("main", "add ntfy", map[string]string{"kubernetes/apps/ntfy/app.yaml": "image: binwiederhier/ntfy:v2.33.0\n"})
	f.argo.Set(ntfyApplication("main", onboarded))
	s := startEngineServeWith(t, f, delegatedMergeConfig)
	awaitNtfyDeployBranch(t, f.homelab)
	f.argo.Set(ntfyApplication("deploy/ntfy", onboarded))
	followCtx, stopFollowing := context.WithCancel(t.Context())
	defer stopFollowing()
	followNtfyDeployBranch(followCtx, f)

	head := openNtfyPull(f)
	approver := s.token(core.RoleViewer)
	body := `{"head_sha":"` + head + `","base_sha":"` + onboarded + `","reason":"reviewed","policy_version":"v1","evidence_url":"https://reviews.example.com/1","migration":true}`
	if status, answer := s.call(http.MethodPost, delegatedMergePath, s.token(core.RoleDeployer), body); status != http.StatusForbidden {
		t.Fatalf("merge by a deployer = %d %s, want 403", status, answer)
	}
	status, answer := s.call(http.MethodPost, delegatedMergePath, approver, body)
	if status != http.StatusOK {
		t.Fatalf("merge = %d %s\n%s", status, answer, s.stderr.String())
	}
	var merged struct {
		MergeCommitSHA string `json:"merge_commit_sha"`
	}
	if err := json.Unmarshal([]byte(answer), &merged); err != nil {
		t.Fatalf("decode %s: %v", answer, err)
	}
	s.pushHomelab(merged.MergeCommitSHA)
	tracked := s.awaitTracked(merged.MergeCommitSHA)
	d := s.awaitState(*tracked.DeploymentID, core.StateSucceeded, core.StateFailed)
	if d.State != core.StateSucceeded || !d.Migration {
		t.Errorf("deployment = %s, migration %t (%s), want a succeeded migration", d.State, d.Migration, d.FailureReason)
	}

	for action, want := range map[core.AuditAction]int{core.AuditMergeRequest: 2, core.AuditMergeResult: 1} {
		entries, err := s.store.ListAudit(t.Context(), store.AuditFilter{Action: action})
		if err != nil || len(entries) != want {
			t.Errorf("%s audit = %+v, %v, want %d entries", action, entries, err, want)
		}
	}
}

func TestApproverCanDoNothingElseAndIsRevokedAtOnce(t *testing.T) {
	t.Parallel()

	f := newEngineFixture(t)
	onboarded := f.homelab.Commit("main", "add ntfy", map[string]string{"kubernetes/apps/ntfy/app.yaml": "image: binwiederhier/ntfy:v2.33.0\n"})
	f.argo.Set(ntfyApplication("main", onboarded))
	s := startEngineServeWith(t, f, delegatedMergeConfig)
	head := openNtfyPull(f)
	approver := s.token(core.RoleViewer)

	for _, mutation := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/v1/apps/ntfy/deployments", `{"commit_sha":"` + onboarded + `"}`},
		{http.MethodPost, "/api/v1/apps/ntfy/deployments/1/cancel", `{}`},
		{http.MethodPost, "/api/v1/deployments/1/cancel", `{}`},
		{http.MethodPost, "/api/v1/apps/ntfy/rollback", `{}`},
		{http.MethodPost, "/api/v1/apps/ntfy/blocks", `{"commit_sha":"` + onboarded + `"}`},
		{http.MethodDelete, "/api/v1/apps/ntfy/blocks/" + onboarded, ``},
		{http.MethodPost, "/api/v1/apps/ntfy/lock", `{"reason":"r"}`},
		{http.MethodDelete, "/api/v1/apps/ntfy/lock", ``},
		{http.MethodPost, "/api/v1/lock", `{"reason":"r"}`},
		{http.MethodDelete, "/api/v1/lock", ``},
		{http.MethodPost, "/api/v1/deployments/1/gates/e2e", `{"status":"passed"}`},
		{http.MethodPost, "/api/v1/apps/ntfy/commits/" + onboarded + "/gates/e2e", `{"status":"passed"}`},
	} {
		if status, answer := s.call(mutation.method, mutation.path, approver, mutation.body); status != http.StatusForbidden {
			t.Errorf("%s %s by the approver = %d %s, want 403", mutation.method, mutation.path, status, answer)
		}
	}

	var out, errOut bytes.Buffer
	if code := Run(t.Context(), []string{"token", "revoke", "engine-viewer"}, &out, &errOut, envFrom(s.env)); code != 0 {
		t.Fatalf("token revoke = %d: %s", code, errOut.String())
	}
	body := `{"head_sha":"` + head + `","base_sha":"` + onboarded + `","reason":"reviewed","policy_version":"v1","evidence_url":"https://reviews.example.com/1"}`
	if status, answer := s.call(http.MethodPost, delegatedMergePath, approver, body); status != http.StatusUnauthorized {
		t.Errorf("merge by a revoked approver = %d %s, want 401", status, answer)
	}
	if pulls := f.homelab.Pulls(); pulls[0].Merged {
		t.Error("a revoked approver merged the pull request")
	}
}
