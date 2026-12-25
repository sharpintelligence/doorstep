package promote

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

const maxContentFiles = 10000

var ErrTooManyFiles = fmt.Errorf("the app's paths hold more than %d files, too many to compare versions; narrow promote.paths", maxContentFiles)

type Trees interface {
	ReadCommit(ctx context.Context, b gitops.DeployBranch, sha string) (github.GitCommit, error)
	ReadTree(ctx context.Context, b gitops.DeployBranch, sha string) ([]github.TreeEntry, error)
}

func (s *Service) Promoted(t core.Target) bool {
	_, ok := s.apps[t]
	return ok
}

func (s *Service) Carried(ctx context.Context, t core.Target) (core.Commit, error) {
	baseline, err := s.Baseline(ctx, t)
	if err != nil {
		return core.Commit{}, err
	}
	if baseline.Head.SHA == "" {
		return core.Commit{}, fmt.Errorf("%w: %s has no deploy branch yet", gitops.ErrNoDeployBranch, t)
	}
	return baseline.Carries(), nil
}

func (s *Service) Content(ctx context.Context, t core.Target, sha string) (core.Content, error) {
	app, ok := s.apps[t]
	if !ok {
		return nil, fmt.Errorf("promote: %s is not a promoted app", t)
	}
	if s.trees == nil {
		return nil, errors.New("promote: no git trees to read content from")
	}
	commit, err := s.trees.ReadCommit(ctx, app.Branch, sha)
	if err != nil {
		return nil, err
	}
	return s.treeContent(ctx, app, commit.Tree)
}

func (s *Service) treeContent(ctx context.Context, app App, root string) (core.Content, error) {
	content := core.Content{}
	for _, p := range app.Paths {
		entry, found, err := s.lookup(ctx, app, root, p)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if err := s.collect(ctx, app, entry, p, content); err != nil {
			return nil, err
		}
	}
	return content, nil
}

func (s *Service) lookup(ctx context.Context, app App, root, p string) (github.TreeEntry, bool, error) {
	entry := github.TreeEntry{Type: github.TreeTypeTree, SHA: root}
	for name := range strings.SplitSeq(p, "/") {
		if entry.Type != github.TreeTypeTree {
			return github.TreeEntry{}, false, nil
		}
		entries, err := s.trees.ReadTree(ctx, app.Branch, entry.SHA)
		if err != nil {
			return github.TreeEntry{}, false, err
		}
		found := false
		for _, e := range entries {
			if e.Path == name {
				entry, found = e, true
				break
			}
		}
		if !found {
			return github.TreeEntry{}, false, nil
		}
	}
	return entry, true, nil
}

func (s *Service) collect(ctx context.Context, app App, entry github.TreeEntry, p string, content core.Content) error {
	switch entry.Type {
	case github.TreeTypeTree:
		entries, err := s.trees.ReadTree(ctx, app.Branch, entry.SHA)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := s.collect(ctx, app, e, p+"/"+e.Path, content); err != nil {
				return err
			}
		}
	case github.TreeTypeBlob:
		if !app.Counts(p) {
			return nil
		}
		if len(content) >= maxContentFiles {
			return ErrTooManyFiles
		}
		content[p] = entry.SHA
		if targets := app.pinTargets(p); len(targets) > 0 {
			id, err := s.unpinned(ctx, app, targets, entry.SHA)
			if err != nil {
				return err
			}
			content[p] = id
		}
	}
	return nil
}
