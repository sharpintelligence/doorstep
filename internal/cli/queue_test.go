package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const queueJSON = `{"app":"blog","depth":2,"entries":[` +
	`{"position":1,"deployment_id":7,"deployment_number":4,"environment":"prod","kind":"deploy","state":"syncing","priority":"normal","commit_sha":"` + cliBadSHA + `",` +
	`"source":"webhook","requested_by":"octocat","enqueued_at":"2026-11-23T12:00:00Z","in_flight":true},` +
	`{"position":1,"deployment_id":8,"deployment_number":2,"environment":"staging","kind":"deploy","state":"queued","priority":"urgent","commit_sha":"` + cliBadSHA + `",` +
	`"source":"manual","requested_by":"user:alice","enqueued_at":"2026-11-23T12:01:00Z","in_flight":false,` +
	`"waiting_for":{"reason":"app_locked","app":"blog","owner":"bob","lock_reason":"release\u001b[31m","message":"waiting for the lock on blog held by bob: release\u001b[31m"}},` +
	`{"position":2,"deployment_id":9,"deployment_number":3,"environment":"staging","kind":"rollback","state":"queued","priority":"rollback","commit_sha":"` + cliBadSHA + `",` +
	`"source":"rollback","enqueued_at":"2026-11-23T12:02:00Z","in_flight":false}]}`

func TestQueueCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		args       []string
		body       string
		wantStdout string
	}{
		{
			name: "table",
			args: []string{"queue", "blog"},
			body: queueJSON,
			wantStdout: "POS  NUMBER  ENVIRONMENT  KIND      STATE                PRIORITY  COMMIT        BY          ENQUEUED              WAITING FOR\n" +
				"1    #4      prod         deploy    syncing (in flight)  normal    cccccccccccc  octocat     2026-11-23T12:00:00Z  -\n" +
				"1    #2      staging      deploy    queued               urgent    cccccccccccc  user:alice  2026-11-23T12:01:00Z  waiting for the lock on blog held by bob: release [31m\n" +
				"2    #3      staging      rollback  queued               rollback  cccccccccccc  -           2026-11-23T12:02:00Z  -\n",
		},
		{
			name:       "empty",
			args:       []string{"queue", "blog"},
			body:       `{"app":"blog","depth":0,"entries":[]}`,
			wantStdout: "nothing queued for blog\n",
		},
		{
			name:       "json passthrough",
			args:       []string{"queue", "blog", "-o", "json"},
			body:       `{"app":"blog","depth":0,"entries":[]}`,
			wantStdout: "{\n  \"app\": \"blog\",\n  \"depth\": 0,\n  \"entries\": []\n}\n",
		},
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
			req := fake.only(t)
			if req.method != http.MethodGet || req.path != "/api/v1/apps/blog/queue" || req.query != "" || req.auth != "Bearer tok-123" {
				t.Errorf("request = %+v, want GET /api/v1/apps/blog/queue", req)
			}
		})
	}
}

func TestQueueCommandRejectsBadInput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		args []string
		want string
	}{
		{[]string{"queue", "Bad_App"}, "app name"},
		{[]string{"queue", "blog", "-o", "yaml"}, "output"},
		{[]string{"queue"}, "accepts 1 arg"},
	}
	for _, tt := range tests {
		fake := &fakeAPI{status: http.StatusOK, body: `{}`}
		srv := httptest.NewServer(fake)
		code, _, stderr := runCLI(t, tt.args, map[string]string{EnvServerURL: srv.URL})
		srv.Close()
		if code == 0 || !strings.Contains(stderr, tt.want) {
			t.Errorf("%v = %d, stderr %q; want a failure mentioning %q", tt.args, code, stderr, tt.want)
		}
		if len(fake.requests) != 0 {
			t.Errorf("%v sent %d requests, want none", tt.args, len(fake.requests))
		}
	}
}

func TestDeploymentCommandShowsWhatAQueuedDeployWaitsFor(t *testing.T) {
	t.Parallel()

	body := strings.Replace(historyMinimalJSON, `"retries":[]`,
		`"retries":[],"waiting_for":{"reason":"gate_pending","gate":"window","message":"waiting for before gate window, retried at 2026-11-23T13:00:00Z"}`, 1)
	fake := &fakeAPI{status: http.StatusOK, body: body}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	code, stdout, stderr := runCLI(t, []string{"deployment", "blog", "2"}, map[string]string{EnvServerURL: srv.URL})
	if code != 0 {
		t.Fatalf("exit code = %d, stderr %q", code, stderr)
	}
	want := "deployment #2: deploy of blog queued\n" +
		"  waiting for:  waiting for before gate window, retried at 2026-11-23T13:00:00Z\n" +
		"  trigger:      merge\n" +
		"  created:      2026-11-23T12:00:00Z\n"
	if stdout != want {
		t.Errorf("stdout =\n%s\nwant\n%s", stdout, want)
	}
}
