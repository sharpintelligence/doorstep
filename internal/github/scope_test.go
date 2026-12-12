package github

import (
	"net/http"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
)

func TestRepoClientMintsNarrowTokens(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		permissions Permissions
		want        githubtest.Permissions
	}{
		{
			name:        "read repository",
			permissions: ReadRepository,
			want:        githubtest.Permissions{"checks": "read", "contents": "read", "metadata": "read", "pull_requests": "read", "statuses": "read"},
		},
		{
			name:        "write statuses",
			permissions: WriteStatuses,
			want:        githubtest.Permissions{"metadata": "read", "statuses": "write"},
		},
		{
			name:        "write deployments",
			permissions: WriteDeployments,
			want:        githubtest.Permissions{"deployments": "write", "metadata": "read"},
		},
		{
			name:        "write gitops",
			permissions: WriteGitOps,
			want:        githubtest.Permissions{"contents": "write", "metadata": "read", "pull_requests": "write"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.srv.Install("acme", "app", 7)
			f.srv.Install("acme", "other", 7)
			f.srv.Handle("GET /repos/{owner}/{repo}/ping", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			client, err := f.app.RepoClient(t.Context(), "acme", "app", tt.permissions)
			if err != nil {
				t.Fatalf("RepoClient: %v", err)
			}
			if err := client.Do(t.Context(), http.MethodGet, "/repos/acme/app/ping", nil, nil); err != nil {
				t.Fatalf("Do: %v", err)
			}
			if err := client.Do(t.Context(), http.MethodGet, "/repos/acme/other/ping", nil, nil); !HasStatus(err, http.StatusNotFound) {
				t.Errorf("request to another repository = %v, want 404", err)
			}
			f.srv.CheckMints(t, githubtest.Mint{InstallationID: 7, Repositories: []string{"app"}, Permissions: tt.want})
		})
	}
}

func TestRepoClientCachesTokensPerRepositoryAndPermissions(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.srv.Install("acme", "app", 7)
	f.srv.Install("acme", "other", 7)
	f.srv.SetBranch("acme", "app", "main", checksSHA)
	f.srv.SetBranch("acme", "other", "main", checksSHA)
	read := func(repo string, permissions Permissions) {
		t.Helper()
		client, err := f.app.RepoClient(t.Context(), "acme", repo, permissions)
		if err != nil {
			t.Fatalf("RepoClient(%s): %v", repo, err)
		}
		if _, err := client.BranchHead(t.Context(), "acme", repo, "main"); err != nil {
			t.Fatalf("BranchHead(%s): %v", repo, err)
		}
	}
	read("app", ReadRepository)
	read("app", ReadRepository)
	read("app", WriteGitOps)
	read("other", ReadRepository)
	read("app", WriteGitOps)
	if got := f.srv.TokenCalls(); got != 3 {
		t.Errorf("token calls = %d, want 3", got)
	}
}

func TestRepoClientRequestsOnlyWhatTheInstallationGrants(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.srv.Install("acme", "app", 7)
	f.srv.SetPermissions(7, githubtest.Permissions{"contents": "read", "metadata": "read", "statuses": "write"})
	f.srv.SetBranch("acme", "app", "main", checksSHA)
	f.srv.Handle("GET /repos/{owner}/{repo}/deployments", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		githubtest.WriteJSON(w, http.StatusOK, []any{})
	}))
	gitops, err := f.app.RepoClient(t.Context(), "acme", "app", WriteGitOps)
	if err != nil {
		t.Fatalf("RepoClient: %v", err)
	}
	if _, err := gitops.BranchHead(t.Context(), "acme", "app", "main"); err != nil {
		t.Fatalf("BranchHead: %v", err)
	}
	deployments, err := f.app.RepoClient(t.Context(), "acme", "app", WriteDeployments)
	if err != nil {
		t.Fatalf("RepoClient: %v", err)
	}
	if _, err := deployments.ListDeployments(t.Context(), "acme", "app", DeploymentFilter{}); !HasStatus(err, http.StatusForbidden) {
		t.Errorf("ListDeployments without the permission = %v, want 403", err)
	}
	f.srv.CheckMints(t,
		githubtest.Mint{InstallationID: 7, Repositories: []string{"app"}, Permissions: githubtest.Permissions{"contents": "read", "metadata": "read"}},
		githubtest.Mint{InstallationID: 7, Repositories: []string{"app"}, Permissions: githubtest.Permissions{"metadata": "read"}},
	)
}

func TestRepoClientFallsBackToTheInstallationsRepositories(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.srv.Install("acme", "app", 7)
	f.srv.SetBranch("acme", "app", "main", checksSHA)
	f.srv.RejectRepositoryNames(true)
	client, err := f.app.RepoClient(t.Context(), "acme", "app", ReadRepository)
	if err != nil {
		t.Fatalf("RepoClient: %v", err)
	}
	if _, err := client.BranchHead(t.Context(), "acme", "app", "main"); err != nil {
		t.Fatalf("BranchHead: %v", err)
	}
	read := githubtest.Permissions{"checks": "read", "contents": "read", "metadata": "read", "pull_requests": "read", "statuses": "read"}
	f.srv.CheckMints(t,
		githubtest.Mint{InstallationID: 7, Repositories: []string{"app"}, Permissions: read},
		githubtest.Mint{InstallationID: 7, Permissions: read},
	)
}

func TestRepoClientLooksUpAnInstallationWhosePermissionsShrank(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.srv.Install("acme", "app", 7)
	f.srv.SetBranch("acme", "app", "main", checksSHA)
	read := func() error {
		client, err := f.app.RepoClient(t.Context(), "acme", "app", ReadRepository)
		if err != nil {
			return err
		}
		_, err = client.BranchHead(t.Context(), "acme", "app", "main")
		return err
	}
	if err := read(); err != nil {
		t.Fatalf("first read: %v", err)
	}
	f.srv.RevokeTokens(7)
	f.srv.SetPermissions(7, githubtest.Permissions{"contents": "read", "metadata": "read"})
	f.app.invalidateAll()
	if err := read(); !HasStatus(err, http.StatusUnprocessableEntity) {
		t.Fatalf("read with a stale grant = %v, want 422", err)
	}
	if err := read(); err != nil {
		t.Fatalf("read after the lookup is refreshed: %v", err)
	}
	if got := f.srv.LookupCalls(); got != 2 {
		t.Errorf("lookup calls = %d, want 2", got)
	}
}

func TestNarrowTokenCannotReachPastItsPermissions(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.srv.Install("acme", "app", 7)
	f.srv.SetBranch("acme", "app", "main", checksSHA)
	client, err := f.app.RepoClient(t.Context(), "acme", "app", WriteStatuses)
	if err != nil {
		t.Fatalf("RepoClient: %v", err)
	}
	if _, err := client.BranchHead(t.Context(), "acme", "app", "main"); !HasStatus(err, http.StatusForbidden) {
		t.Errorf("BranchHead with a statuses token = %v, want 403", err)
	}
	if err := client.CreateCommitStatus(t.Context(), "acme", "app", checksSHA, CommitStatusRequest{State: CommitStatusSuccess, Context: "ci"}); err != nil {
		t.Errorf("CreateCommitStatus: %v", err)
	}
}
