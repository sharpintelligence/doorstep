package auth

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	hashFilePrefix   = "sha256:"
	maxHashFileBytes = 128
)

var (
	ErrTokenNameConfigured = errors.New("token name is declared in the configuration")

	errHashFileMissing   = errors.New("file does not exist")
	errHashFileMalformed = errors.New("must hold sha256: followed by 64 lowercase hex digits")
)

type ConfiguredToken struct {
	Name       string
	Role       core.Role
	SHA256File string
}

type ConfiguredTokenStatus struct {
	ConfiguredToken
	Valid bool
}

type configuredToken struct {
	ConfiguredToken
	mu       sync.Mutex
	lastErr  string
	reported bool
}

func newConfiguredTokens(in []ConfiguredToken) []*configuredToken {
	out := make([]*configuredToken, 0, len(in))
	for _, c := range in {
		out = append(out, &configuredToken{ConfiguredToken: c})
	}
	return out
}

func (t *Tokens) configuredNamed(name string) *configuredToken {
	for _, c := range t.configured {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func (t *Tokens) IsConfigured(name string) bool {
	return t.configuredNamed(name) != nil
}

func (t *Tokens) Configured(ctx context.Context) []ConfiguredTokenStatus {
	out := make([]ConfiguredTokenStatus, 0, len(t.configured))
	for _, c := range t.configured {
		_, ok := t.configuredHash(ctx, c)
		out = append(out, ConfiguredTokenStatus{ConfiguredToken: c.ConfiguredToken, Valid: ok})
	}
	return out
}

func (t *Tokens) authenticateConfigured(ctx context.Context, hash [32]byte) (Principal, bool) {
	var match *configuredToken
	for _, c := range t.configured {
		want, ok := t.configuredHash(ctx, c)
		if ok && subtle.ConstantTimeCompare(want[:], hash[:]) == 1 && match == nil {
			match = c
		}
	}
	if match == nil {
		return Principal{}, false
	}
	return Principal{
		Actor:  core.Actor{Kind: core.ActorToken, ID: match.Name, Name: match.Name},
		Role:   match.Role,
		Method: MethodToken,
	}, true
}

func (t *Tokens) configuredHash(ctx context.Context, c *configuredToken) ([32]byte, bool) {
	hash, err := readHashFile(c.SHA256File)
	c.mu.Lock()
	defer c.mu.Unlock()
	state := ""
	if err != nil {
		state = err.Error()
	}
	if c.reported && state == c.lastErr {
		return hash, err == nil
	}
	c.reported, c.lastErr = true, state
	attrs := []any{slog.String("token", c.Name), slog.String("file", c.SHA256File)}
	switch {
	case err == nil:
		t.logger.DebugContext(ctx, "configured api token hash file loaded", attrs...)
	case errors.Is(err, errHashFileMissing):
		t.logger.DebugContext(ctx, "configured api token disabled: its hash file does not exist", attrs...)
	default:
		t.logger.WarnContext(ctx, "configured api token disabled: its hash file is unusable", append(attrs, slog.String("error", state))...)
	}
	return hash, err == nil
}

func readHashFile(path string) ([32]byte, error) {
	var hash [32]byte
	f, err := os.Open(filepath.Clean(path))
	if errors.Is(err, fs.ErrNotExist) {
		return hash, errHashFileMissing
	}
	if err != nil {
		return hash, fmt.Errorf("open: %w", unwrapPathError(err))
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxHashFileBytes))
	if err != nil {
		return hash, fmt.Errorf("read: %w", unwrapPathError(err))
	}
	digest, ok := strings.CutPrefix(strings.TrimSuffix(string(data), "\n"), hashFilePrefix)
	if !ok || len(digest) != hex.EncodedLen(len(hash)) || strings.ContainsFunc(digest, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	}) {
		return hash, errHashFileMalformed
	}
	if _, err := hex.Decode(hash[:], []byte(digest)); err != nil {
		return hash, errHashFileMalformed
	}
	return hash, nil
}

func unwrapPathError(err error) error {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return pathErr.Err
	}
	return err
}
