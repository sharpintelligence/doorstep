package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

const MaxPathCommits = 100

// CommitInfo describes a commit. AuthorID, CommitterID and CommitterLogin are the accounts GitHub matches to the
// commit's email addresses, which anyone can write, so they prove nothing unless Verified is true: then the committer signed it.
type CommitInfo struct {
	SHA            string
	Message        string
	AuthorID       int64
	CommitterID    int64
	CommitterLogin string
	Verified       bool
}

func (r *Repo) ListCommits(ctx context.Context, ref, path string, limit int) ([]CommitInfo, error) {
	return r.client.PathCommits(ctx, r.owner, r.name, ref, path, limit)
}

func (c *Client) PathCommits(ctx context.Context, owner, repo, ref, path string, limit int) ([]CommitInfo, error) {
	if err := validateRef(ref); err != nil {
		return nil, err
	}
	if err := validatePath(path); err != nil {
		return nil, err
	}
	if limit < 1 || limit > MaxPathCommits {
		return nil, fmt.Errorf("list commits: limit %d must be between 1 and %d", limit, MaxPathCommits)
	}
	endpoint, err := repoPath(owner, repo, "commits")
	if err != nil {
		return nil, err
	}
	query := url.Values{"sha": {ref}, "path": {path}, "per_page": {strconv.Itoa(limit)}}
	var out []commitResponse
	if err := c.Do(ctx, http.MethodGet, endpoint+"?"+query.Encode(), nil, &out); err != nil {
		if hasStatus(err, http.StatusNotFound) || hasStatus(err, http.StatusUnprocessableEntity) {
			return nil, fmt.Errorf("list commits of %s on %s in %s/%s: %w: %w", path, ref, owner, repo, ErrCommitNotFound, err)
		}
		return nil, fmt.Errorf("list commits of %s on %s in %s/%s: %w", path, ref, owner, repo, err)
	}
	out = out[:min(len(out), limit)]
	commits := make([]CommitInfo, 0, len(out))
	for _, commit := range out {
		commits = append(commits, commit.info())
	}
	return commits, nil
}
