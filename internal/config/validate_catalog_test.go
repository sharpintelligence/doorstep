package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func validCatalog() Catalog {
	return File{
		Notifications: []Notification{
			{Name: "ops", Type: NotifySlack, WebhookURLEnv: "SLACK_WEBHOOK_URL"},
			{Name: "hook", Type: NotifyWebhook, URL: "https://hooks.example.com/doorstep", SecretFile: "/etc/doorstep/hook-secret"},
		},
		Apps: []App{
			{
				Name:   "blog",
				Source: Source{Repo: "example-user/blog", RequiredChecks: []string{"test"}},
				Image:  Image{Repository: "ghcr.io/example-user/blog"},
				GitOps: GitOps{Repo: "example-user/homelab", Path: "apps/blog"},
				Notify: []string{"ops"},
			},
			{
				Name:   "api",
				Source: Source{Repo: "example-org/api"},
				Image:  Image{Repository: "registry.example.com:5000/team/api"},
				GitOps: GitOps{Repo: "example-org/platform", Branch: "deploy", Path: "charts/api"},
				Pin:    Pin{YAML: &YAMLPin{File: "values.yaml", Path: "image.digest"}},
				Deploy: Deploy{Mode: DeployPullRequest},
				Gates: Gates{After: []Gate{
					{Type: GateHealth},
					{Type: GateSoak, Duration: Duration(10 * time.Minute)},
				}},
				Notify: []string{"ops", "hook"},
			},
		},
	}.Catalog()
}

func withHeaders(headers ...Header) func(*Catalog) {
	return func(c *Catalog) { c.Notifications[1].Headers = headers }
}

func scheduleGate() Gate {
	return Gate{
		Type:     GateSchedule,
		Name:     "windows",
		Timezone: "Europe/London",
		Windows: []Window{
			{Effect: WindowAllow, Cron: "0 9 * * 1-5", Duration: Duration(8 * time.Hour), Name: "business hours", Timezone: "Europe/London"},
			{Effect: WindowDeny, Cron: "0 0 24 12 *", Duration: Duration(48 * time.Hour), Timezone: "America/New_York"},
		},
	}
}

func backupGate() Gate {
	return Gate{
		Type:    GateBackup,
		Name:    "backup",
		Timeout: durPtr(30 * time.Minute),
		When:    GateWhenMigration,
		Webhook: &GateWebhook{URL: "https://backup.example.com/hooks/doorstep", SecretEnv: "BACKUP_SECRET"},
	}
}

func withBackup(mutate func(*Gate)) func(*Catalog) {
	return func(c *Catalog) {
		g := backupGate()
		mutate(&g)
		c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
	}
}

func jobGate() Gate {
	return Gate{Type: GateJob, Name: "smoke", Timeout: durPtr(10 * time.Minute), Job: &JobGate{Namespace: "blog", Name: "smoke-test"}}
}

func TestCatalogValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*Catalog)
		wantErr []string
	}{
		{name: "valid", mutate: func(*Catalog) {}},
		{name: "empty", mutate: func(c *Catalog) { *c = Catalog{} }},

		{
			name:    "notification name required",
			mutate:  func(c *Catalog) { c.Notifications[0].Name = "" },
			wantErr: []string{"notifications[0]: name: is required"},
		},
		{
			name:    "notification name not a DNS label",
			mutate:  func(c *Catalog) { c.Notifications[0].Name = "Ops_Team" },
			wantErr: []string{"notifications[0] (Ops_Team): name:", "DNS label"},
		},
		{
			name:    "notification name duplicate",
			mutate:  func(c *Catalog) { c.Notifications[1].Name = "ops" },
			wantErr: []string{"notifications[1] (ops): name: duplicate of notifications[0]"},
		},
		{
			name:    "notification type required",
			mutate:  func(c *Catalog) { c.Notifications[0].Type = "" },
			wantErr: []string{"notifications[0] (ops): type: is required"},
		},
		{
			name:    "notification type unknown",
			mutate:  func(c *Catalog) { c.Notifications[0].Type = "email" },
			wantErr: []string{`type: unknown type "email"`},
		},
		{
			name:    "slack without webhook url",
			mutate:  func(c *Catalog) { c.Notifications[0].WebhookURLEnv = "" },
			wantErr: []string{"notifications[0] (ops): webhook_url_env, webhook_url_file: set exactly one"},
		},
		{
			name:    "slack with both webhook sources",
			mutate:  func(c *Catalog) { c.Notifications[0].WebhookURLFile = "/etc/slack" },
			wantErr: []string{"webhook_url_env, webhook_url_file: set exactly one"},
		},
		{
			name: "slack webhook from file",
			mutate: func(c *Catalog) {
				c.Notifications[0].WebhookURLEnv = ""
				c.Notifications[0].WebhookURLFile = "/etc/slack"
			},
			wantErr: nil,
		},
		{
			name: "slack rejects webhook fields",
			mutate: func(c *Catalog) {
				n := &c.Notifications[0]
				n.URL, n.URLEnv, n.URLFile, n.SecretEnv, n.SecretFile = "https://x.example", "A", "/a", "B", "/b"
			},
			wantErr: []string{
				"url: not allowed for type slack",
				"url_env: not allowed for type slack",
				"url_file: not allowed for type slack",
				"secret_env: not allowed for type slack",
				"secret_file: not allowed for type slack",
			},
		},
		{
			name:    "slack webhook env name invalid",
			mutate:  func(c *Catalog) { c.Notifications[0].WebhookURLEnv = "1SLACK-URL" },
			wantErr: []string{`webhook_url_env: "1SLACK-URL" is not a valid environment variable name`},
		},
		{
			name: "slack webhook file relative",
			mutate: func(c *Catalog) {
				c.Notifications[0].WebhookURLEnv = ""
				c.Notifications[0].WebhookURLFile = "secrets/slack"
			},
			wantErr: []string{`webhook_url_file: "secrets/slack" must be an absolute path`},
		},
		{
			name:    "webhook without url",
			mutate:  func(c *Catalog) { c.Notifications[1].URL = "" },
			wantErr: []string{"notifications[1] (hook): url, url_env, url_file: set exactly one"},
		},
		{
			name:    "webhook with url and url_env",
			mutate:  func(c *Catalog) { c.Notifications[1].URLEnv = "HOOK_URL" },
			wantErr: []string{"url, url_env, url_file: set exactly one"},
		},
		{
			name:    "webhook url from env",
			mutate:  func(c *Catalog) { c.Notifications[1].URL = ""; c.Notifications[1].URLEnv = "HOOK_URL" },
			wantErr: nil,
		},
		{
			name:    "webhook url file relative",
			mutate:  func(c *Catalog) { c.Notifications[1].URL = ""; c.Notifications[1].URLFile = "hook" },
			wantErr: []string{`url_file: "hook" must be an absolute path`},
		},
		{
			name: "webhook headers",
			mutate: withHeaders(
				Header{Name: "Authorization", ValueFile: "/etc/doorstep/ntfy-token"},
				Header{Name: "X-Title", Value: "doorstep\tdeploys"},
				Header{Name: "X-Priority", ValueEnv: "NTFY_PRIORITY"},
			),
		},
		{
			name:    "header name required",
			mutate:  withHeaders(Header{Value: "x"}),
			wantErr: []string{"notifications[1] (hook): headers[0].name: is required"},
		},
		{
			name:    "header name not a token",
			mutate:  withHeaders(Header{Name: "X Title", Value: "x"}),
			wantErr: []string{`headers[0].name: "X Title" is not a valid HTTP header name`},
		},
		{
			name:    "header name with colon",
			mutate:  withHeaders(Header{Name: "X-Title:", Value: "x"}),
			wantErr: []string{`headers[0].name: "X-Title:" is not a valid HTTP header name`},
		},
		{
			name:    "header name non-ascii",
			mutate:  withHeaders(Header{Name: "X-Tïtle", Value: "x"}),
			wantErr: []string{`is not a valid HTTP header name`},
		},
		{
			name:    "content type reserved",
			mutate:  withHeaders(Header{Name: "content-type", Value: "text/plain"}),
			wantErr: []string{`headers[0].name: "content-type" is set by doorstep`},
		},
		{
			name: "headers set by the http client",
			mutate: withHeaders(
				Header{Name: "Host", Value: "x"},
				Header{Name: "content-length", Value: "1"},
				Header{Name: "Transfer-Encoding", Value: "chunked"},
				Header{Name: "CONNECTION", Value: "close"},
				Header{Name: "Upgrade", Value: "h2c"},
				Header{Name: "Keep-Alive", Value: "timeout=5"},
				Header{Name: "Proxy-Connection", Value: "close"},
				Header{Name: "te", Value: "trailers"},
				Header{Name: "Trailer", Value: "X-Sum"},
			),
			wantErr: []string{
				`headers[0].name: "Host" is set by the HTTP client`,
				`headers[1].name: "content-length" is set by the HTTP client`,
				`headers[2].name: "Transfer-Encoding" is set by the HTTP client`,
				`headers[3].name: "CONNECTION" is set by the HTTP client`,
				`headers[4].name: "Upgrade" is set by the HTTP client`,
				`headers[5].name: "Keep-Alive" is set by the HTTP client`,
				`headers[6].name: "Proxy-Connection" is set by the HTTP client`,
				`headers[7].name: "te" is set by the HTTP client`,
				`headers[8].name: "Trailer" is set by the HTTP client`,
			},
		},
		{
			name:    "doorstep prefix reserved",
			mutate:  withHeaders(Header{Name: "x-doorstep-event", Value: "x"}),
			wantErr: []string{`headers[0].name: "x-doorstep-event" uses the X-Doorstep- prefix that doorstep reserves for its own headers`},
		},
		{
			name:    "duplicate header ignoring case",
			mutate:  withHeaders(Header{Name: "X-Tags", Value: "a"}, Header{Name: "x-tags", Value: "b"}),
			wantErr: []string{"headers[1].name: duplicate of headers[0]"},
		},
		{
			name:    "header without value",
			mutate:  withHeaders(Header{Name: "X-Tags"}),
			wantErr: []string{"headers[0].value, headers[0].value_env, headers[0].value_file: set exactly one"},
		},
		{
			name:    "header with value and value_file",
			mutate:  withHeaders(Header{Name: "Authorization", Value: "Bearer x", ValueFile: "/t"}),
			wantErr: []string{"headers[0].value, headers[0].value_env, headers[0].value_file: set exactly one"},
		},
		{
			name:    "header value with line break",
			mutate:  withHeaders(Header{Name: "X-Title", Value: "a\r\nX-Injected: hidden-value"}),
			wantErr: []string{"headers[0].value: must not contain control characters such as line breaks"},
		},
		{
			name:    "header value_env invalid",
			mutate:  withHeaders(Header{Name: "Authorization", ValueEnv: "NTFY-TOKEN"}),
			wantErr: []string{`headers[0].value_env: "NTFY-TOKEN" is not a valid environment variable name`},
		},
		{
			name:    "header value_file relative",
			mutate:  withHeaders(Header{Name: "Authorization", ValueFile: "token"}),
			wantErr: []string{`headers[0].value_file: "token" must be an absolute path`},
		},
		{
			name: "secret header over plain http",
			mutate: func(c *Catalog) {
				c.Notifications[1].URL = "http://ntfy.example.com/doorstep"
				c.Notifications[1].Headers = []Header{{Name: "Authorization", ValueFile: "/etc/doorstep/ntfy-token"}}
			},
			wantErr: []string{"notifications[1] (hook): url: plain http would send the headers from value_env or value_file unencrypted; use https, or set allow_http_auth: true if the network path is trusted"},
		},
		{
			name: "secret header over plain http allowed",
			mutate: func(c *Catalog) {
				c.Notifications[1].URL = "http://ntfy.example.com/doorstep"
				c.Notifications[1].Headers = []Header{{Name: "Authorization", ValueEnv: "NTFY_TOKEN"}}
				c.Notifications[1].AllowHTTPAuth = true
			},
		},
		{
			name: "secret header over plain http to loopback",
			mutate: func(c *Catalog) {
				c.Notifications[1].URL = "http://127.0.0.1:8080/doorstep"
				c.Notifications[1].Headers = []Header{{Name: "Authorization", ValueEnv: "NTFY_TOKEN"}}
			},
		},
		{
			name: "static header over plain http",
			mutate: func(c *Catalog) {
				c.Notifications[1].URL = "http://ntfy.example.com/doorstep"
				c.Notifications[1].Headers = []Header{{Name: "X-Title", Value: "deploys"}}
			},
		},
		{
			name: "headers on slack",
			mutate: func(c *Catalog) {
				c.Notifications[0].Headers = []Header{{Name: "X-Title", Value: "deploys"}}
				c.Notifications[0].AllowHTTPAuth = true
			},
			wantErr: []string{"notifications[0] (ops): headers: not allowed for type slack", "allow_http_auth: not allowed for type slack"},
		},
		{
			name:    "webhook both secret sources",
			mutate:  func(c *Catalog) { c.Notifications[1].SecretEnv = "HOOK_SECRET" },
			wantErr: []string{"secret_env, secret_file: set at most one"},
		},
		{
			name:    "webhook secret env invalid",
			mutate:  func(c *Catalog) { c.Notifications[1].SecretFile = ""; c.Notifications[1].SecretEnv = "HOOK SECRET" },
			wantErr: []string{`secret_env: "HOOK SECRET" is not a valid environment variable name`},
		},
		{
			name:    "webhook without signing secret",
			mutate:  func(c *Catalog) { c.Notifications[1].SecretFile = "" },
			wantErr: nil,
		},
		{
			name: "webhook rejects slack fields",
			mutate: func(c *Catalog) {
				c.Notifications[1].WebhookURLEnv = "A"
				c.Notifications[1].WebhookURLFile = "/a"
			},
			wantErr: []string{"webhook_url_env: not allowed for type webhook", "webhook_url_file: not allowed for type webhook"},
		},
		{
			name:    "webhook url scheme",
			mutate:  func(c *Catalog) { c.Notifications[1].URL = "ftp://hooks.example.com" },
			wantErr: []string{"url: must use http or https"},
		},
		{
			name:    "webhook url without host",
			mutate:  func(c *Catalog) { c.Notifications[1].URL = "https:///path" },
			wantErr: []string{"url: must include a host"},
		},
		{
			name:    "webhook url not a URL",
			mutate:  func(c *Catalog) { c.Notifications[1].URL = "http://[::1" },
			wantErr: []string{"url: is not a valid URL"},
		},
		{
			name:    "webhook url with credentials",
			mutate:  func(c *Catalog) { c.Notifications[1].URL = "https://user:hunter2@hooks.example.com" },
			wantErr: []string{"url: must not include credentials"},
		},
		{
			name:    "webhook url with query token",
			mutate:  func(c *Catalog) { c.Notifications[1].URL = "https://hooks.example.com/x?token=abc" },
			wantErr: []string{"url: must not include a query string or fragment, which often carry tokens; use url_env or url_file"},
		},
		{
			name:    "webhook url with empty query",
			mutate:  func(c *Catalog) { c.Notifications[1].URL = "https://hooks.example.com/x?" },
			wantErr: []string{"url: must not include a query string or fragment"},
		},
		{
			name:    "webhook url with fragment",
			mutate:  func(c *Catalog) { c.Notifications[1].URL = "https://hooks.example.com/x#token=abc" },
			wantErr: []string{"url: must not include a query string or fragment"},
		},
		{
			name:    "plain http webhook url",
			mutate:  func(c *Catalog) { c.Notifications[1].URL = "http://ntfy.local:8080/doorstep" },
			wantErr: nil,
		},

		{
			name:    "app name required",
			mutate:  func(c *Catalog) { c.Apps[0].Name = "" },
			wantErr: []string{"apps[0]: name: is required"},
		},
		{
			name:    "app name uppercase",
			mutate:  func(c *Catalog) { c.Apps[0].Name = "Blog" },
			wantErr: []string{"apps[0] (Blog): name:", "DNS label"},
		},
		{
			name:    "app name too long",
			mutate:  func(c *Catalog) { c.Apps[0].Name = strings.Repeat("a", 64) },
			wantErr: []string{"at most 63 characters"},
		},
		{
			name:    "app name at length limit",
			mutate:  func(c *Catalog) { c.Apps[0].Name = strings.Repeat("a", 63) },
			wantErr: nil,
		},
		{
			name:    "app name leading hyphen",
			mutate:  func(c *Catalog) { c.Apps[0].Name = "-blog" },
			wantErr: []string{"DNS label"},
		},
		{
			name:    "app name duplicate",
			mutate:  func(c *Catalog) { c.Apps[1].Name = "blog" },
			wantErr: []string{"apps[1] (blog): name: duplicate of apps[0]"},
		},
		{
			name:    "source repo required",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Repo = "" },
			wantErr: []string{"apps[0] (blog): source.repo: is required"},
		},
		{
			name:    "source repo without owner",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Repo = "blog" },
			wantErr: []string{`source.repo: "blog" must have the form owner/name`},
		},
		{
			name:    "source repo with extra segment",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Repo = "a/b/c" },
			wantErr: []string{"must have the form owner/name"},
		},
		{
			name:    "source repo owner with double hyphen",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Repo = "example--user/blog" },
			wantErr: []string{`source.repo: owner "example--user"`},
		},
		{
			name:    "source repo owner too long",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Repo = RepoName(strings.Repeat("a", 40) + "/blog") },
			wantErr: []string{"source.repo: owner"},
		},
		{
			name:    "source repo owner with underscore",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Repo = "example_user/blog" },
			wantErr: []string{"source.repo: owner"},
		},
		{
			name:    "source repo name with space",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Repo = "example-user/my blog" },
			wantErr: []string{`source.repo: name "my blog"`},
		},
		{
			name:    "source repo name dot dot",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Repo = "example-user/.." },
			wantErr: []string{`source.repo: name ".."`},
		},
		{
			name:    "source repo name too long",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Repo = RepoName("example-user/" + strings.Repeat("b", 101)) },
			wantErr: []string{"source.repo: name"},
		},
		{
			name:    "source repo mixed case with dots",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Repo = "Example-User/My.Blog_v2" },
			wantErr: nil,
		},
		{
			name:    "source branch empty",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Branch = "" },
			wantErr: []string{"source.branch: is required"},
		},
		{
			name:    "source branch with space",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Branch = "my branch" },
			wantErr: []string{`source.branch: "my branch" is not a valid branch name`},
		},
		{
			name:    "source branch with dot dot",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Branch = "release..1" },
			wantErr: []string{"source.branch:"},
		},
		{
			name:    "source branch leading hyphen",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Branch = "-main" },
			wantErr: []string{"source.branch:"},
		},
		{
			name:    "source branch leading slash",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Branch = "/main" },
			wantErr: []string{"source.branch:"},
		},
		{
			name:    "source branch control character",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Branch = "ma\x7fin" },
			wantErr: []string{"source.branch:"},
		},
		{
			name:    "source branch with colon",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Branch = "a:b" },
			wantErr: []string{"source.branch:"},
		},
		{
			name:    "source branch with slashes",
			mutate:  func(c *Catalog) { c.Apps[0].Source.Branch = "release/v1.2" },
			wantErr: nil,
		},
		{
			name:    "required check empty",
			mutate:  func(c *Catalog) { c.Apps[0].Source.RequiredChecks = []string{"test", " "} },
			wantErr: []string{"source.required_checks[1]: must not be empty"},
		},
		{
			name: "ignore paths",
			mutate: func(c *Catalog) {
				c.Apps[0].Source.IgnorePaths = []string{"examples/**", "**/*.txt"}
				c.Apps[0].Source.DefaultIgnorePaths = new(false)
			},
			wantErr: nil,
		},
		{
			name:    "ignore path malformed",
			mutate:  func(c *Catalog) { c.Apps[0].Source.IgnorePaths = []string{"examples/**", "[a"} },
			wantErr: []string{"source.ignore_paths[1]: bad path pattern"},
		},
		{
			name:    "ignore path absolute",
			mutate:  func(c *Catalog) { c.Apps[0].Source.IgnorePaths = []string{"/docs/**"} },
			wantErr: []string{"source.ignore_paths[0]: bad path pattern"},
		},
		{
			name:    "ignore path with ** inside a segment",
			mutate:  func(c *Catalog) { c.Apps[0].Source.IgnorePaths = []string{"docs**"} },
			wantErr: []string{"source.ignore_paths[0]: bad path pattern"},
		},
		{
			name:    "ignore path duplicate",
			mutate:  func(c *Catalog) { c.Apps[0].Source.IgnorePaths = []string{"x/**", "x/**"} },
			wantErr: []string{"source.ignore_paths[1]: duplicate of source.ignore_paths[0]"},
		},
		{
			name: "too many ignore paths",
			mutate: func(c *Catalog) {
				for i := range MaxIgnorePaths + 1 {
					c.Apps[0].Source.IgnorePaths = append(c.Apps[0].Source.IgnorePaths, fmt.Sprintf("dir%d/**", i))
				}
			},
			wantErr: []string{"source.ignore_paths: has 51 patterns"},
		},
		{
			name:    "required check duplicate",
			mutate:  func(c *Catalog) { c.Apps[0].Source.RequiredChecks = []string{"test", "test"} },
			wantErr: []string{`source.required_checks[1]: duplicate check "test"`},
		},
		{
			name:    "required check with the reserved doorstep prefix",
			mutate:  func(c *Catalog) { c.Apps[0].Source.RequiredChecks = []string{"test", "doorstep/blog/before/checks"} },
			wantErr: []string{`source.required_checks[1]: "doorstep/blog/before/checks" uses the doorstep/ prefix that doorstep reserves for its own commit statuses`},
		},
		{
			name: "required check that only resembles the reserved prefix",
			mutate: func(c *Catalog) {
				c.Apps[0].Source.RequiredChecks = []string{"doorstep", "Doorstep/e2e", "ci/doorstep/e2e"}
			},
			wantErr: nil,
		},
		{
			name:    "image repository required",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "" },
			wantErr: []string{"image.repository: is required"},
		},
		{
			name:    "image repository without registry",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "example-user/blog" },
			wantErr: []string{"image.repository:", "must start with a registry host"},
		},
		{
			name:    "image repository single name",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "nginx" },
			wantErr: []string{"must start with a registry host"},
		},
		{
			name:    "image repository with tag",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "ghcr.io/example-user/blog:latest" },
			wantErr: []string{"image.repository:", "must not include a tag"},
		},
		{
			name:    "image repository with digest",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "ghcr.io/example-user/blog@sha256:abc" },
			wantErr: []string{"must not include a digest"},
		},
		{
			name:    "image repository uppercase path",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "ghcr.io/Example-User/blog" },
			wantErr: []string{"must have a lowercase path"},
		},
		{
			name:    "image repository empty path component",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "ghcr.io/example-user//blog" },
			wantErr: []string{"must have a lowercase path"},
		},
		{
			name:    "image repository host only",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "ghcr.io/" },
			wantErr: []string{"must have a lowercase path"},
		},
		{
			name:    "image repository bad port",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "registry:http/blog" },
			wantErr: []string{"must start with a registry host"},
		},
		{
			name:    "image repository empty port",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "registry:/blog" },
			wantErr: []string{"must start with a registry host"},
		},
		{
			name:    "image repository on localhost",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "localhost/blog" },
			wantErr: nil,
		},
		{
			name:    "image repository on host with port",
			mutate:  func(c *Catalog) { c.Apps[0].Image.Repository = "registry:5000/blog" },
			wantErr: nil,
		},
		{
			name:    "gitops repo required",
			mutate:  func(c *Catalog) { c.Apps[0].GitOps.Repo = "" },
			wantErr: []string{"gitops.repo: is required"},
		},
		{
			name:    "gitops branch invalid",
			mutate:  func(c *Catalog) { c.Apps[0].GitOps.Branch = "main.lock" },
			wantErr: []string{"gitops.branch:"},
		},
		{
			name:    "gitops path absolute",
			mutate:  func(c *Catalog) { c.Apps[0].GitOps.Path = "/apps/blog" },
			wantErr: []string{"apps[0] (blog): gitops.path: must be relative"},
		},
		{
			name:    "gitops path escapes the repository",
			mutate:  func(c *Catalog) { c.Apps[0].GitOps.Path = "../other" },
			wantErr: []string{"gitops.path: must not contain '..'"},
		},
		{
			name:    "gitops path root",
			mutate:  func(c *Catalog) { c.Apps[0].GitOps.Path = "" },
			wantErr: nil,
		},
		{
			name:    "no pin strategy",
			mutate:  func(c *Catalog) { c.Apps[0].Pin = Pin{} },
			wantErr: []string{"apps[0] (blog): pin: set exactly one of kustomize or yaml"},
		},
		{
			name: "both pin strategies",
			mutate: func(c *Catalog) {
				c.Apps[0].Pin.YAML = &YAMLPin{File: "values.yaml", Path: "a", Format: PinFormatDigest}
			},
			wantErr: []string{"pin: set exactly one of kustomize or yaml"},
		},
		{
			name:    "kustomize image empty",
			mutate:  func(c *Catalog) { c.Apps[0].Pin.Kustomize.Image = "" },
			wantErr: []string{"pin.kustomize.image: is required"},
		},
		{
			name:    "kustomize image with tag",
			mutate:  func(c *Catalog) { c.Apps[0].Pin.Kustomize.Image = "localhost:5000/blog:v1" },
			wantErr: []string{"pin.kustomize.image:", "must not include a tag"},
		},
		{
			name:    "kustomize image with digest",
			mutate:  func(c *Catalog) { c.Apps[0].Pin.Kustomize.Image = "blog@sha256:abc" },
			wantErr: []string{"pin.kustomize.image:", "must not include a digest"},
		},
		{
			name:    "kustomize image with whitespace",
			mutate:  func(c *Catalog) { c.Apps[0].Pin.Kustomize.Image = "my blog" },
			wantErr: []string{"must not contain whitespace"},
		},
		{
			name:    "kustomize short image name with registry port",
			mutate:  func(c *Catalog) { c.Apps[0].Pin.Kustomize.Image = "localhost:5000/blog" },
			wantErr: nil,
		},
		{
			name:    "yaml pin file required",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.File = "" },
			wantErr: []string{"apps[1] (api): pin.yaml.file: is required"},
		},
		{
			name:    "yaml pin file extension",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.File = "values.json" },
			wantErr: []string{`pin.yaml.file: "values.json" must end in .yaml or .yml`},
		},
		{
			name:    "yaml pin file absolute",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.File = "/values.yaml" },
			wantErr: []string{"pin.yaml.file: must be relative"},
		},
		{
			name:    "yaml pin file escapes",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.File = "../values.yml" },
			wantErr: []string{"pin.yaml.file: must not contain '..'"},
		},
		{
			name:    "yaml pin path required",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.Path = "" },
			wantErr: []string{"pin.yaml.path: is required"},
		},
		{
			name:    "yaml pin path empty segment",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.Path = "image..digest" },
			wantErr: []string{`pin.yaml.path: "image..digest" must be dot-separated keys`},
		},
		{
			name:    "yaml pin path trailing dot",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.Path = "image." },
			wantErr: []string{"pin.yaml.path:"},
		},
		{
			name:    "yaml pin path whitespace-only segment",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.Path = "image. " },
			wantErr: []string{`pin.yaml.path: "image. " must be dot-separated keys without empty segments or surrounding whitespace`},
		},
		{
			name:    "yaml pin path segment with leading space",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.Path = "image. digest" },
			wantErr: []string{"pin.yaml.path:", "surrounding whitespace"},
		},
		{
			name:    "yaml pin path segment with trailing tab",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.Path = "image\t.digest" },
			wantErr: []string{"pin.yaml.path:", "surrounding whitespace"},
		},
		{
			name:    "yaml pin path key with inner space",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.Path = "my image.digest" },
			wantErr: nil,
		},
		{
			name:    "yaml pin path with index",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.Path = "spec.template.spec.containers.0.image" },
			wantErr: nil,
		},
		{
			name:    "yaml pin format unknown",
			mutate:  func(c *Catalog) { c.Apps[1].Pin.YAML.Format = "tag" },
			wantErr: []string{`pin.yaml.format: unknown format "tag"`},
		},
		{
			name:    "deploy mode unknown",
			mutate:  func(c *Catalog) { c.Apps[0].Deploy.Mode = "merge" },
			wantErr: []string{`deploy.mode: unknown mode "merge" (want commit or pull_request)`},
		},
		{
			name:    "deploy mode empty",
			mutate:  func(c *Catalog) { c.Apps[0].Deploy.Mode = "" },
			wantErr: []string{`deploy.mode: unknown mode ""`},
		},
		{
			name:    "max batch unset uses the default",
			mutate:  func(c *Catalog) { c.Apps[0].Deploy.MaxBatch = nil },
			wantErr: nil,
		},
		{
			name:    "max batch of one disables batching",
			mutate:  func(c *Catalog) { c.Apps[0].Deploy.MaxBatch = intPtr(1) },
			wantErr: nil,
		},
		{
			name:    "max batch at the upper bound",
			mutate:  func(c *Catalog) { c.Apps[0].Deploy.MaxBatch = intPtr(MaxMaxBatch) },
			wantErr: nil,
		},
		{
			name:    "max batch zero",
			mutate:  func(c *Catalog) { c.Apps[0].Deploy.MaxBatch = intPtr(0) },
			wantErr: []string{"deploy.max_batch: 0 is out of range (want 1 to 100)"},
		},
		{
			name:    "max batch negative",
			mutate:  func(c *Catalog) { c.Apps[0].Deploy.MaxBatch = intPtr(-3) },
			wantErr: []string{"deploy.max_batch: -3 is out of range"},
		},
		{
			name:    "max batch above the upper bound",
			mutate:  func(c *Catalog) { c.Apps[0].Deploy.MaxBatch = intPtr(MaxMaxBatch + 1) },
			wantErr: []string{"deploy.max_batch: 101 is out of range"},
		},
		{
			name:    "argocd application invalid",
			mutate:  func(c *Catalog) { c.Apps[0].ArgoCD.Application = "Blog_Prod" },
			wantErr: []string{"argocd.application:", "DNS subdomain"},
		},
		{
			name:    "argocd application with dots",
			mutate:  func(c *Catalog) { c.Apps[0].ArgoCD.Application = "blog.prod" },
			wantErr: nil,
		},
		{
			name:    "argocd application too long",
			mutate:  func(c *Catalog) { c.Apps[0].ArgoCD.Application = strings.Repeat("a.", 127) + "a" },
			wantErr: []string{"argocd.application: must be at most 253 characters"},
		},
		{
			name:    "argocd application required",
			mutate:  func(c *Catalog) { c.Apps[0].ArgoCD.Application = "" },
			wantErr: []string{"argocd.application: is required"},
		},
		{
			name:    "argocd namespace required",
			mutate:  func(c *Catalog) { c.Apps[0].ArgoCD.Namespace = "" },
			wantErr: []string{"argocd.namespace: is required"},
		},
		{
			name:    "argocd namespace invalid",
			mutate:  func(c *Catalog) { c.Apps[0].ArgoCD.Namespace = "argo.cd" },
			wantErr: []string{`argocd.namespace: "argo.cd" must be a DNS label`},
		},
		{
			name:   "argocd sync timeout",
			mutate: func(c *Catalog) { c.Apps[0].ArgoCD.SyncTimeout = durPtr(30 * time.Minute) },
		},
		{
			name:    "argocd sync timeout zero",
			mutate:  func(c *Catalog) { c.Apps[0].ArgoCD.SyncTimeout = durPtr(0) },
			wantErr: []string{"argocd.sync_timeout: must be positive"},
		},
		{
			name:    "argocd sync timeout negative",
			mutate:  func(c *Catalog) { c.Apps[0].ArgoCD.SyncTimeout = durPtr(-time.Minute) },
			wantErr: []string{"argocd.sync_timeout: must be positive"},
		},
		{
			name: "two apps share an Argo CD application",
			mutate: func(c *Catalog) {
				c.Apps[1].ArgoCD.Application = "blog"
			},
			wantErr: nil,
		},
		{
			name:    "gate type required",
			mutate:  func(c *Catalog) { c.Apps[0].Gates.Before[0].Type = "" },
			wantErr: []string{"apps[0] (blog): gates.before[0].type: is required (want backup, checks, external, health, job, lock, prometheus, schedule, soak)"},
		},
		{
			name:    "gate type unknown",
			mutate:  func(c *Catalog) { c.Apps[0].Gates.Before[0].Type = "metric" },
			wantErr: []string{`gates.before[0].type: unknown type "metric"`},
		},
		{
			name: "checks gate after deploy",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, Gate{Type: GateChecks, Name: "ci", Timeout: durPtr(time.Minute)})
			},
			wantErr: []string{"gates.after[1].type: checks gates run only in gates.before"},
		},
		{
			name: "health gate before deploy",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, Gate{Type: GateHealth, Name: "early", Timeout: durPtr(time.Minute)})
			},
			wantErr: []string{"gates.before[1].type: health gates run only in gates.staging and gates.after"},
		},
		{
			name: "soak gate before deploy",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = []Gate{{Type: GateSoak, Name: "soak", Duration: Duration(time.Minute)}}
			},
			wantErr: []string{"gates.before[0].type: soak gates run only in gates.staging and gates.after"},
		},
		{
			name:    "gate timeout zero",
			mutate:  func(c *Catalog) { c.Apps[0].Gates.Before[0].Timeout = durPtr(0) },
			wantErr: []string{"gates.before[0].timeout: must be positive"},
		},
		{
			name:    "gate timeout missing",
			mutate:  func(c *Catalog) { c.Apps[0].Gates.Before[0].Timeout = nil },
			wantErr: []string{"gates.before[0].timeout: must be positive"},
		},
		{
			name:    "soak gate zero timeout",
			mutate:  func(c *Catalog) { c.Apps[1].Gates.After[1].Timeout = durPtr(0) },
			wantErr: []string{"apps[1] (api): gates.after[1].timeout: must be positive"},
		},
		{
			name:    "gate timeout negative",
			mutate:  func(c *Catalog) { c.Apps[0].Gates.After[0].Timeout = durPtr(-time.Second) },
			wantErr: []string{"gates.after[0].timeout: must be positive"},
		},
		{
			name:    "soak gate timeout shorter than duration",
			mutate:  func(c *Catalog) { c.Apps[1].Gates.After[1].Timeout = durPtr(time.Minute) },
			wantErr: []string{"apps[1] (api): gates.after[1].timeout: 1m0s must be longer than duration 10m0s"},
		},
		{
			name:    "soak gate timeout equal to duration",
			mutate:  func(c *Catalog) { c.Apps[1].Gates.After[1].Timeout = durPtr(10 * time.Minute) },
			wantErr: []string{"gates.after[1].timeout: 10m0s must be longer than duration 10m0s"},
		},
		{
			name:    "soak gate explicit timeout",
			mutate:  func(c *Catalog) { c.Apps[1].Gates.After[1].Timeout = durPtr(time.Hour) },
			wantErr: nil,
		},
		{
			name:    "soak gate timeout missing",
			mutate:  func(c *Catalog) { c.Apps[1].Gates.After[1].Timeout = nil },
			wantErr: []string{"gates.after[1].timeout: must be positive"},
		},
		{
			name: "lock gate",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, Gate{Type: GateLock, Name: "freeze"})
			},
			wantErr: nil,
		},
		{
			name: "lock gate after deploy",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, Gate{Type: GateLock, Name: "freeze"})
			},
			wantErr: []string{"gates.after[1].type: lock gates run only in gates.before"},
		},
		{
			name: "lock gate rejects timeout and duration",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, Gate{Type: GateLock, Name: "freeze", Timeout: durPtr(time.Hour), Duration: Duration(time.Minute)})
			},
			wantErr: []string{"gates.before[1].timeout: not allowed for type lock", "gates.before[1].duration: not allowed for type lock"},
		},
		{
			name: "lock gate rejects schedule fields",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, Gate{
					Type: GateLock, Name: "freeze", Timezone: "UTC", ApplyToRollbacks: true,
					Windows: []Window{{Effect: WindowDeny, Cron: "0 17 * * 5", Duration: Duration(time.Hour)}},
				})
			},
			wantErr: []string{
				"gates.before[1].windows: not allowed for type lock",
				"gates.before[1].timezone: not allowed for type lock",
				"gates.before[1].apply_to_rollbacks: not allowed for type lock",
			},
		},
		{
			name: "checks gate rejects an empty window list",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before[0].Windows = []Window{}
			},
			wantErr: []string{"gates.before[0].windows: not allowed for type checks"},
		},
		{
			name: "soak gate rejects schedule fields",
			mutate: func(c *Catalog) {
				c.Apps[1].Gates.After[1].Timezone = "Europe/London"
			},
			wantErr: []string{"gates.after[1].timezone: not allowed for type soak"},
		},
		{
			name: "external gate before deploy with a long timeout",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, Gate{Type: GateExternal, Name: "approval", Timeout: durPtr(7 * 24 * time.Hour)})
			},
			wantErr: nil,
		},
		{
			name: "external gate without timeout",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, Gate{Type: GateExternal, Name: "approval"})
			},
			wantErr: []string{"gates.before[1].timeout: must be positive"},
		},
		{
			name: "external gate reporters",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, Gate{
					Type: GateExternal, Name: "approval", Timeout: durPtr(time.Hour),
					Reporters: []string{"token:cab", "user:github:12345", "user:oidc:https://idp.example.com:alice"},
				})
			},
			wantErr: nil,
		},
		{
			name: "external gate invalid reporters",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, Gate{
					Type: GateExternal, Name: "approval", Timeout: durPtr(time.Hour),
					Reporters: []string{"cab", "token:", "system:x", "token: cab", "token:cab", "token:cab"},
				})
			},
			wantErr: []string{
				`gates.before[1].reporters[0]: "cab" must be token:<name> or user:<provider>:<subject>`,
				"gates.before[1].reporters[1]: actor id must not be empty",
				`gates.before[1].reporters[2]: "system:x" must be token:<name> or user:<provider>:<subject>`,
				`gates.before[1].reporters[3]: actor id " cab" must not contain control characters or surrounding whitespace`,
				`gates.before[1].reporters[5]: duplicate reporter "token:cab"`,
			},
		},
		{
			name: "external gate empty reporters",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, Gate{Type: GateExternal, Name: "approval", Timeout: durPtr(time.Hour), Reporters: []string{}})
			},
			wantErr: []string{"gates.before[1].reporters: must not be empty; leave it out to accept any reporter"},
		},
		{
			name: "reporters on a built-in gate",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before[0].Reporters = []string{"token:ci"}
			},
			wantErr: []string{"gates.before[0].reporters: not allowed for type checks"},
		},
		{
			name: "external gate after deploy with timeout and rollback opt-in",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, Gate{Type: GateExternal, Name: "e2e", Timeout: durPtr(30 * time.Minute), ApplyToRollbacks: true})
			},
			wantErr: nil,
		},
		{
			name: "external gate zero timeout",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, Gate{Type: GateExternal, Name: "e2e", Timeout: durPtr(0)})
			},
			wantErr: []string{"gates.after[1].timeout: must be positive"},
		},
		{
			name: "external gate rejects duration and windows",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, Gate{
					Type: GateExternal, Name: "e2e", Timeout: durPtr(time.Hour), Duration: Duration(time.Minute), Timezone: "UTC",
					Windows: []Window{{Effect: WindowDeny, Cron: "0 17 * * 5", Duration: Duration(time.Hour)}},
				})
			},
			wantErr: []string{
				"gates.after[1].duration: not allowed for type external",
				"gates.after[1].windows: not allowed for type external",
				"gates.after[1].timezone: not allowed for type external",
			},
		},
		{
			name: "external gates share the name space",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, Gate{Type: GateExternal, Name: "review", Timeout: durPtr(time.Hour)})
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, Gate{Type: GateExternal, Name: "review", Timeout: durPtr(time.Hour)})
			},
			wantErr: []string{"gates.after[1].name: duplicate of gates.before[1]"},
		},
		{
			name:    "schedule gate",
			mutate:  func(c *Catalog) { c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, scheduleGate()) },
			wantErr: nil,
		},
		{name: "backup gate", mutate: withBackup(func(*Gate) {})},
		{name: "backup gate always for rollbacks too", mutate: withBackup(func(g *Gate) {
			g.When = GateWhenAlways
			g.ApplyToRollbacks = true
			g.Webhook = &GateWebhook{URLFile: "/etc/doorstep/backup-url", SecretFile: "/etc/doorstep/backup-secret"}
		})},
		{
			name:    "backup gate needs a signing secret",
			mutate:  withBackup(func(g *Gate) { g.Webhook = &GateWebhook{URLEnv: "BACKUP_URL"} }),
			wantErr: []string{"gates.before[1].webhook.secret_env, gates.before[1].webhook.secret_file: set exactly one"},
		},
		{
			name:    "backup gate needs a source",
			mutate:  withBackup(func(g *Gate) { g.Webhook = nil }),
			wantErr: []string{"gates.before[1]: set exactly one of webhook, cronjob or cnpg for type backup"},
		},
		{name: "backup gate from a cronjob", mutate: withBackup(func(g *Gate) { g.Webhook, g.CronJob = nil, "blog/db-backup" })},
		{name: "backup gate from a cloudnativepg cluster", mutate: withBackup(func(g *Gate) { g.Webhook, g.CNPG = nil, "blog/db" })},
		{name: "backup gate keeping every backup", mutate: withBackup(func(g *Gate) { g.Webhook, g.CNPG, g.Keep = nil, "blog/db", new(0) })},
		{
			name:    "backup gate keep must not be negative",
			mutate:  withBackup(func(g *Gate) { g.Webhook, g.CNPG, g.Keep = nil, "blog/db", new(-1) }),
			wantErr: []string{"gates.before[1].keep: must be 0 or more"},
		},
		{
			name:    "backup gate keep needs cnpg",
			mutate:  withBackup(func(g *Gate) { g.Webhook, g.CronJob, g.Keep = nil, "blog/db-backup", new(2) }),
			wantErr: []string{"gates.before[1].keep: only allowed with cnpg"},
		},
		{
			name:    "backup gate with two sources",
			mutate:  withBackup(func(g *Gate) { g.CronJob = "blog/db-backup" }),
			wantErr: []string{"gates.before[1]: set exactly one of webhook, cronjob or cnpg for type backup"},
		},
		{
			name:    "backup gate cronjob needs a namespace",
			mutate:  withBackup(func(g *Gate) { g.Webhook, g.CronJob = nil, "db-backup" }),
			wantErr: []string{`gates.before[1].cronjob: "db-backup" must be <namespace>/<name>`},
		},
		{
			name:    "backup gate cronjob name too long",
			mutate:  withBackup(func(g *Gate) { g.Webhook, g.CronJob = nil, "blog/"+strings.Repeat("a", 53) }),
			wantErr: []string{"gates.before[1].cronjob: name", "must be at most 52 characters"},
		},
		{
			name:    "backup gate cnpg namespace must be a DNS label",
			mutate:  withBackup(func(g *Gate) { g.Webhook, g.CNPG = nil, "Blog/db" }),
			wantErr: []string{`gates.before[1].cnpg: namespace "Blog" must be a DNS label`},
		},
		{
			name:    "backup gate cnpg name must be a DNS subdomain",
			mutate:  withBackup(func(g *Gate) { g.Webhook, g.CNPG = nil, "blog/db/x" }),
			wantErr: []string{`gates.before[1].cnpg: name "db/x"`},
		},
		{
			name:    "backup gate needs exactly one url source",
			mutate:  withBackup(func(g *Gate) { g.Webhook.URLEnv = "BACKUP_URL" }),
			wantErr: []string{"gates.before[1].webhook.url, gates.before[1].webhook.url_env, gates.before[1].webhook.url_file: set exactly one"},
		},
		{
			name:    "backup gate without a url source",
			mutate:  withBackup(func(g *Gate) { g.Webhook.URL = "" }),
			wantErr: []string{"webhook.url_file: set exactly one"},
		},
		{
			name:    "backup gate url must be absolute http",
			mutate:  withBackup(func(g *Gate) { g.Webhook.URL = "ftp://backup.example.com" }),
			wantErr: []string{"gates.before[1].webhook.url: must use http or https"},
		},
		{
			name:    "backup gate url must not carry a query",
			mutate:  withBackup(func(g *Gate) { g.Webhook.URL = "https://backup.example.com/?token=x" }),
			wantErr: []string{"gates.before[1].webhook.url: must not include a query string"},
		},
		{
			name:    "backup gate at most one secret",
			mutate:  withBackup(func(g *Gate) { g.Webhook.SecretFile = "/etc/doorstep/secret" }),
			wantErr: []string{"gates.before[1].webhook.secret_env, gates.before[1].webhook.secret_file: set exactly one"},
		},
		{
			name: "backup gate bad secret sources",
			mutate: withBackup(func(g *Gate) {
				g.Webhook = &GateWebhook{URLEnv: "backup-url", SecretFile: "relative/secret"}
			}),
			wantErr: []string{"gates.before[1].webhook.url_env:", "gates.before[1].webhook.secret_file:"},
		},
		{
			name:    "backup gate unknown when",
			mutate:  withBackup(func(g *Gate) { g.When = "sometimes" }),
			wantErr: []string{`gates.before[1].when: unknown value "sometimes" (want migration or always)`},
		},
		{
			name:    "backup gate needs a timeout",
			mutate:  withBackup(func(g *Gate) { g.Timeout = durPtr(0) }),
			wantErr: []string{"gates.before[1].timeout: must be positive"},
		},
		{
			name:    "backup gate rejects windows",
			mutate:  withBackup(func(g *Gate) { g.Timezone = "UTC" }),
			wantErr: []string{"gates.before[1].timezone: not allowed for type backup"},
		},
		{
			name: "backup gate after deploy",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, backupGate())
			},
			wantErr: []string{"gates.after[1].type: backup gates run only in gates.before"},
		},
		{
			name: "other gates reject when and webhook",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before[0].When = GateWhenAlways
				c.Apps[0].Gates.Before[0].Webhook = &GateWebhook{URL: "https://example.com"}
			},
			wantErr: []string{"gates.before[0].when: not allowed for type checks", "gates.before[0].webhook: not allowed for type checks"},
		},
		{
			name: "other gates reject backup sources",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before[0].CronJob = "blog/db-backup"
				c.Apps[0].Gates.Before[0].CNPG = "blog/db"
				c.Apps[0].Gates.Before[0].Keep = new(1)
			},
			wantErr: []string{"gates.before[0].cronjob: not allowed for type checks", "gates.before[0].cnpg: not allowed for type checks", "gates.before[0].keep: not allowed for type checks"},
		},
		{
			name:   "retry defaults",
			mutate: func(c *Catalog) { c.Apps[0].Retry = &Retry{} },
		},
		{
			name: "retry disabled with explicit bounds",
			mutate: func(c *Catalog) {
				c.Apps[0].Retry = &Retry{Enabled: new(false), MaxAttempts: intPtr(MaxRetryAttempts), Backoff: durPtr(MaxRetryBackoff), MaxBackoff: durPtr(MaxRetryMaxBackoff)}
			},
		},
		{
			name:   "retry backoff above the default maximum raises it",
			mutate: func(c *Catalog) { c.Apps[0].Retry = &Retry{Backoff: durPtr(30 * time.Minute)} },
		},
		{
			name:   "retry without a pause",
			mutate: func(c *Catalog) { c.Apps[0].Retry = &Retry{Backoff: durPtr(0), MaxBackoff: durPtr(0)} },
		},
		{
			name: "retry out of range",
			mutate: func(c *Catalog) {
				c.Apps[0].Retry = &Retry{MaxAttempts: intPtr(0), Backoff: durPtr(-time.Second), MaxBackoff: durPtr(7 * time.Hour)}
			},
			wantErr: []string{
				"apps[0] (blog): retry.max_attempts: 0 is out of range (want 1 to 10)",
				"apps[0] (blog): retry.backoff: -1s is out of range (want 0s to 1h0m0s)",
				"apps[0] (blog): retry.max_backoff: 7h0m0s is longer than the limit of 6h0m0s",
			},
		},
		{
			name: "retry too many attempts and a short maximum",
			mutate: func(c *Catalog) {
				c.Apps[0].Retry = &Retry{MaxAttempts: intPtr(11), Backoff: durPtr(2 * time.Minute), MaxBackoff: durPtr(time.Minute)}
			},
			wantErr: []string{
				"retry.max_attempts: 11 is out of range (want 1 to 10)",
				"retry.max_backoff: 1m0s must not be shorter than retry.backoff (2m0s)",
			},
		},
		{
			name: "migrations with labels and trailer",
			mutate: func(c *Catalog) {
				c.Apps[0].Migrations = &Migrations{Labels: []string{"db-migration", "schema change"}}
			},
		},
		{
			name:   "migrations with trailer only",
			mutate: func(c *Catalog) { c.Apps[0].Migrations = &Migrations{} },
		},
		{
			name: "migrations with labels only",
			mutate: func(c *Catalog) {
				c.Apps[0].Migrations = &Migrations{Labels: []string{"db-migration"}, Trailer: new(false)}
			},
		},
		{
			name:    "migrations with nothing to match",
			mutate:  func(c *Catalog) { c.Apps[0].Migrations = &Migrations{Trailer: new(false)} },
			wantErr: []string{"apps[0] (blog): migrations: set at least one label or path, or enable trailer"},
		},
		{
			name: "migrations with paths only",
			mutate: func(c *Catalog) {
				c.Apps[0].Migrations = &Migrations{Paths: []string{"internal/store/migrations/**"}, Trailer: new(false)}
			},
		},
		{
			name: "migrations bad paths",
			mutate: func(c *Catalog) {
				c.Apps[0].Migrations = &Migrations{Paths: []string{"/db/*.sql", "db/**", "db/**"}}
			},
			wantErr: []string{
				"migrations.paths[0]:",
				"migrations.paths[2]: duplicate of migrations.paths[1]",
			},
		},
		{
			name: "migrations bad labels",
			mutate: func(c *Catalog) {
				c.Apps[0].Migrations = &Migrations{Labels: []string{"", " padded", strings.Repeat("x", MaxMigrationLabelLength+1), "bad\tlabel", "DB-Migration", "db-migration"}}
			},
			wantErr: []string{
				"migrations.labels[0]: must not be empty",
				"migrations.labels[1]: must not start or end with whitespace",
				"migrations.labels[2]: must be at most 50 characters",
				"migrations.labels[3]: must not contain control characters",
				"migrations.labels[5]: duplicate of migrations.labels[4]",
			},
		},
		{
			name: "migrations too many labels",
			mutate: func(c *Catalog) {
				labels := make([]string, MaxMigrationLabels+1)
				for i := range labels {
					labels[i] = fmt.Sprintf("label-%d", i)
				}
				c.Apps[0].Migrations = &Migrations{Labels: labels}
			},
			wantErr: []string{"migrations.labels: has 11 labels, more than the limit of 10"},
		},
		{
			name: "schedule gate after deploy",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, scheduleGate())
			},
			wantErr: []string{"gates.after[1].type: schedule gates run only in gates.before"},
		},
		{
			name: "schedule gate rejects timeout and duration",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Timeout, g.Duration = durPtr(time.Hour), Duration(time.Hour)
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: []string{"gates.before[1].timeout: not allowed for type schedule", "gates.before[1].duration: not allowed for type schedule"},
		},
		{
			name: "schedule gate needs windows",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Windows = nil
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: []string{"gates.before[1].windows: at least one window is required for type schedule"},
		},
		{
			name: "schedule gate with too many windows",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Windows = slices.Repeat(g.Windows[:1], MaxScheduleWindows+1)
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: []string{"gates.before[1].windows: has 101 windows, more than the limit of 100"},
		},
		{
			name: "schedule gate bad time zone",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Timezone = "Mars/Base"
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: []string{`gates.before[1].timezone: invalid time zone: "Mars/Base" is not an IANA time zone name`},
		},
		{
			name: "schedule gate Local time zone",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Timezone = "Local"
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: []string{"gates.before[1].timezone: invalid time zone: Local depends on the host"},
		},
		{
			name: "schedule window errors are reported per field",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Windows = append(g.Windows, Window{Effect: "block", Cron: "0 0 17 * * 5", Duration: Duration(-time.Hour), Timezone: "Nowhere", Name: "bad\tname"})
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: []string{
				`gates.before[1].windows[2].effect: unknown effect "block" (want allow or deny)`,
				`gates.before[1].windows[2].cron: invalid cron expression: "0 0 17 * * 5"`,
				"gates.before[1].windows[2].duration: invalid window duration: -1h0m0s must be positive",
				`gates.before[1].windows[2].timezone: invalid time zone: "Nowhere"`,
				"gates.before[1].windows[2].name: must not contain control characters",
			},
		},
		{
			name: "schedule window required fields",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Windows = []Window{{}}
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: []string{
				"gates.before[1].windows[0].effect: is required (want allow or deny)",
				"gates.before[1].windows[0].cron: invalid cron expression: is empty",
				"gates.before[1].windows[0].duration: invalid window duration: 0s must be positive",
			},
		},
		{
			name: "schedule window rejects descriptors and time zone prefixes",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Windows[0].Cron = "@daily"
				g.Windows[1].Cron = "CRON_TZ=Europe/London 0 9 * * 1-5"
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: []string{
				`gates.before[1].windows[0].cron: invalid cron expression: "@daily"`,
				"gates.before[1].windows[1].cron: invalid cron expression:", "must not set a time zone; use the timezone field",
			},
		},
		{
			name: "schedule window too long",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Windows[0].Duration = Duration(367 * 24 * time.Hour)
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: []string{"gates.before[1].windows[0].duration: invalid window duration: 8808h0m0s is longer than 366 days"},
		},
		{
			name: "schedule window name too long",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Windows[0].Name = strings.Repeat("é", MaxWindowNameLength+1)
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: []string{"gates.before[1].windows[0].name: must be at most 100 characters"},
		},
		{
			name: "schedule window name at length limit",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Windows[0].Name = strings.Repeat("é", MaxWindowNameLength)
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: nil,
		},
		{
			name: "schedule window name invalid UTF-8",
			mutate: func(c *Catalog) {
				g := scheduleGate()
				g.Windows[0].Name = "\xff"
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, g)
			},
			wantErr: []string{"gates.before[1].windows[0].name: must be valid UTF-8"},
		},
		{
			name:   "job gate",
			mutate: func(c *Catalog) { c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, jobGate()) },
		},
		{
			name: "job gate with a logs url",
			mutate: func(c *Catalog) {
				g := jobGate()
				g.Job.LogsURL = "https://argocd.example.com/applications/{argocd_namespace}/{argocd_application}?resource=&node=batch%2FJob%2F{namespace}%2F{job}%2F0&tab=logs"
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, g)
			},
		},
		{
			name: "job gate before deploy",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, jobGate())
			},
			wantErr: []string{"gates.before[1].type: job gates run only in gates.staging and gates.after"},
		},
		{
			name: "job gate needs a job block",
			mutate: func(c *Catalog) {
				g := jobGate()
				g.Job = nil
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, g)
			},
			wantErr: []string{"gates.after[1].job: is required for type job"},
		},
		{
			name: "job gate needs namespace and name",
			mutate: func(c *Catalog) {
				g := jobGate()
				g.Job = &JobGate{}
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, g)
			},
			wantErr: []string{"gates.after[1].job.namespace: is required", "gates.after[1].job.name: is required"},
		},
		{
			name: "job gate invalid namespace and name",
			mutate: func(c *Catalog) {
				g := jobGate()
				g.Job = &JobGate{Namespace: "Blog.Prod", Name: "Smoke_Test"}
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, g)
			},
			wantErr: []string{`gates.after[1].job.namespace: "Blog.Prod" must be a DNS label`, `gates.after[1].job.name: "Smoke_Test" must be a DNS subdomain`},
		},
		{
			name: "job gate name may be a DNS subdomain",
			mutate: func(c *Catalog) {
				g := jobGate()
				g.Job.Name = "smoke.v2"
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, g)
			},
		},
		{
			name: "job gate name of 63 characters",
			mutate: func(c *Catalog) {
				g := jobGate()
				g.Job.Name = strings.Repeat("a", 63)
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, g)
			},
		},
		{
			name: "job gate name longer than a label value",
			mutate: func(c *Catalog) {
				g := jobGate()
				g.Job.Name = strings.Repeat("a", 30) + "." + strings.Repeat("b", 33)
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, g)
			},
			wantErr: []string{"gates.after[1].job.name: must be at most 63 characters, because Kubernetes puts it in the job-name label"},
		},
		{
			name: "job gate timeout zero",
			mutate: func(c *Catalog) {
				g := jobGate()
				g.Timeout = durPtr(0)
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, g)
			},
			wantErr: []string{"gates.after[1].timeout: must be positive"},
		},
		{
			name: "job gate rejects duration and schedule fields",
			mutate: func(c *Catalog) {
				g := jobGate()
				g.Duration = Duration(time.Minute)
				g.Timezone = "UTC"
				g.ApplyToRollbacks = true
				g.Windows = []Window{{Effect: WindowDeny, Cron: "0 17 * * 5", Duration: Duration(time.Hour)}}
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, g)
			},
			wantErr: []string{
				"gates.after[1].duration: not allowed for type job",
				"gates.after[1].windows: not allowed for type job",
				"gates.after[1].timezone: not allowed for type job",
				"gates.after[1].apply_to_rollbacks: not allowed for type job",
			},
		},
		{
			name: "job gate rejects a bad logs url",
			mutate: func(c *Catalog) {
				g := jobGate()
				g.Job.LogsURL = "ftp://logs.example.com/{job}"
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, g)
			},
			wantErr: []string{"gates.after[1].job.logs_url: must be an absolute http or https URL"},
		},
		{
			name: "job block rejected on other gate types",
			mutate: func(c *Catalog) {
				job := &JobGate{Namespace: "blog", Name: "smoke"}
				c.Apps[0].Gates.Before[0].Job = job
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, Gate{Type: GateLock, Name: "freeze", Job: job})
				sched := scheduleGate()
				sched.Job = job
				c.Apps[0].Gates.Before = append(c.Apps[0].Gates.Before, sched)
				c.Apps[1].Gates.After[0].Job = job
				c.Apps[1].Gates.After[1].Job = job
			},
			wantErr: []string{
				"apps[0] (blog): gates.before[0].job: not allowed for type checks",
				"apps[0] (blog): gates.before[1].job: not allowed for type lock",
				"apps[0] (blog): gates.before[2].job: not allowed for type schedule",
				"apps[1] (api): gates.after[0].job: not allowed for type health",
				"apps[1] (api): gates.after[1].job: not allowed for type soak",
			},
		},
		{
			name: "two job gates need distinct names",
			mutate: func(c *Catalog) {
				c.Apps[0].Gates.After = append(c.Apps[0].Gates.After, jobGate(), jobGate())
			},
			wantErr: []string{"gates.after[2].name: duplicate of gates.after[1]"},
		},
		{
			name:    "soak gate duration required",
			mutate:  func(c *Catalog) { c.Apps[1].Gates.After[1].Duration = 0 },
			wantErr: []string{"gates.after[1].duration: is required for type soak and must be positive"},
		},
		{
			name:    "soak gate duration negative",
			mutate:  func(c *Catalog) { c.Apps[1].Gates.After[1].Duration = Duration(-time.Minute) },
			wantErr: []string{"gates.after[1].duration: is required for type soak"},
		},
		{
			name:    "health gate duration not allowed",
			mutate:  func(c *Catalog) { c.Apps[1].Gates.After[0].Duration = Duration(time.Minute) },
			wantErr: []string{"gates.after[0].duration: not allowed for type health"},
		},
		{
			name:    "gate name invalid",
			mutate:  func(c *Catalog) { c.Apps[0].Gates.Before[0].Name = "CI Checks" },
			wantErr: []string{"gates.before[0].name:", "DNS label"},
		},
		{
			name:    "gate name empty",
			mutate:  func(c *Catalog) { c.Apps[0].Gates.Before[0].Name = "" },
			wantErr: []string{"gates.before[0].name: is required"},
		},
		{
			name: "gate names unique across phases",
			mutate: func(c *Catalog) {
				c.Apps[1].Gates.After[1].Name = "checks"
			},
			wantErr: []string{"apps[1] (api): gates.after[1].name: duplicate of gates.before[0]"},
		},
		{
			name: "two soak gates need distinct names",
			mutate: func(c *Catalog) {
				c.Apps[1].Gates.After = append(c.Apps[1].Gates.After, Gate{Type: GateSoak, Name: "soak", Duration: Duration(time.Hour)})
			},
			wantErr: []string{"gates.after[2].name: duplicate of gates.after[1]"},
		},
		{
			name:    "no gates at all",
			mutate:  func(c *Catalog) { c.Apps[0].Gates = Gates{} },
			wantErr: nil,
		},
		{
			name:    "notify unknown target",
			mutate:  func(c *Catalog) { c.Apps[0].Notify = []string{"pager"} },
			wantErr: []string{`apps[0] (blog): notify[0]: unknown notification "pager"`},
		},
		{
			name:    "notify duplicate target",
			mutate:  func(c *Catalog) { c.Apps[0].Notify = []string{"ops", "ops"} },
			wantErr: []string{`notify[1]: duplicate notification "ops"`},
		},
		{
			name: "duplicate kustomize pin",
			mutate: func(c *Catalog) {
				c.Apps[1].GitOps = c.Apps[0].GitOps
				c.Apps[1].Pin = Pin{Kustomize: &KustomizePin{Image: c.Apps[0].Pin.Kustomize.Image}}
			},
			wantErr: []string{"apps[1] (api): pin: writes the same image pin as apps[0] (blog) in example-user/homelab on branch main"},
		},
		{
			name: "duplicate pin with differently cased repository",
			mutate: func(c *Catalog) {
				c.Apps[1].GitOps = c.Apps[0].GitOps
				c.Apps[1].GitOps.Repo = "Example-User/HomeLab"
				c.Apps[1].Pin = Pin{Kustomize: &KustomizePin{Image: c.Apps[0].Pin.Kustomize.Image}}
			},
			wantErr: []string{"apps[1] (api): pin: writes the same image pin as apps[0] (blog)"},
		},
		{
			name: "duplicate yaml pin with equivalent path",
			mutate: func(c *Catalog) {
				c.Apps[0].GitOps = GitOps{Repo: "example-org/platform", Branch: "deploy", Path: "charts"}
				c.Apps[0].Pin = Pin{YAML: &YAMLPin{File: "api/values.yaml", Path: "image.digest", Format: PinFormatReference}}
			},
			wantErr: []string{"apps[1] (api): pin: writes the same image pin as apps[0] (blog)"},
		},
		{
			name: "yaml pin on a kustomization another app pins with kustomize",
			mutate: func(c *Catalog) {
				c.Apps[1].GitOps = GitOps{Repo: "Example-User/homelab", Branch: "main", Path: "apps"}
				c.Apps[1].Pin = Pin{YAML: &YAMLPin{File: "blog/kustomization.yaml", Path: "images.0.digest", Format: PinFormatDigest}}
			},
			wantErr: []string{"apps[1] (api): pin.yaml.file: writes the kustomization that apps[0] (blog) pins with kustomize; use pin.kustomize instead"},
		},
		{
			name: "yaml pin before the kustomize pin on the same kustomization",
			mutate: func(c *Catalog) {
				c.Apps[0].Pin = Pin{YAML: &YAMLPin{File: "kustomization.yml", Path: "images.0.digest", Format: PinFormatDigest}}
				c.Apps[1].GitOps = c.Apps[0].GitOps
				c.Apps[1].Pin = Pin{Kustomize: &KustomizePin{Image: "api"}}
			},
			wantErr: []string{"apps[0] (blog): pin.yaml.file: writes the kustomization that apps[1] (api) pins with kustomize"},
		},
		{
			name: "yaml pin on a kustomization at the repository root",
			mutate: func(c *Catalog) {
				c.Apps[0].GitOps.Path = ""
				c.Apps[1].GitOps = GitOps{Repo: "example-user/homelab", Branch: "main"}
				c.Apps[1].Pin = Pin{YAML: &YAMLPin{File: "kustomization.yaml", Path: "images.0.digest", Format: PinFormatDigest}}
			},
			wantErr: []string{"apps[1] (api): pin.yaml.file: writes the kustomization that apps[0] (blog)"},
		},
		{
			name: "yaml pin on a kustomization in another directory",
			mutate: func(c *Catalog) {
				c.Apps[1].GitOps = c.Apps[0].GitOps
				c.Apps[1].Pin = Pin{YAML: &YAMLPin{File: "overlay/kustomization.yaml", Path: "images.0.digest", Format: PinFormatDigest}}
			},
			wantErr: nil,
		},
		{
			name: "yaml pin on a kustomization on another branch",
			mutate: func(c *Catalog) {
				c.Apps[1].GitOps = c.Apps[0].GitOps
				c.Apps[1].GitOps.Branch = "staging"
				c.Apps[1].Pin = Pin{YAML: &YAMLPin{File: "kustomization.yaml", Path: "images.0.digest", Format: PinFormatDigest}}
			},
			wantErr: nil,
		},
		{
			name: "same kustomization with different images",
			mutate: func(c *Catalog) {
				c.Apps[1].GitOps = c.Apps[0].GitOps
				c.Apps[1].Pin = Pin{Kustomize: &KustomizePin{Image: "ghcr.io/example-user/sidecar"}}
			},
			wantErr: nil,
		},
		{
			name:    "pin_source_ref with a kustomize pin",
			mutate:  func(c *Catalog) { c.Apps[0].GitOps.PinSourceRef = true },
			wantErr: nil,
		},
		{
			name:    "pin_source_ref with a yaml pin",
			mutate:  func(c *Catalog) { c.Apps[1].GitOps.PinSourceRef = true },
			wantErr: []string{"apps[1] (api): gitops.pin_source_ref: needs a kustomize pin"},
		},
		{
			name: "two apps pin the source ref in one kustomization",
			mutate: func(c *Catalog) {
				c.Apps[0].GitOps.PinSourceRef = true
				c.Apps[1].GitOps = c.Apps[0].GitOps
				c.Apps[1].Pin = Pin{Kustomize: &KustomizePin{Image: "ghcr.io/example-user/sidecar"}}
			},
			wantErr: []string{"apps[1] (api): gitops.pin_source_ref: apps[0] (blog) already pins the source ref in this kustomization"},
		},
		{
			name: "one of two apps in a kustomization pins the source ref",
			mutate: func(c *Catalog) {
				c.Apps[1].GitOps = c.Apps[0].GitOps
				c.Apps[1].GitOps.PinSourceRef = true
				c.Apps[1].Pin = Pin{Kustomize: &KustomizePin{Image: "ghcr.io/example-user/sidecar"}}
			},
			wantErr: nil,
		},
		{
			name: "same file with different yaml paths",
			mutate: func(c *Catalog) {
				c.Apps[0].GitOps = c.Apps[1].GitOps
				c.Apps[0].Pin = Pin{YAML: &YAMLPin{File: "values.yaml", Path: "worker.image.digest", Format: PinFormatDigest}}
			},
			wantErr: nil,
		},
		{
			name: "same pin on different gitops branches",
			mutate: func(c *Catalog) {
				c.Apps[1].GitOps = c.Apps[0].GitOps
				c.Apps[1].GitOps.Branch = "staging"
				c.Apps[1].Pin = Pin{Kustomize: &KustomizePin{Image: c.Apps[0].Pin.Kustomize.Image}}
			},
			wantErr: nil,
		},
		{
			name:   "events for a slack target",
			mutate: func(c *Catalog) { c.Notifications[0].Events = []string{"deploy.failed", "deploy.rolled_back"} },
		},
		{
			name:   "every event for a webhook target",
			mutate: func(c *Catalog) { c.Notifications[1].Events = NotificationEvents() },
		},
		{
			name:    "events empty",
			mutate:  func(c *Catalog) { c.Notifications[0].Events = []string{} },
			wantErr: []string{"notifications[0] (ops): events: must not be empty; leave it out for the default events"},
		},
		{
			name:    "events unknown",
			mutate:  func(c *Catalog) { c.Notifications[1].Events = []string{"deploy.failed", "deploy_failed"} },
			wantErr: []string{`notifications[1] (hook): events[1]: unknown event "deploy_failed" (want one of deploy.queued,`},
		},
		{
			name: "events duplicate",
			mutate: func(c *Catalog) {
				c.Notifications[1].Events = []string{"lock.changed", "deploy.failed", "lock.changed"}
			},
			wantErr: []string{`notifications[1] (hook): events[2]: duplicate event "lock.changed"`},
		},
		{
			name:   "deployments disabled",
			mutate: func(c *Catalog) { c.Apps[0].Source.Deployments = new(false) },
		},
		{
			name: "every error is reported in file order",
			mutate: func(c *Catalog) {
				c.Notifications[0].Type = "email"
				c.Apps[0].GitOps.Path = "/abs"
				c.Apps[0].Deploy.Mode = "merge"
				c.Apps[1].Source.Repo = "nope"
				c.Apps[1].Notify = []string{"pager"}
			},
			wantErr: []string{
				"notifications[0] (ops): type",
				"apps[0] (blog): gitops.path",
				"apps[0] (blog): deploy.mode",
				"apps[1] (api): source.repo",
				"apps[1] (api): notify[0]",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := validCatalog()
			tt.mutate(&c)
			err := c.Validate()
			assertErrorContains(t, err, tt.wantErr)
			if err != nil {
				assertInOrder(t, err.Error(), tt.wantErr)
			}
		})
	}
}

func assertInOrder(t *testing.T, s string, parts []string) {
	t.Helper()
	pos := 0
	for _, part := range parts {
		i := strings.Index(s[pos:], part)
		if i < 0 {
			t.Errorf("%q not found in order in %q", part, s)
			return
		}
		pos += i + len(part)
	}
}

func TestCatalogValidateLinesPerError(t *testing.T) {
	t.Parallel()

	c := validCatalog()
	c.Apps[0].Name = "Blog"
	c.Apps[0].Image.Repository = "blog"
	err := c.Validate()
	if err == nil {
		t.Fatal("Validate() = nil, want errors")
	}
	lines := strings.Split(err.Error(), "\n")
	if len(lines) != 2 {
		t.Errorf("Validate() reported %d errors, want 2: %q", len(lines), lines)
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "apps[0] (Blog): ") {
			t.Errorf("error %q is not prefixed with its location", line)
		}
	}
}

func TestCatalogLookups(t *testing.T) {
	t.Parallel()

	c := validCatalog()
	tests := []struct {
		name      string
		app       string
		wantApp   bool
		notify    string
		wantNotif bool
	}{
		{name: "both found", app: "api", wantApp: true, notify: "hook", wantNotif: true},
		{name: "neither found", app: "missing", notify: "missing"},
		{name: "names are case-sensitive", app: "Blog", notify: "OPS"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			app, ok := c.App(tt.app)
			if ok != tt.wantApp || (ok && app.Name != tt.app) {
				t.Errorf("App(%q) = %q, %t; want found %t", tt.app, app.Name, ok, tt.wantApp)
			}
			n, ok := c.Notification(tt.notify)
			if ok != tt.wantNotif || (ok && n.Name != tt.notify) {
				t.Errorf("Notification(%q) = %q, %t; want found %t", tt.notify, n.Name, ok, tt.wantNotif)
			}
		})
	}
}

func TestRepoName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		repo        RepoName
		owner, name string
	}{
		{repo: "example-user/blog", owner: "example-user", name: "blog"},
		{repo: "Org/My.Repo", owner: "Org", name: "My.Repo"},
		{repo: "noslash", owner: "noslash", name: ""},
		{repo: "", owner: "", name: ""},
	}

	for _, tt := range tests {
		t.Run(string(tt.repo), func(t *testing.T) {
			t.Parallel()
			if got := tt.repo.Owner(); got != tt.owner {
				t.Errorf("Owner() = %q, want %q", got, tt.owner)
			}
			if got := tt.repo.Name(); got != tt.name {
				t.Errorf("Name() = %q, want %q", got, tt.name)
			}
		})
	}
}

func TestPinStrategy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		pin  Pin
		want PinStrategy
	}{
		{name: "kustomize", pin: Pin{Kustomize: &KustomizePin{}}, want: PinKustomize},
		{name: "yaml", pin: Pin{YAML: &YAMLPin{}}, want: PinYAML},
		{name: "none", pin: Pin{}, want: ""},
		{name: "both", pin: Pin{Kustomize: &KustomizePin{}, YAML: &YAMLPin{}}, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.pin.Strategy(); got != tt.want {
				t.Errorf("Strategy() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestYAMLPinSegments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		path string
		want []string
	}{
		{path: "", want: nil},
		{path: "image", want: []string{"image"}},
		{path: "image.digest", want: []string{"image", "digest"}},
		{path: "spec.template.spec.containers.0.image", want: []string{"spec", "template", "spec", "containers", "0", "image"}},
		{path: "a..b", want: []string{"a", "", "b"}},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			t.Parallel()
			got := YAMLPin{Path: tt.path}.Segments()
			if strings.Join(got, "|") != strings.Join(tt.want, "|") || len(got) != len(tt.want) {
				t.Errorf("Segments() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNotificationEndpoints(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		n          Notification
		endpoint   SecretRef
		secret     SecretRef
		hasSecret  bool
		secretRefs int
	}{
		{
			name:       "slack env",
			n:          Notification{Name: "ops", Type: NotifySlack, WebhookURLEnv: "SLACK"},
			endpoint:   SecretRef{Label: "notification ops webhook_url", Env: "SLACK"},
			secret:     SecretRef{Label: "notification ops secret"},
			secretRefs: 1,
		},
		{
			name:       "slack file",
			n:          Notification{Name: "ops", Type: NotifySlack, WebhookURLFile: "/s"},
			endpoint:   SecretRef{Label: "notification ops webhook_url", File: "/s"},
			secret:     SecretRef{Label: "notification ops secret"},
			secretRefs: 1,
		},
		{
			name:       "webhook inline url with signing secret",
			n:          Notification{Name: "hook", Type: NotifyWebhook, URL: "https://x.example", SecretEnv: "SIG"},
			endpoint:   SecretRef{Label: "notification hook url", Value: "https://x.example"},
			secret:     SecretRef{Label: "notification hook secret", Env: "SIG"},
			hasSecret:  true,
			secretRefs: 1,
		},
		{
			name:       "webhook url file with secret file",
			n:          Notification{Name: "hook", Type: NotifyWebhook, URLFile: "/u", SecretFile: "/s"},
			endpoint:   SecretRef{Label: "notification hook url", File: "/u"},
			secret:     SecretRef{Label: "notification hook secret", File: "/s"},
			hasSecret:  true,
			secretRefs: 2,
		},
		{
			name: "webhook headers from env and file",
			n: Notification{Name: "hook", Type: NotifyWebhook, URL: "https://x.example", Headers: []Header{
				{Name: "Authorization", ValueFile: "/t"},
				{Name: "X-Priority", ValueEnv: "PRIO"},
				{Name: "X-Title", Value: "deploys"},
			}},
			endpoint:   SecretRef{Label: "notification hook url", Value: "https://x.example"},
			secret:     SecretRef{Label: "notification hook secret"},
			secretRefs: 2,
		},
		{
			name:       "webhook inline url only",
			n:          Notification{Name: "hook", Type: NotifyWebhook, URL: "https://x.example"},
			endpoint:   SecretRef{Label: "notification hook url", Value: "https://x.example"},
			secret:     SecretRef{Label: "notification hook secret"},
			secretRefs: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.n.Endpoint(); got != tt.endpoint {
				t.Errorf("Endpoint() = %+v, want %+v", got, tt.endpoint)
			}
			secret, ok := tt.n.SigningSecret()
			if secret != tt.secret || ok != tt.hasSecret {
				t.Errorf("SigningSecret() = %+v, %t; want %+v, %t", secret, ok, tt.secret, tt.hasSecret)
			}
			refs := Catalog{Notifications: []Notification{tt.n}}.SecretRefs()
			if len(refs) != tt.secretRefs {
				t.Errorf("SecretRefs() = %+v, want %d refs", refs, tt.secretRefs)
			}
		})
	}
}

func TestNotificationEventNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		events []string
		want   []string
	}{
		{name: "omitted uses defaults", events: nil, want: DefaultNotificationEvents()},
		{name: "explicit list", events: []string{"deploy.failed"}, want: []string{"deploy.failed"}},
		{name: "empty list stays empty", events: []string{}, want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			n := Notification{Events: tt.events}
			got := n.EventNames()
			if !slices.Equal(got, tt.want) {
				t.Errorf("EventNames() = %v, want %v", got, tt.want)
			}
			if len(got) > 0 {
				got[0] = "changed"
				if len(tt.events) > 0 && tt.events[0] == "changed" {
					t.Error("EventNames() shares memory with the configuration")
				}
			}
		})
	}
	for _, event := range DefaultNotificationEvents() {
		if !slices.Contains(NotificationEvents(), event) {
			t.Errorf("default event %q is not a known event", event)
		}
	}
}

func TestSourceStatusesEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   *bool
		want bool
	}{
		{name: "omitted", in: nil, want: true},
		{name: "true", in: new(true), want: true},
		{name: "false", in: new(false), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := (Source{Statuses: tt.in}).StatusesEnabled(); got != tt.want {
				t.Errorf("StatusesEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSourceDeploymentsEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   *bool
		want bool
	}{
		{name: "omitted", in: nil, want: true},
		{name: "true", in: new(true), want: true},
		{name: "false", in: new(false), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := (Source{Deployments: tt.in}).DeploymentsEnabled(); got != tt.want {
				t.Errorf("DeploymentsEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}
