package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

const (
	maxCompareCommits = 250
	MaxCompareFiles   = 300
)

var ErrCommitNotFound = errors.New("commit not found")

type CommitRange struct {
	Status         Comparison
	Total          int
	Commits        []CommitInfo
	Files          []ChangedFile
	FilesTruncated bool
}

func (r CommitRange) Changes() FileComparison {
	return FileComparison{Status: r.Status, Files: r.Files, Truncated: r.FilesTruncated}
}

type ChangedFile struct {
	Path         string
	PreviousPath string
}

type FileComparison struct {
	Status    Comparison
	Files     []ChangedFile
	Truncated bool
}

type CommitChanges struct {
	Files     []ChangedFile
	Truncated bool
}

type CommitPullRequest struct {
	Number         int
	URL            string
	Title          string
	Merged         bool
	MergeCommitSHA string
	BaseRef        string
	Labels         []string
}

type fileResponse struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
}

func changedFiles(in []fileResponse) ([]ChangedFile, bool, error) {
	var out []ChangedFile
	for _, f := range in {
		if f.Filename == "" {
			return nil, false, errors.New("a changed file has no name")
		}
		out = append(out, ChangedFile{Path: f.Filename, PreviousPath: f.PreviousFilename})
	}
	return out, len(in) >= MaxCompareFiles, nil
}

type accountResponse struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

type commitResponse struct {
	SHA    string `json:"sha"`
	Commit struct {
		Message      string `json:"message"`
		Verification struct {
			Verified bool `json:"verified"`
		} `json:"verification"`
	} `json:"commit"`
	Author    accountResponse `json:"author"`
	Committer accountResponse `json:"committer"`
}

func (c commitResponse) info() CommitInfo {
	return CommitInfo{
		SHA:            c.SHA,
		Message:        c.Commit.Message,
		AuthorID:       c.Author.ID,
		CommitterID:    c.Committer.ID,
		CommitterLogin: c.Committer.Login,
		Verified:       c.Commit.Verification.Verified,
	}
}

func (c *Client) CommitRange(ctx context.Context, owner, repo, base, head string, limit int) (CommitRange, error) {
	path, err := repoPath(owner, repo, "compare", base+"..."+head)
	if err != nil {
		return CommitRange{}, err
	}
	for _, sha := range []string{base, head} {
		if !commitSHAPattern.MatchString(sha) {
			return CommitRange{}, fmt.Errorf("compare %s/%s: %w: %q must be 40 lowercase hex characters", owner, repo, ErrInvalidCommitSHA, sha)
		}
	}
	if limit < 1 || limit > maxCompareCommits {
		return CommitRange{}, fmt.Errorf("compare %s/%s: limit %d must be between 1 and %d", owner, repo, limit, maxCompareCommits)
	}
	var out struct {
		Status       Comparison       `json:"status"`
		TotalCommits int              `json:"total_commits"`
		Commits      []commitResponse `json:"commits"`
		Files        []fileResponse   `json:"files"`
	}
	path += "?" + url.Values{"per_page": {strconv.Itoa(limit)}}.Encode()
	if err := c.Do(ctx, http.MethodGet, path, nil, &out); err != nil {
		if hasStatus(err, http.StatusNotFound) {
			return CommitRange{}, fmt.Errorf("compare %s...%s in %s/%s: %w: %w", base, head, owner, repo, ErrCommitNotFound, err)
		}
		return CommitRange{}, fmt.Errorf("compare %s...%s in %s/%s: %w", base, head, owner, repo, err)
	}
	switch out.Status {
	case ComparisonAhead, ComparisonBehind, ComparisonIdentical, ComparisonDiverged:
	default:
		return CommitRange{}, fmt.Errorf("compare %s...%s in %s/%s: unexpected status %q", base, head, owner, repo, out.Status)
	}
	files, truncated, err := changedFiles(out.Files)
	if err != nil {
		return CommitRange{}, fmt.Errorf("compare %s...%s in %s/%s: %w", base, head, owner, repo, err)
	}
	r := CommitRange{Status: out.Status, Total: max(out.TotalCommits, len(out.Commits)), Files: files, FilesTruncated: truncated}
	for _, commit := range out.Commits[:min(len(out.Commits), limit)] {
		if !commitSHAPattern.MatchString(commit.SHA) {
			return CommitRange{}, fmt.Errorf("compare %s...%s in %s/%s: %w: %q", base, head, owner, repo, ErrInvalidCommitSHA, commit.SHA)
		}
		r.Commits = append(r.Commits, commit.info())
	}
	return r, nil
}

func (c *Client) CompareFiles(ctx context.Context, owner, repo, base, head string) (FileComparison, error) {
	path, err := repoPath(owner, repo, "compare", base+"..."+head)
	if err != nil {
		return FileComparison{}, err
	}
	for _, sha := range []string{base, head} {
		if !commitSHAPattern.MatchString(sha) {
			return FileComparison{}, fmt.Errorf("compare %s/%s: %w: %q must be 40 lowercase hex characters", owner, repo, ErrInvalidCommitSHA, sha)
		}
	}
	var out struct {
		Status Comparison     `json:"status"`
		Files  []fileResponse `json:"files"`
	}
	path += "?" + url.Values{"per_page": {"1"}}.Encode()
	if err := c.Do(ctx, http.MethodGet, path, nil, &out); err != nil {
		if hasStatus(err, http.StatusNotFound) {
			return FileComparison{}, fmt.Errorf("compare files %s...%s in %s/%s: %w: %w", base, head, owner, repo, ErrCommitNotFound, err)
		}
		return FileComparison{}, fmt.Errorf("compare files %s...%s in %s/%s: %w", base, head, owner, repo, err)
	}
	switch out.Status {
	case ComparisonAhead, ComparisonBehind, ComparisonIdentical, ComparisonDiverged:
	default:
		return FileComparison{}, fmt.Errorf("compare files %s...%s in %s/%s: unexpected status %q", base, head, owner, repo, out.Status)
	}
	files, truncated, err := changedFiles(out.Files)
	if err != nil {
		return FileComparison{}, fmt.Errorf("compare files %s...%s in %s/%s: %w", base, head, owner, repo, err)
	}
	return FileComparison{Status: out.Status, Files: files, Truncated: truncated}, nil
}

func (c *Client) Commit(ctx context.Context, owner, repo, sha string) (CommitInfo, error) {
	path, err := commitPath(owner, repo, sha)
	if err != nil {
		return CommitInfo{}, err
	}
	var out commitResponse
	if err := c.Do(ctx, http.MethodGet, path, nil, &out); err != nil {
		if hasStatus(err, http.StatusNotFound) || hasStatus(err, http.StatusUnprocessableEntity) {
			return CommitInfo{}, fmt.Errorf("get commit %s in %s/%s: %w: %w", sha, owner, repo, ErrCommitNotFound, err)
		}
		return CommitInfo{}, fmt.Errorf("get commit %s in %s/%s: %w", sha, owner, repo, err)
	}
	if out.SHA != sha {
		return CommitInfo{}, fmt.Errorf("get commit %s in %s/%s: response names commit %q", sha, owner, repo, out.SHA)
	}
	return out.info(), nil
}

func (c *Client) CommitFiles(ctx context.Context, owner, repo, sha string) (CommitChanges, error) {
	path, err := commitPath(owner, repo, sha)
	if err != nil {
		return CommitChanges{}, err
	}
	var out struct {
		SHA   string         `json:"sha"`
		Files []fileResponse `json:"files"`
	}
	path += "?" + url.Values{"per_page": {strconv.Itoa(MaxCompareFiles)}}.Encode()
	if err := c.Do(ctx, http.MethodGet, path, nil, &out); err != nil {
		if hasStatus(err, http.StatusNotFound) || hasStatus(err, http.StatusUnprocessableEntity) {
			return CommitChanges{}, fmt.Errorf("files of commit %s in %s/%s: %w: %w", sha, owner, repo, ErrCommitNotFound, err)
		}
		return CommitChanges{}, fmt.Errorf("files of commit %s in %s/%s: %w", sha, owner, repo, err)
	}
	if out.SHA != sha {
		return CommitChanges{}, fmt.Errorf("files of commit %s in %s/%s: response names commit %q", sha, owner, repo, out.SHA)
	}
	files, truncated, err := changedFiles(out.Files)
	if err != nil {
		return CommitChanges{}, fmt.Errorf("files of commit %s in %s/%s: %w", sha, owner, repo, err)
	}
	return CommitChanges{Files: files, Truncated: truncated}, nil
}

func (c *Client) CommitPullRequests(ctx context.Context, owner, repo, sha string) ([]CommitPullRequest, error) {
	path, err := commitPath(owner, repo, sha, "pulls")
	if err != nil {
		return nil, err
	}
	var out []struct {
		Number         int     `json:"number"`
		HTMLURL        string  `json:"html_url"`
		Title          string  `json:"title"`
		MergeCommitSHA *string `json:"merge_commit_sha"`
		Merged         bool    `json:"merged"`
		MergedAt       *string `json:"merged_at"`
		Base           struct {
			Ref string `json:"ref"`
		} `json:"base"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	path += "?" + url.Values{"per_page": {"100"}}.Encode()
	if err := c.Do(ctx, http.MethodGet, path, nil, &out); err != nil {
		if hasStatus(err, http.StatusNotFound) || hasStatus(err, http.StatusUnprocessableEntity) {
			return nil, fmt.Errorf("pull requests of commit %s in %s/%s: %w: %w", sha, owner, repo, ErrCommitNotFound, err)
		}
		return nil, fmt.Errorf("pull requests of commit %s in %s/%s: %w", sha, owner, repo, err)
	}
	pulls := make([]CommitPullRequest, 0, len(out))
	for _, p := range out {
		pr := CommitPullRequest{Number: p.Number, URL: p.HTMLURL, Title: p.Title, Merged: p.Merged || p.MergedAt != nil, BaseRef: p.Base.Ref}
		if p.MergeCommitSHA != nil {
			pr.MergeCommitSHA = *p.MergeCommitSHA
		}
		for _, l := range p.Labels {
			pr.Labels = append(pr.Labels, l.Name)
		}
		pulls = append(pulls, pr)
	}
	return pulls, nil
}

func commitPath(owner, repo, sha string, rest ...string) (string, error) {
	if !commitSHAPattern.MatchString(sha) {
		return "", fmt.Errorf("%w: %q must be 40 lowercase hex characters", ErrInvalidCommitSHA, sha)
	}
	return repoPath(owner, repo, append([]string{"commits", sha}, rest...)...)
}
