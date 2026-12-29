package gitops

import (
	"context"
	"fmt"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/github"
)

func (w *Writer) ChangedPath(ctx context.Context, repository, base, head string, paths []string) (string, error) {
	if err := validateRepoName(repository); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	owner, name, _ := strings.Cut(repository, "/")
	repo, err := w.repos.Repo(ctx, owner, name, github.ReadRepository)
	if err != nil {
		return "", err
	}
	var roots [2]string
	for i, sha := range []string{base, head} {
		commit, err := w.commits.get(ctx, repo, sha)
		if err != nil {
			return "", err
		}
		roots[i] = commit.Tree
	}
	for _, p := range paths {
		before, found, err := w.treeEntry(ctx, repo, roots[0], p)
		if err != nil {
			return "", err
		}
		after, still, err := w.treeEntry(ctx, repo, roots[1], p)
		if err != nil {
			return "", err
		}
		if !found || !still || before != after {
			return p, nil
		}
	}
	return "", nil
}

type treeObject struct {
	mode string
	sha  string
}

func (w *Writer) treeEntry(ctx context.Context, repo *github.Repo, root, p string) (treeObject, bool, error) {
	object := treeObject{sha: root}
	tree := true
	for name := range strings.SplitSeq(p, "/") {
		if !tree {
			return treeObject{}, false, nil
		}
		entries, err := w.trees.get(ctx, repo, object.sha)
		if err != nil {
			return treeObject{}, false, err
		}
		found := false
		for _, e := range entries {
			if e.Path == name {
				object, tree, found = treeObject{mode: e.Mode, sha: e.SHA}, e.Type == github.TreeTypeTree, true
				break
			}
		}
		if !found {
			return treeObject{}, false, nil
		}
	}
	return object, true, nil
}
