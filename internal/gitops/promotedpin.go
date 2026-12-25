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

func (w *Writer) PinFileAt(ctx context.Context, t Target, ref string, digest core.Digest) (File, error) {
	if err := t.Validate(); err != nil {
		return File{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if _, err := core.ParseDigest(string(digest)); err != nil {
		return File{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	repo, err := w.repos.Repo(ctx, t.Owner, t.Repo, github.WriteGitOps)
	if err != nil {
		return File{}, err
	}
	file, current, err := w.load(ctx, repo, t, ref)
	if err != nil {
		return File{}, fmt.Errorf("read pin of %s at %s: %w", t.App, ref, err)
	}
	desired := pinState{value: t.desiredValue(digest)}
	if current == desired {
		return File{Path: file.Path, Content: file.Content}, nil
	}
	edited, err := writePin(t, file.Content, desired)
	if err != nil {
		return File{}, fmt.Errorf("pin %s in %s at %s: %w", t.App, file.Path, ref, err)
	}
	return File{Path: file.Path, Content: edited}, nil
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
