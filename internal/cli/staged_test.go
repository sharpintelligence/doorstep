package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sharpintelligence/doorstep/internal/argocd/argocdtest"
	"github.com/sharpintelligence/doorstep/internal/config"
)

func TestRunServeStaged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		env  map[string]string
	}{
		{name: "flag", args: []string{"--staged"}},
		{name: "environment", env: map[string]string{config.EnvStaged: "true"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newEngineFixture(t)
			args := append([]string{"serve", "--listen-addr", "127.0.0.1:0", "--metrics-listen-addr", "127.0.0.1:0", "--shutdown-delay", "0s", "--config", writeConfig(t, f.config(oneAppConfig))}, tt.args...)
			args, env := withDatabase(t, databaseURLEnv, args, f.env(tt.env))
			var stdout bytes.Buffer
			var stderr lockedBuffer
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan int, 1)
			go func() { done <- Run(ctx, args, &stdout, &stderr, envFrom(env)) }()

			addr := waitForListening(t, &stderr, done)
			if code, _ := get(t, "http://"+addr+"/healthz"); code != http.StatusOK {
				t.Errorf("GET /healthz = %d, want 200", code)
			}
			if code, _ := get(t, "http://"+addr+"/api/v1/apps/blog/queue"); code != http.StatusUnauthorized {
				t.Errorf("GET /api/v1/apps/blog/queue = %d, want 401: reads stay served", code)
			}
			for _, tc := range []struct{ method, path string }{
				{http.MethodPost, "/api/v1/apps/blog/deploys"},
				{http.MethodPut, "/api/v1/locks/blog"},
				{http.MethodDelete, "/api/v1/locks/blog"},
				{http.MethodPost, "/apps/blog/rollback"},
				{http.MethodPost, "/webhooks/github"},
			} {
				req, err := http.NewRequestWithContext(t.Context(), tc.method, "http://"+addr+tc.path, http.NoBody)
				if err != nil {
					t.Fatalf("NewRequest: %v", err)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("%s %s: %v", tc.method, tc.path, err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusForbidden {
					t.Errorf("%s %s = %d, want 403", tc.method, tc.path, resp.StatusCode)
				}
				if strings.HasPrefix(tc.path, "/api/v1/") && !strings.Contains(string(body), `"code":"staged_read_only"`) {
					t.Errorf("%s %s body = %q, want the API error shape", tc.method, tc.path, body)
				}
			}
			time.Sleep(300 * time.Millisecond)

			pool, err := pgxpool.New(t.Context(), env[config.EnvDatabaseURL])
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			defer pool.Close()
			var claimed bool
			if err := pool.QueryRow(t.Context(), `SELECT next_sweep_at > now() FROM staging_sweep_state`).Scan(&claimed); err != nil {
				t.Fatalf("read staging_sweep_state: %v", err)
			}
			if claimed {
				t.Error("staging_sweep_state was claimed: the staging sweep ran")
			}

			cancel()
			if code := <-done; code != 0 {
				t.Errorf("exit code = %d, stderr %q", code, stderr.String())
			}
			logs := stderr.String()
			if !strings.Contains(logs, "staged mode") {
				t.Errorf("logs missing the staged mode notice: %s", logs)
			}
			for _, started := range []string{"github app configured", "engine started", "engine idle", "github intake"} {
				if strings.Contains(logs, started) {
					t.Errorf("staged mode logged %q: %s", started, logs)
				}
			}
			if n := f.github.TokenCalls() + f.github.LookupCalls() + f.github.BranchCalls(); n != 0 {
				t.Errorf("GitHub calls = %d, want 0", n)
			}
			if n := f.argo.Requests(argocdtest.Get) + f.argo.Requests(argocdtest.Watch); n != 0 {
				t.Errorf("Argo CD requests = %d, want 0", n)
			}
		})
	}
}

func TestResolveServeConfigStagedIgnoresWebhookSecretWithoutApp(t *testing.T) {
	t.Parallel()

	env := envFrom(map[string]string{config.EnvDatabaseURL: "postgres://doorstep@localhost/doorstep", config.EnvGitHubWebhookSecret: "s3cret"})
	if _, _, err := resolveServeConfig(func(string) bool { return false }, config.Config{}, "", env); err == nil {
		t.Fatal("a webhook secret without the GitHub App is accepted outside staged mode")
	}
	env = envFrom(map[string]string{config.EnvDatabaseURL: "postgres://doorstep@localhost/doorstep", config.EnvGitHubWebhookSecret: "s3cret", config.EnvStaged: "true"})
	if _, _, err := resolveServeConfig(func(string) bool { return false }, config.Config{}, "", env); err != nil {
		t.Fatalf("staged mode rejects a webhook secret without the GitHub App: %v", err)
	}
}
