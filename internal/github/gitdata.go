package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var (
	ErrNotFastForward = errors.New("ref update is not a fast forward")
	ErrTreeTruncated  = errors.New("tree listing was truncated")
)

const EmptyTreeSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

type DeleteFileRequest struct {
	Path    string
	Branch  string
	Message string
	SHA     string
}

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
	Path    string
	Mode    string
	Type    string
	SHA     string
	Content []byte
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
	body := struct {
		BaseTree string           `json:"base_tree"`
		Tree     []map[string]any `json:"tree"`
	}{BaseTree: base}
	for _, e := range entries {
		if err := validatePath(e.Path); err != nil {
			return "", err
		}
		out := map[string]any{"path": e.Path, "mode": e.Mode, "type": e.Type}
		switch {
		case e.Content != nil:
			out["content"] = string(e.Content)
		case e.SHA != "":
			out["sha"] = e.SHA
		default:
			out["sha"] = nil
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

func (r *Repo) ListTree(ctx context.Context, ref string) ([]TreeEntry, error) {
	if err := validateRef(ref); err != nil {
		return nil, err
	}
	var out struct {
		Tree []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	query := url.Values{"recursive": {"1"}}
	if err := r.do(ctx, http.MethodGet, r.endpoint("git/trees", ref), query, nil, &out); err != nil {
		if HasStatus(err, http.StatusNotFound) {
			return nil, fmt.Errorf("%w: tree of %s in %s: %w", ErrRefNotFound, ref, r.FullName(), err)
		}
		return nil, fmt.Errorf("list tree of %s in %s: %w", ref, r.FullName(), err)
	}
	if out.Truncated {
		return nil, fmt.Errorf("%w: tree of %s in %s has more entries than one response holds", ErrTreeTruncated, ref, r.FullName())
	}
	entries := make([]TreeEntry, 0, len(out.Tree))
	for _, e := range out.Tree {
		entries = append(entries, TreeEntry{Path: e.Path, Type: e.Type, SHA: e.SHA})
	}
	return entries, nil
}

func (r *Repo) DeleteFile(ctx context.Context, req DeleteFileRequest) (string, error) {
	if err := validatePath(req.Path); err != nil {
		return "", err
	}
	if err := validateRef(req.Branch); err != nil {
		return "", err
	}
	switch {
	case strings.TrimSpace(req.Message) == "":
		return "", errors.New("delete file: commit message is required")
	case req.SHA == "":
		return "", errors.New("delete file: blob sha is required")
	}
	body := struct {
		Message string `json:"message"`
		SHA     string `json:"sha"`
		Branch  string `json:"branch"`
	}{Message: req.Message, SHA: req.SHA, Branch: req.Branch}
	var out struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := r.do(ctx, http.MethodDelete, r.endpoint("contents", req.Path), nil, body, &out); err != nil {
		return "", fmt.Errorf("delete %s on %s in %s: %w", req.Path, req.Branch, r.FullName(), err)
	}
	if out.Commit.SHA == "" {
		return "", fmt.Errorf("delete %s on %s in %s: response has no commit sha", req.Path, req.Branch, r.FullName())
	}
	return out.Commit.SHA, nil
}

func (r *Repo) Blob(ctx context.Context, sha string) ([]byte, error) {
	if !commitSHAPattern.MatchString(sha) {
		return nil, fmt.Errorf("get blob %s: %w: %q must be 40 lowercase hex characters", r.FullName(), ErrInvalidCommitSHA, sha)
	}
	var out struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		Size     int64  `json:"size"`
	}
	if err := r.do(ctx, http.MethodGet, r.endpoint("git/blobs", sha), nil, nil, &out); err != nil {
		return nil, fmt.Errorf("get blob %s in %s: %w", sha, r.FullName(), err)
	}
	switch {
	case out.Size > MaxFileSize:
		return nil, fmt.Errorf("%w: blob %s in %s is %d bytes, the limit is %d", ErrFileTooLarge, sha, r.FullName(), out.Size, MaxFileSize)
	case out.Encoding != "base64":
		return nil, fmt.Errorf("blob %s in %s has unsupported encoding %q", sha, r.FullName(), out.Encoding)
	}
	content, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("decode blob %s in %s: %w", sha, r.FullName(), err)
	}
	if int64(len(content)) != out.Size {
		return nil, fmt.Errorf("blob %s in %s is %d bytes, expected %d", sha, r.FullName(), len(content), out.Size)
	}
	return content, nil
}
