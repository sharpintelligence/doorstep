package auth

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func hashFileContent(raw string) string {
	return fmt.Sprintf("sha256:%x\n", sha256.Sum256([]byte(raw)))
}

func writeHashFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

type configuredFixture struct {
	repo   *fakeRepo
	tokens *Tokens
	file   string
	logs   *syncBuffer
}

func newConfiguredFixture(t *testing.T, role core.Role) configuredFixture {
	t.Helper()
	file := filepath.Join(t.TempDir(), "reviewer.sha256")
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	repo := newFakeRepo()
	tokens := NewTokens(repo, logger, ConfiguredToken{Name: "reviewer", Role: role, SHA256File: file})
	return configuredFixture{repo: repo, tokens: tokens, file: file, logs: logs}
}

func TestConfiguredTokenAuthenticates(t *testing.T) {
	t.Parallel()

	for _, content := range []func(raw string) string{
		hashFileContent,
		func(raw string) string { return strings.TrimSuffix(hashFileContent(raw), "\n") },
	} {
		f := newConfiguredFixture(t, core.RoleViewer)
		raw, _ := newAPIToken()
		writeHashFile(t, f.file, content(raw))

		p, err := f.tokens.Authenticate(t.Context(), raw)
		want := Principal{Actor: core.Actor{Kind: core.ActorToken, ID: "reviewer", Name: "reviewer"}, Role: core.RoleViewer, Method: MethodToken}
		if err != nil || p != want {
			t.Errorf("Authenticate = %+v, %v, want %+v", p, err, want)
		}
		if state := f.repo.snapshot(); state.touched != 0 || len(state.audit) != 0 || len(state.tokens) != 0 {
			t.Errorf("a configured token wrote to the database: %+v", state)
		}
		other, _ := newAPIToken()
		if _, err := f.tokens.Authenticate(t.Context(), other); !errors.Is(err, ErrUnauthenticated) {
			t.Errorf("Authenticate(other) error = %v, want ErrUnauthenticated", err)
		}
	}
}

func TestConfiguredTokenFileProblemsDisableIt(t *testing.T) {
	t.Parallel()

	raw, _ := newAPIToken()
	good := hashFileContent(raw)
	tests := []struct {
		name    string
		content *string
		wantLog string
	}{
		{name: "missing", wantLog: "level=DEBUG"},
		{name: "empty", content: new(""), wantLog: "level=WARN"},
		{name: "no prefix", content: new(strings.TrimPrefix(good, "sha256:")), wantLog: "level=WARN"},
		{name: "uppercase", content: new(strings.ToUpper(good)), wantLog: "level=WARN"},
		{name: "short", content: new(good[:40] + "\n"), wantLog: "level=WARN"},
		{name: "two newlines", content: new(good + "\n"), wantLog: "level=WARN"},
		{name: "raw token", content: new(raw + "\n"), wantLog: "level=WARN"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newConfiguredFixture(t, core.RoleAdmin)
			if tt.content != nil {
				writeHashFile(t, f.file, *tt.content)
			}
			for range 3 {
				if _, err := f.tokens.Authenticate(t.Context(), raw); !errors.Is(err, ErrUnauthenticated) {
					t.Fatalf("Authenticate error = %v, want ErrUnauthenticated", err)
				}
			}
			if _, err := f.tokens.APITokenRole(t.Context(), "reviewer"); !errors.Is(err, core.ErrNotFound) {
				t.Errorf("APITokenRole error = %v, want ErrNotFound", err)
			}
			logs := f.logs.String()
			if strings.Count(logs, "\n") != 1 || !strings.Contains(logs, tt.wantLog) || !strings.Contains(logs, "token=reviewer") {
				t.Errorf("logs = %q, want one %s line", logs, tt.wantLog)
			}
			if tt.content != nil && len(*tt.content) > 8 && strings.Contains(logs, strings.TrimSpace(*tt.content)[8:]) {
				t.Errorf("logs show the file content: %q", logs)
			}
			if status := f.tokens.Configured(t.Context()); len(status) != 1 || status[0].Valid || status[0].Name != "reviewer" {
				t.Errorf("Configured = %+v", status)
			}
		})
	}
}

func TestConfiguredTokenFollowsItsFile(t *testing.T) {
	t.Parallel()

	f := newConfiguredFixture(t, core.RoleDeployer)
	first, _ := newAPIToken()
	second, _ := newAPIToken()

	if _, err := f.tokens.Authenticate(t.Context(), first); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("Authenticate before the file exists = %v", err)
	}
	writeHashFile(t, f.file, hashFileContent(first))
	if p, err := f.tokens.Authenticate(t.Context(), first); err != nil || p.Role != core.RoleDeployer {
		t.Fatalf("Authenticate(first) = %+v, %v", p, err)
	}
	if status := f.tokens.Configured(t.Context()); len(status) != 1 || !status[0].Valid || status[0].Role != core.RoleDeployer {
		t.Errorf("Configured = %+v", status)
	}

	writeHashFile(t, f.file, hashFileContent(second))
	if _, err := f.tokens.Authenticate(t.Context(), first); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("Authenticate(first) after rotation = %v, want ErrUnauthenticated", err)
	}
	if p, err := f.tokens.Authenticate(t.Context(), second); err != nil || p.Actor.ID != "reviewer" {
		t.Errorf("Authenticate(second) = %+v, %v", p, err)
	}

	if err := os.Remove(f.file); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tokens.Authenticate(t.Context(), second); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("Authenticate after removal = %v, want ErrUnauthenticated", err)
	}
}

func TestConfiguredTokenNamesTakePrecedence(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "reviewer.sha256")
	repo := newFakeRepo()
	dbRaw := mustCreateToken(t, NewTokens(repo, nil), "reviewer", core.RoleAdmin)
	mustCreateToken(t, NewTokens(repo, nil), "ci", core.RoleReporter)
	tokens := NewTokens(repo, nil, ConfiguredToken{Name: "reviewer", Role: core.RoleViewer, SHA256File: file})

	if _, err := tokens.Authenticate(t.Context(), dbRaw); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("database token with a configured name: Authenticate error = %v, want ErrUnauthenticated", err)
	}
	if _, err := tokens.APITokenRole(t.Context(), "reviewer"); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("APITokenRole(reviewer) without a hash file = %v, want ErrNotFound", err)
	}
	writeHashFile(t, file, hashFileContent(dbRaw))
	if p, err := tokens.Authenticate(t.Context(), dbRaw); err != nil || p.Role != core.RoleViewer {
		t.Errorf("Authenticate with the configured hash = %+v, %v, want the configured role", p, err)
	}
	if role, err := tokens.APITokenRole(t.Context(), "reviewer"); err != nil || role != core.RoleViewer {
		t.Errorf("APITokenRole(reviewer) = %q, %v, want viewer", role, err)
	}
	if role, err := tokens.APITokenRole(t.Context(), "ci"); err != nil || role != core.RoleReporter {
		t.Errorf("APITokenRole(ci) = %q, %v, want the database role", role, err)
	}
	if _, err := tokens.APITokenRole(t.Context(), "nobody"); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("APITokenRole(nobody) = %v, want ErrNotFound", err)
	}
	if repo.snapshot().touched != 0 {
		t.Error("a database token with a configured name was recorded as used")
	}

	before := len(repo.snapshot().tokens)
	_, _, err := tokens.Create(t.Context(), CreateTokenInput{Name: "reviewer", Role: core.RoleViewer, By: cliRoot})
	if !errors.Is(err, ErrTokenNameConfigured) {
		t.Errorf("Create(reviewer) error = %v, want ErrTokenNameConfigured", err)
	}
	if len(repo.snapshot().tokens) != before {
		t.Error("Create wrote a token with a configured name")
	}
}

func TestConfiguredTokenStoreFailure(t *testing.T) {
	t.Parallel()

	f := newConfiguredFixture(t, core.RoleViewer)
	raw, _ := newAPIToken()
	writeHashFile(t, f.file, hashFileContent(raw))
	errDown := errors.New("database down")
	f.repo.fail(errDown)
	if _, err := f.tokens.Authenticate(t.Context(), raw); !errors.Is(err, errDown) {
		t.Errorf("Authenticate error = %v, want the store error", err)
	}
	if role, err := f.tokens.APITokenRole(t.Context(), "reviewer"); err != nil || role != core.RoleViewer {
		t.Errorf("APITokenRole = %q, %v, want viewer without the database", role, err)
	}
}
