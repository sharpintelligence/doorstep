package promote

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

const unpinnedCacheSize = 256

type Image struct {
	Repository     string
	Paths          []string
	Targets        []gitops.Target
	Shared         bool
	ResolveTimeout time.Duration
}

type ImageSource interface {
	ReadBlob(ctx context.Context, b gitops.DeployBranch, sha string) ([]byte, error)
	PinnedAt(ctx context.Context, t gitops.Target, ref string) (gitops.Pinned, error)
	PathCommits(ctx context.Context, repository, ref, path string, limit int) ([]github.CommitInfo, error)
}

type Build struct {
	Image   Image
	Tag     string
	Carried core.Digest
}

func (a App) pinTargets(path string) []gitops.Target {
	var targets []gitops.Target
	for _, img := range a.Images {
		for _, t := range img.Targets {
			if slices.Contains(t.PinFiles(), path) {
				targets = append(targets, t)
			}
		}
	}
	return targets
}

type unpinnedCache struct {
	mu      sync.Mutex
	entries map[string]string
}

func (s *Service) unpinned(ctx context.Context, app App, targets []gitops.Target, blob string) (string, error) {
	var b strings.Builder
	b.WriteString(blob)
	for _, t := range targets {
		b.WriteString("\x00" + t.PinKey())
	}
	key := b.String()
	s.unpinnedIDs.mu.Lock()
	id, ok := s.unpinnedIDs.entries[key]
	s.unpinnedIDs.mu.Unlock()
	if ok {
		return id, nil
	}
	if s.images == nil {
		return "", errors.New("promote: no image source to read pin files from")
	}
	content, err := s.images.ReadBlob(ctx, app.Branch, blob)
	if err != nil {
		return "", err
	}
	id, ok = gitops.UnpinnedID(content, targets...)
	if !ok {
		id = blob
	}
	s.unpinnedIDs.mu.Lock()
	defer s.unpinnedIDs.mu.Unlock()
	if len(s.unpinnedIDs.entries) >= unpinnedCacheSize {
		clear(s.unpinnedIDs.entries)
	}
	s.unpinnedIDs.entries[key] = id
	return id, nil
}

func (s *Service) Builds(ctx context.Context, t core.Target, sha string) ([]Build, error) {
	app, ok := s.apps[t]
	if !ok {
		return nil, fmt.Errorf("promote: %s is not a promoted app", t)
	}
	if len(app.Images) == 0 {
		return nil, nil
	}
	if s.images == nil || s.trees == nil {
		return nil, errors.New("promote: no image source to resolve images from")
	}
	head, err := s.branches.Head(ctx, app.Branch)
	if err != nil {
		return nil, err
	}
	commit, err := s.trees.ReadCommit(ctx, app.Branch, sha)
	if err != nil {
		return nil, err
	}
	builds := make([]Build, 0, len(app.Images))
	for _, img := range app.Images {
		build, err := s.build(ctx, app, img, head, commit.Tree, sha)
		if err != nil {
			return nil, fmt.Errorf("image %s: %w", img.Repository, err)
		}
		builds = append(builds, build)
	}
	return builds, nil
}

func (s *Service) build(ctx context.Context, app App, img Image, head gitops.DeployHead, tree, sha string) (Build, error) {
	running, err := s.pathContent(ctx, app, head.Tree, img.Paths)
	if err != nil {
		return Build{}, err
	}
	candidate, err := s.pathContent(ctx, app, tree, img.Paths)
	if err != nil {
		return Build{}, err
	}
	if maps.Equal(running, candidate) {
		digest, err := s.agreedDigest(ctx, img, head.SHA)
		if err != nil {
			return Build{}, err
		}
		if digest != "" {
			return Build{Image: img, Carried: digest}, nil
		}
	}
	tag, err := s.lastChange(ctx, app, img, sha)
	if err != nil {
		return Build{}, err
	}
	return Build{Image: img, Tag: tag}, nil
}

func (s *Service) pathContent(ctx context.Context, app App, root string, paths []string) (core.Content, error) {
	content := core.Content{}
	for _, p := range paths {
		entry, found, err := s.lookup(ctx, app, root, p)
		if err != nil {
			return nil, err
		}
		if found {
			if err := s.collectRaw(ctx, app, entry, p, content); err != nil {
				return nil, err
			}
		}
	}
	return content, nil
}

func (s *Service) collectRaw(ctx context.Context, app App, entry github.TreeEntry, p string, content core.Content) error {
	switch entry.Type {
	case github.TreeTypeTree:
		entries, err := s.trees.ReadTree(ctx, app.Branch, entry.SHA)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := s.collectRaw(ctx, app, e, p+"/"+e.Path, content); err != nil {
				return err
			}
		}
	case github.TreeTypeBlob:
		if len(content) >= maxContentFiles {
			return ErrTooManyFiles
		}
		content[p] = entry.SHA
	}
	return nil
}

func (s *Service) lastChange(ctx context.Context, app App, img Image, sha string) (string, error) {
	var newest string
	for _, p := range img.Paths {
		commits, err := s.images.PathCommits(ctx, app.Branch.Repository, sha, p, 1)
		if err != nil {
			return "", err
		}
		if len(commits) == 0 || commits[0].SHA == newest {
			continue
		}
		if newest == "" {
			newest = commits[0].SHA
			continue
		}
		later, err := s.git.Contains(ctx, app.Branch.Repository, newest, commits[0].SHA)
		if err != nil {
			return "", err
		}
		if later {
			newest = commits[0].SHA
		}
	}
	return newest, nil
}

func (s *Service) PromotedDigest(ctx context.Context, t core.Target, img Image, sha string) (core.Digest, bool, error) {
	app, ok := s.apps[t]
	if !ok || s.images == nil {
		return "", false, fmt.Errorf("promote: %s is not a promoted app with images", t)
	}
	head, err := s.branches.Head(ctx, app.Branch)
	if err != nil {
		return "", false, err
	}
	entries, _, err := s.readLog(ctx, app, head.SHA)
	if err != nil {
		return "", false, err
	}
	for _, e := range entries {
		if !e.promotion || e.carries != sha {
			continue
		}
		digest, err := s.agreedDigest(ctx, img, e.commit.SHA)
		return digest, digest != "", err
	}
	return "", false, nil
}

func (s *Service) agreedDigest(ctx context.Context, img Image, ref string) (core.Digest, error) {
	var agreed core.Digest
	for _, t := range img.Targets {
		pinned, err := s.images.PinnedAt(ctx, t, ref)
		if errors.Is(err, gitops.ErrPinNotFound) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if pinned.Digest == "" || agreed != "" && pinned.Digest != agreed {
			return "", nil
		}
		agreed = pinned.Digest
	}
	return agreed, nil
}
