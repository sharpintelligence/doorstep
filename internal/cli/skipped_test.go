package cli

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

const skippedListJSON = `{"items":[` +
	`{"commit":{"repository":"acme/blog","sha":"` + cliBadSHA + `"},"reason":"only ignored paths changed since aaaaaaaaaaaa (2 files)","pushed_by":"octocat","skipped_at":"2026-11-23T12:05:00Z"},` +
	`{"commit":{"repository":"acme/blog","sha":"` + goodGitOpsSHA + `"},"reason":"docs\u001b[31m only","skipped_at":"2026-11-23T12:00:00Z"}]}`

func TestDeploymentsSkipped(t *testing.T) {
	t.Parallel()

	const table = "COMMIT        PUSHED BY  SKIPPED               REASON\n" +
		"cccccccccccc  octocat    2026-11-23T12:05:00Z  only ignored paths changed since aaaaaaaaaaaa (2 files)\n" +
		"dddddddddddd  -          2026-11-23T12:00:00Z  docs [31m only\n"

	tests := []struct {
		name       string
		args       []string
		body       string
		wantQuery  url.Values
		wantStdout string
	}{
		{name: "table", args: []string{"deployments", "blog", "--skipped"}, body: skippedListJSON, wantQuery: url.Values{"limit": {"50"}}, wantStdout: table},
		{name: "limit", args: []string{"deployments", "blog", "--skipped", "--limit", "5"}, body: `{"items":[]}`, wantQuery: url.Values{"limit": {"5"}}, wantStdout: "no skipped commits found for blog\n"},
		{name: "json", args: []string{"deployments", "blog", "--skipped", "-o", "json"}, body: `{"items":[]}`, wantQuery: url.Values{"limit": {"50"}}, wantStdout: "{\n  \"items\": []\n}\n"},
		{name: "cursor", args: []string{"deployments", "blog", "--skipped", "--cursor", "2026-11-23T12:00:00Z"}, body: `{"items":[]}`, wantQuery: url.Values{"limit": {"50"}, "cursor": {"2026-11-23T12:00:00Z"}}, wantStdout: "no skipped commits found for blog\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeAPI{status: http.StatusOK, body: tt.body}
			srv := httptest.NewServer(fake)
			defer srv.Close()

			code, stdout, stderr := runCLI(t, tt.args, map[string]string{EnvServerURL: srv.URL, EnvToken: "tok-123"})
			if code != 0 {
				t.Fatalf("exit code = %d, stderr %q", code, stderr)
			}
			if stdout != tt.wantStdout {
				t.Errorf("stdout =\n%s\nwant\n%s", stdout, tt.wantStdout)
			}
			if stderr != "" {
				t.Errorf("stderr = %q, want empty", stderr)
			}
			req := fake.only(t)
			if req.method != http.MethodGet || req.path != "/api/v1/apps/blog/skipped" {
				t.Errorf("request = %s %s, want GET /api/v1/apps/blog/skipped", req.method, req.path)
			}
			gotQuery, err := url.ParseQuery(req.query)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotQuery, tt.wantQuery) {
				t.Errorf("query = %v, want %v", gotQuery, tt.wantQuery)
			}
		})
	}
}

func TestDeploymentsSkippedRejectsDeploymentFilters(t *testing.T) {
	t.Parallel()

	for _, extra := range [][]string{
		{"--environment", "prod"},
		{"--state", "queued"},
		{"--kind", "deploy"},
		{"--commit", cliBadSHA},
		{"--digest", cliGoodDigest},
	} {
		t.Run(extra[0], func(t *testing.T) {
			t.Parallel()
			fake := &fakeAPI{status: http.StatusOK, body: `{}`}
			srv := httptest.NewServer(fake)
			defer srv.Close()

			args := append([]string{"deployments", "blog", "--skipped"}, extra...)
			code, _, stderr := runCLI(t, args, map[string]string{EnvServerURL: srv.URL})
			if code != 1 || !strings.Contains(stderr, extra[0]+": cannot be combined with --skipped") {
				t.Errorf("exit code = %d, stderr %q", code, stderr)
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if len(fake.requests) != 0 {
				t.Errorf("server got %d requests, want none", len(fake.requests))
			}
		})
	}
}

func TestDeploymentsSkippedPointsAtTheNextPage(t *testing.T) {
	t.Parallel()

	fake := &fakeAPI{status: http.StatusOK, body: `{"items":[],"next_cursor":"2026-11-23T12:00:00Z"}`}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	code, _, stderr := runCLI(t, []string{"deployments", "blog", "--skipped"}, map[string]string{EnvServerURL: srv.URL})
	if code != 0 || stderr != "more skipped commits: rerun with --cursor 2026-11-23T12:00:00Z\n" {
		t.Errorf("exit code = %d, stderr %q", code, stderr)
	}
}
