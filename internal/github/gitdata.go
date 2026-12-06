package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

var ErrNotFastForward = errors.New("ref update is not a fast forward")

const (
	TreeModeDirectory = "040000"
	TreeTypeTree      = "tree"
	TreeTypeBlob      = "blob"
)

type GitCommit struct {
	SHA       string
	Tree      string
	Parents   []string
	Message   string
	Committed time.Time
}

type TreeEntry struct {
	Path string
	Mode string
	Type string
	SHA  string
}

type gitCommitResponse struct {
	SHA     string `json:"sha"`
	Message string `json:"message"`
	Tree    struct {
		SHA string `json:"sha"`
	} `json:"tree"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
	Committer struct {
		Date time.Time `json:"date"`
	} `json:"committer"`
}

func (r *Repo) GitCommit(ctx context.Context, sha string) (GitCommit, error) {
	if !commitSHAPattern.MatchString(sha) {
		return GitCommit{}, fmt.Errorf("get commit %s: %w: %q must be 40 lowercase hex characters", r.FullName(), ErrInvalidCommitSHA, sha)
	}
	var out gitCommitResponse
	if err := r.do(ctx, http.MethodGet, r.endpoint("git/commits", sha), nil, nil, &out); err != nil {
		if HasStatus(err, http.StatusNotFound) || HasStatus(err, http.StatusUnprocessableEntity) {
			return GitCommit{}, fmt.Errorf("get commit %s in %s: %w: %w", sha, r.FullName(), ErrCommitNotFound, err)
		}
		return GitCommit{}, fmt.Errorf("get commit %s in %s: %w", sha, r.FullName(), err)
	}
	if out.SHA != sha || !commitSHAPattern.MatchString(out.Tree.SHA) {
		return GitCommit{}, fmt.Errorf("get commit %s in %s: response names commit %q with tree %q", sha, r.FullName(), out.SHA, out.Tree.SHA)
	}
	c := GitCommit{SHA: out.SHA, Tree: out.Tree.SHA, Message: out.Message, Committed: out.Committer.Date}
	for _, p := range out.Parents {
		c.Parents = append(c.Parents, p.SHA)
	}
	return c, nil
}

func (r *Repo) Tree(ctx context.Context, sha string) ([]TreeEntry, error) {
	if !commitSHAPattern.MatchString(sha) {
		return nil, fmt.Errorf("get tree %s: %w: %q must be 40 lowercase hex characters", r.FullName(), ErrInvalidCommitSHA, sha)
	}
	var out struct {
		Tree []struct {
			Path string `json:"path"`
			Mode string `json:"mode"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := r.do(ctx, http.MethodGet, r.endpoint("git/trees", sha), nil, nil, &out); err != nil {
		return nil, fmt.Errorf("get tree %s in %s: %w", sha, r.FullName(), err)
	}
	if out.Truncated {
		return nil, fmt.Errorf("get tree %s in %s: the response is truncated", sha, r.FullName())
	}
	entries := make([]TreeEntry, 0, len(out.Tree))
	for _, e := range out.Tree {
		entries = append(entries, TreeEntry{Path: e.Path, Mode: e.Mode, Type: e.Type, SHA: e.SHA})
	}
	return entries, nil
}

func (r *Repo) CreateTree(ctx context.Context, base string, entries []TreeEntry) (string, error) {
	if !commitSHAPattern.MatchString(base) {
		return "", fmt.Errorf("create tree in %s: %w: base %q must be 40 lowercase hex characters", r.FullName(), ErrInvalidCommitSHA, base)
	}
	type entry struct {
		Path string  `json:"path"`
		Mode string  `json:"mode"`
		Type string  `json:"type"`
		SHA  *string `json:"sha"`
	}
	body := struct {
		BaseTree string  `json:"base_tree"`
		Tree     []entry `json:"tree"`
	}{BaseTree: base}
	for _, e := range entries {
		if err := validatePath(e.Path); err != nil {
			return "", err
		}
		out := entry{Path: e.Path, Mode: e.Mode, Type: e.Type}
		if e.SHA != "" {
			out.SHA = &e.SHA
		}
		body.Tree = append(body.Tree, out)
	}
	var out struct {
		SHA string `json:"sha"`
	}
	if err := r.do(ctx, http.MethodPost, r.endpoint("git/trees"), nil, body, &out); err != nil {
		return "", fmt.Errorf("create tree in %s: %w", r.FullName(), err)
	}
	if !commitSHAPattern.MatchString(out.SHA) {
		return "", fmt.Errorf("create tree in %s: response names tree %q", r.FullName(), out.SHA)
	}
	return out.SHA, nil
}

func (r *Repo) CreateCommit(ctx context.Context, message, tree string, parents []string) (string, error) {
	for _, sha := range append([]string{tree}, parents...) {
		if !commitSHAPattern.MatchString(sha) {
			return "", fmt.Errorf("create commit in %s: %w: %q must be 40 lowercase hex characters", r.FullName(), ErrInvalidCommitSHA, sha)
		}
	}
	body := struct {
		Message string   `json:"message"`
		Tree    string   `json:"tree"`
		Parents []string `json:"parents"`
	}{Message: message, Tree: tree, Parents: parents}
	var out struct {
		SHA string `json:"sha"`
	}
	if err := r.do(ctx, http.MethodPost, r.endpoint("git/commits"), nil, body, &out); err != nil {
		return "", fmt.Errorf("create commit in %s: %w", r.FullName(), err)
	}
	if !commitSHAPattern.MatchString(out.SHA) {
		return "", fmt.Errorf("create commit in %s: response names commit %q", r.FullName(), out.SHA)
	}
	return out.SHA, nil
}

func (r *Repo) FastForwardBranch(ctx context.Context, branch, sha string) error {
	if err := validateRef(branch); err != nil {
		return err
	}
	body := struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}{SHA: sha}
	if err := r.do(ctx, http.MethodPatch, r.endpoint("git/refs/heads", branch), nil, body, nil); err != nil {
		switch {
		case HasMessage(err, http.StatusUnprocessableEntity, "fast forward"):
			return fmt.Errorf("%w: branch %s in %s: %w", ErrNotFastForward, branch, r.FullName(), err)
		case HasStatus(err, http.StatusNotFound) || HasMessage(err, http.StatusUnprocessableEntity, "reference does not exist"):
			return fmt.Errorf("%w: branch %s in %s: %w", ErrRefNotFound, branch, r.FullName(), err)
		}
		return fmt.Errorf("update branch %s in %s: %w", branch, r.FullName(), err)
	}
	return nil
}
