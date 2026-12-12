package intake

import (
	"context"
	"errors"
	"fmt"

	"github.com/sharpintelligence/doorstep/internal/github"
)

type RepoClients interface {
	RepoClient(ctx context.Context, owner, repo string, permissions github.Permissions) (*github.Client, error)
}

type GitHub struct {
	Clients RepoClients
}

func (g GitHub) Checks(ctx context.Context, repository, sha string, names []string) (Snapshot, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return Snapshot{}, fmt.Errorf("read checks for %s@%s: %w", repository, sha, err)
	}
	var s Snapshot
	if len(names) == 0 {
		if s.CheckRuns, err = client.ListCheckRuns(ctx, owner, name, sha); err != nil {
			return Snapshot{}, err
		}
		if s.Suites, err = client.ListCheckSuites(ctx, owner, name, sha); err != nil {
			return Snapshot{}, err
		}
	}
	for _, check := range uniqueNames(names) {
		runs, err := client.ListCheckRunsNamed(ctx, owner, name, sha, check)
		if err != nil {
			return Snapshot{}, err
		}
		s.CheckRuns = append(s.CheckRuns, runs...)
	}
	if s.Statuses, err = client.CombinedStatus(ctx, owner, name, sha); err != nil {
		return Snapshot{}, err
	}
	return s, nil
}

func (g GitHub) CheckRuns(ctx context.Context, repository, sha, check string) ([]github.CheckRun, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return nil, fmt.Errorf("read check runs %q of %s@%s: %w", check, repository, sha, err)
	}
	return client.ListAllCheckRunsNamed(ctx, owner, name, sha, check)
}

func (g GitHub) BranchHead(ctx context.Context, repository, branch string) (string, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return "", fmt.Errorf("read head of %s branch %s: %w", repository, branch, err)
	}
	head, err := client.BranchHead(ctx, owner, name, branch)
	if errors.Is(err, github.ErrBranchNotFound) {
		return "", nil
	}
	return head, err
}

func (g GitHub) Range(ctx context.Context, repository, base, head string, limit int) (github.CommitRange, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return github.CommitRange{}, fmt.Errorf("compare %s...%s in %s: %w", base, head, repository, err)
	}
	return client.CommitRange(ctx, owner, name, base, head, limit)
}

func (g GitHub) CompareFiles(ctx context.Context, repository, base, head string) (github.FileComparison, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return github.FileComparison{}, fmt.Errorf("compare files %s...%s in %s: %w", base, head, repository, err)
	}
	return client.CompareFiles(ctx, owner, name, base, head)
}

func (g GitHub) Commit(ctx context.Context, repository, sha string) (github.CommitInfo, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return github.CommitInfo{}, fmt.Errorf("read commit %s in %s: %w", sha, repository, err)
	}
	return client.Commit(ctx, owner, name, sha)
}

func (g GitHub) CommitFiles(ctx context.Context, repository, sha string) (github.CommitChanges, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return github.CommitChanges{}, fmt.Errorf("read the files of %s in %s: %w", sha, repository, err)
	}
	return client.CommitFiles(ctx, owner, name, sha)
}

func (g GitHub) PathCommits(ctx context.Context, repository, ref, path string, limit int) ([]github.CommitInfo, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return nil, fmt.Errorf("list the commits that changed %s on %s in %s: %w", path, ref, repository, err)
	}
	return client.PathCommits(ctx, owner, name, ref, path, limit)
}

func (g GitHub) PullRequests(ctx context.Context, repository, sha string) ([]github.CommitPullRequest, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return nil, fmt.Errorf("read pull requests of %s in %s: %w", sha, repository, err)
	}
	return client.CommitPullRequests(ctx, owner, name, sha)
}

func (g GitHub) OpenPullRequests(ctx context.Context, repository, base string, limit int) ([]github.PullRequest, error) {
	client, owner, name, err := g.client(ctx, repository, github.ReadRepository)
	if err != nil {
		return nil, fmt.Errorf("list open pull requests into %s in %s: %w", base, repository, err)
	}
	return client.OpenPullRequests(ctx, owner, name, base, limit)
}

func (g GitHub) CreateCommitStatus(ctx context.Context, repository, sha string, req github.CommitStatusRequest) error {
	client, owner, name, err := g.client(ctx, repository, github.WriteStatuses)
	if err != nil {
		return fmt.Errorf("create commit status %s for %s@%s: %w", req.Context, repository, sha, err)
	}
	return client.CreateCommitStatus(ctx, owner, name, sha, req)
}

func (g GitHub) client(ctx context.Context, repository string, permissions github.Permissions) (*github.Client, string, string, error) {
	owner, name, err := github.ParseRepository(repository)
	if err != nil {
		return nil, "", "", err
	}
	client, err := g.Clients.RepoClient(ctx, owner, name, permissions)
	if err != nil {
		return nil, "", "", err
	}
	return client, owner, name, nil
}
