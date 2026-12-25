package gitops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const fileMode = "100644"

var unpinnedDigest = core.Digest("sha256:" + strings.Repeat("0", 64))

type File struct {
	Path    string
	Content []byte
}

func (w *Writer) PinnedAt(ctx context.Context, t Target, ref string) (Pinned, error) {
	if err := t.Validate(); err != nil {
		return Pinned{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	repo, err := w.repos.Repo(ctx, t.Owner, t.Repo, github.WriteGitOps)
	if err != nil {
		return Pinned{}, err
	}
	file, current, err := w.load(ctx, repo, t, ref)
	if err != nil {
		return Pinned{}, fmt.Errorf("read pin of %s at %s: %w", t.App, ref, err)
	}
	return Pinned{Digest: t.digestOf(current.value), Value: current.value, File: file.Path}, nil
}

type PinEdit struct {
	Target Target
	Digest core.Digest
}

func (w *Writer) PinFilesAt(ctx context.Context, ref string, edits []PinEdit) ([]File, error) {
	var files []File
	index := map[string]int{}
	for _, e := range edits {
		t := e.Target
		if err := t.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
		if _, err := core.ParseDigest(string(e.Digest)); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
		}
		repo, err := w.repos.Repo(ctx, t.Owner, t.Repo, github.WriteGitOps)
		if err != nil {
			return nil, err
		}
		file, _, err := w.load(ctx, repo, t, ref)
		if err != nil {
			return nil, fmt.Errorf("read pin of %s at %s: %w", t.App, ref, err)
		}
		i, seen := index[file.Path]
		if !seen {
			i = len(files)
			index[file.Path] = i
			files = append(files, File{Path: file.Path, Content: file.Content})
		}
		current, err := readPin(t, files[i].Content)
		if err != nil {
			return nil, fmt.Errorf("pin %s in %s at %s: %w", t.App, file.Path, ref, err)
		}
		desired := pinState{value: t.desiredValue(e.Digest)}
		if current == desired {
			continue
		}
		edited, err := writePin(t, files[i].Content, desired)
		if err != nil {
			return nil, fmt.Errorf("pin %s in %s at %s: %w", t.App, file.Path, ref, err)
		}
		files[i].Content = edited
	}
	return files, nil
}

func (t Target) PinFiles() []string {
	return t.candidateFiles()
}

func UnpinnedID(content []byte, targets ...Target) (string, bool) {
	unpinned := content
	for _, t := range targets {
		current, err := readPin(t, unpinned)
		if errors.Is(err, ErrPinNotFound) {
			continue
		}
		if err != nil {
			return "", false
		}
		if placeholder := (pinState{value: t.desiredValue(unpinnedDigest)}); current.value != "" && current != placeholder {
			if unpinned, err = writePin(t, unpinned, placeholder); err != nil {
				return "", false
			}
		}
	}
	sum := sha256.Sum256(append([]byte("unpinned\x00"), unpinned...))
	return hex.EncodeToString(sum[:])[:40], true
}

func overlayEntries(files []File) []github.TreeEntry {
	entries := make([]github.TreeEntry, 0, len(files))
	for _, f := range files {
		entries = append(entries, github.TreeEntry{Path: f.Path, Mode: fileMode, Type: github.TreeTypeBlob, Content: f.Content})
	}
	return entries
}

func (w *Writer) ReadBlob(ctx context.Context, b DeployBranch, sha string) ([]byte, error) {
	repo, err := w.deployRepo(ctx, b)
	if err != nil {
		return nil, err
	}
	return repo.Blob(ctx, sha)
}

func (t Target) PinKey() string {
	parts := []string{strings.ToLower(t.Owner + "/" + t.Repo), t.Branch, t.Dir, t.ImageRepository}
	switch {
	case t.Kustomize != nil:
		parts = append(parts, "kustomize", t.Kustomize.Name)
	case t.YAML != nil:
		parts = append(parts, "yaml", t.YAML.File, strings.Join(t.YAML.Path, "."), string(t.YAML.Format))
	}
	return strings.Join(parts, "\x00")
}

func (w *Writer) LastPin(ctx context.Context, t Target) (Trailers, bool, error) {
	repo, err := w.repos.Repo(ctx, t.Owner, t.Repo, github.WriteGitOps)
	if err != nil {
		return Trailers{}, false, err
	}
	file, _, err := w.load(ctx, repo, t, t.Branch)
	if err != nil {
		return Trailers{}, false, err
	}
	commits, err := repo.ListCommits(ctx, t.Branch, file.Path, historyDepth)
	if err != nil {
		return Trailers{}, false, err
	}
	for _, c := range commits {
		if tr := ParseMessage(c.Message); tr.Digest != "" && strings.EqualFold(tr.Image, t.ImageRepository) {
			return tr, true, nil
		}
	}
	return Trailers{}, false, nil
}
