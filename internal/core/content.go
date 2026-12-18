package core

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
)

const contentVersionLength = 64

type Content map[string]string

func (c Content) Version() string {
	h := sha256.New()
	for _, path := range slices.Sorted(maps.Keys(c)) {
		h.Write([]byte(path))
		h.Write([]byte{0})
		h.Write([]byte(c[path]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func ValidateContentVersion(v string) error {
	if !isLowerHex(v, contentVersionLength) {
		return fmt.Errorf("content version %q must be %d lowercase hex characters", v, contentVersionLength)
	}
	return nil
}

type BlockFile struct {
	Path string `json:"path"`
	Blob string `json:"blob,omitempty"`
}

func (f BlockFile) Validate() error {
	var errs []error
	if f.Path == "" || strings.HasPrefix(f.Path, "/") || strings.ContainsFunc(f.Path, unicode.IsControl) {
		errs = append(errs, fmt.Errorf("block file path %q is not a repository path", f.Path))
	}
	if f.Blob != "" && !isLowerHex(f.Blob, commitSHALength) {
		errs = append(errs, fmt.Errorf("block file %s: blob %q must be %d lowercase hex characters", f.Path, f.Blob, commitSHALength))
	}
	return errors.Join(errs...)
}

func ContentChange(kept, blocked Content) []BlockFile {
	var files []BlockFile
	for path := range unionPaths(kept, blocked) {
		if kept[path] != blocked[path] {
			files = append(files, BlockFile{Path: path, Blob: blocked[path]})
		}
	}
	slices.SortFunc(files, func(a, b BlockFile) int { return strings.Compare(a.Path, b.Path) })
	return files
}

func unionPaths(a, b Content) map[string]struct{} {
	out := make(map[string]struct{}, len(a)+len(b))
	for path := range a {
		out[path] = struct{}{}
	}
	for path := range b {
		out[path] = struct{}{}
	}
	return out
}

func (b Block) Holds(c Content) bool {
	return b.HoldsWith(func(path string) string { return c[path] })
}

func (b Block) HoldsWith(blob func(path string) string) bool {
	if len(b.Files) == 0 {
		return false
	}
	for _, f := range b.Files {
		if blob(f.Path) != f.Blob {
			return false
		}
	}
	return true
}

func BlockFilePaths(files []BlockFile) []string {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	return paths
}
