package cli

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/backups"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/gates"
	"github.com/sharpintelligence/doorstep/internal/kube"
	"github.com/sharpintelligence/doorstep/internal/notify"
)

func TestRegisterBackupGate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		path       string
		webhook    func(server string, secretFile string) *config.GateWebhook
		env        func(server string) map[string]string
		wantStatus core.GateStatus
	}{
		{
			name: "url from env, secret from env",
			path: "/backup",
			webhook: func(string, string) *config.GateWebhook {
				return &config.GateWebhook{URLEnv: "BACKUP_URL", SecretEnv: "BACKUP_SECRET"}
			},
			env: func(server string) map[string]string {
				return map[string]string{"BACKUP_URL": server + "/backup", "BACKUP_SECRET": "s3cret"}
			},
			wantStatus: core.GatePassed,
		},
		{
			name: "literal url, secret from file",
			path: "/backup",
			webhook: func(server, file string) *config.GateWebhook {
				return &config.GateWebhook{URL: server + "/backup", SecretFile: file}
			},
			wantStatus: core.GatePassed,
		},
		{
			name: "redirect is not followed",
			path: "/moved",
			webhook: func(server, file string) *config.GateWebhook {
				return &config.GateWebhook{URL: server + "/moved", SecretFile: file}
			},
			wantStatus: core.GateFailed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu       sync.Mutex
				requests []*http.Request
				bodies   [][]byte
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				requests = append(requests, r)
				bodies = append(bodies, body)
				mu.Unlock()
				if r.URL.Path == "/moved" {
					http.Redirect(w, r, "/backup", http.StatusFound)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(server.Close)
			secretFile := filepath.Join(t.TempDir(), "secret")
			if err := os.WriteFile(secretFile, []byte("s3cret\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			env := map[string]string{}
			if tt.env != nil {
				env = tt.env(server.URL)
			}
			r := gates.NewRegistry()
			now := func() time.Time { return time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC) }
			if err := registerBackupGate(r, mapEnv(env), "doorstep/test", now, nil, nil); err != nil {
				t.Fatalf("registerBackupGate: %v", err)
			}
			app := config.App{Name: "web", Gates: config.Gates{Before: []config.Gate{{
				Type: config.GateBackup, Name: "backup", When: config.GateWhenAlways,
				Webhook: tt.webhook(server.URL, secretFile),
			}}}}
			plan, err := r.Plan(app)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			d := core.Deployment{ID: 3, Target: core.AppTarget("web"), Kind: core.KindDeploy}
			ev, err := plan.Before[0].Gate.Evaluate(t.Context(), gates.Request{Deployment: d, Phase: core.GatePhaseBefore})
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if ev.Status != tt.wantStatus {
				t.Errorf("status = %s (%q), want %s", ev.Status, ev.Message, tt.wantStatus)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(requests) != 1 || requests[0].URL.Path != tt.path {
				t.Fatalf("requests = %d, want exactly one to %s", len(requests), tt.path)
			}
			sig := requests[0].Header.Get(gates.HeaderBackupSignature)
			if sig != notify.Sign([]byte("s3cret"), bodies[0]) {
				t.Errorf("signature = %q, want notify.Sign over the body", sig)
			}
			if ua := requests[0].Header.Get("User-Agent"); !strings.HasPrefix(ua, "doorstep") {
				t.Errorf("User-Agent = %q", ua)
			}
		})
	}
}

func TestRegisterBackupGateRunsCronJob(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		calls   []string
		created json.RawMessage
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch route := r.Method + " " + r.URL.Path; {
		case route == "GET /apis/batch/v1/namespaces/web/cronjobs/db-backup":
			_, _ = io.WriteString(w, `{"metadata":{"uid":"u"},"spec":{"jobTemplate":{"spec":{"template":{"spec":{"restartPolicy":"Never"}}}}}}`)
		case route == "POST /apis/batch/v1/namespaces/web/jobs":
			var job struct {
				Metadata json.RawMessage `json:"metadata"`
			}
			_ = json.Unmarshal(body, &job)
			created = job.Metadata
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{}`)
		case strings.HasPrefix(route, "GET /apis/batch/v1/namespaces/web/jobs/doorstep-3-backup-") && created != nil:
			_, _ = io.WriteString(w, `{"metadata":`+string(created)+`,"status":{"conditions":[{"type":"Failed","status":"True","reason":"BackoffLimitExceeded"}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"reason":"NotFound","code":404}`)
		}
	}))
	t.Cleanup(api.Close)
	client, err := kube.New(kube.Config{Server: api.URL}, kube.Options{})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := backups.New(client)
	if err != nil {
		t.Fatal(err)
	}
	r := gates.NewRegistry()
	if err := registerBackupGate(r, mapEnv(nil), "doorstep/test", time.Now, backupRunner{runner: runner}, nil); err != nil {
		t.Fatalf("registerBackupGate: %v", err)
	}
	gate := config.Gate{Type: config.GateBackup, Name: "backup", When: config.GateWhenAlways, CronJob: "web/db-backup"}
	app := config.App{Name: "web", Gates: config.Gates{Before: []config.Gate{gate}}}
	plan, err := r.Plan(app)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	d := core.Deployment{ID: 3, Target: core.AppTarget("web"), Kind: core.KindDeploy}
	first, err := plan.Before[0].Gate.Evaluate(t.Context(), gates.Request{Deployment: d, Phase: core.GatePhaseBefore})
	if err != nil || first.Status != core.GatePending {
		t.Fatalf("first = %+v, %v; want pending", first, err)
	}
	prev := core.GateResult{Status: first.Status, Evidence: first.Evidence}
	second, err := plan.Before[0].Gate.Evaluate(t.Context(), gates.Request{Deployment: d, Phase: core.GatePhaseBefore, Previous: &prev})
	if err != nil || second.Status != core.GateFailed || !strings.HasSuffix(second.Message, "failed: BackoffLimitExceeded") {
		t.Fatalf("second = %+v, %v; want failed with the Job's reason", second, err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := "GET /apis/batch/v1/namespaces/web/cronjobs/db-backup,POST /apis/batch/v1/namespaces/web/jobs,GET /apis/batch/v1/namespaces/web/jobs/doorstep-3-backup-"
	if got := strings.Join(calls, ","); !strings.HasPrefix(got, want) || len(calls) != 3 {
		t.Errorf("calls = %s, want %s", got, want)
	}
}

func TestRegisterBackupGatePrunesOlderCNPGBackups(t *testing.T) {
	t.Parallel()

	const backupsPath = "/apis/postgresql.cnpg.io/v1/namespaces/web/backups"
	var (
		mu       sync.Mutex
		calls    []string
		selector string
		current  struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		}
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		route := r.Method + " " + r.URL.Path
		calls = append(calls, route)
		w.Header().Set("Content-Type", "application/json")
		labels, _ := json.Marshal(current.Metadata.Labels)
		item := func(name, created, labels string) string {
			return `{"metadata":{"name":"` + name + `","uid":"uid-` + name + `","creationTimestamp":"` + created + `","labels":` + labels + `},"spec":{"cluster":{"name":"pg"},"method":"barmanObjectStore"},"status":{"phase":"completed"}}`
		}
		switch {
		case route == "GET /apis/postgresql.cnpg.io/v1/namespaces/web/clusters/pg":
			_, _ = io.WriteString(w, `{"spec":{"backup":{"barmanObjectStore":{"destinationPath":"s3://b"}}}}`)
		case route == "POST "+backupsPath:
			_ = json.Unmarshal(body, &current)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{}`)
		case route == "GET "+backupsPath:
			selector = r.URL.Query().Get("labelSelector")
			_, _ = io.WriteString(w, `{"items":[`+strings.Join([]string{
				item(current.Metadata.Name, "2026-12-05T00:00:00Z", string(labels)),
				item("doorstep-1-backup-old", "2026-11-01T00:00:00Z", `{"app.kubernetes.io/managed-by":"doorstep","doorstep/app":"web"}`),
				item("nightly-20261101", "2026-10-01T00:00:00Z", `{}`),
			}, ",")+`]}`)
		case route == "DELETE "+backupsPath+"/doorstep-1-backup-old":
			_, _ = io.WriteString(w, `{}`)
		case current.Metadata.Name != "" && route == "GET "+backupsPath+"/"+current.Metadata.Name:
			_, _ = io.WriteString(w, `{"metadata":{"labels":`+string(labels)+`},"status":{"phase":"completed"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"reason":"NotFound","code":404}`)
		}
	}))
	t.Cleanup(api.Close)
	client, err := kube.New(kube.Config{Server: api.URL}, kube.Options{})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := backups.New(client)
	if err != nil {
		t.Fatal(err)
	}
	r := gates.NewRegistry()
	if err := registerBackupGate(r, mapEnv(nil), "doorstep/test", time.Now, backupRunner{runner: runner}, nil); err != nil {
		t.Fatalf("registerBackupGate: %v", err)
	}
	gate := config.Gate{Type: config.GateBackup, Name: "backup", When: config.GateWhenAlways, CNPG: "web/pg", Keep: new(1)}
	plan, err := r.Plan(config.App{Name: "web", Gates: config.Gates{Before: []config.Gate{gate}}})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	d := core.Deployment{ID: 3, Target: core.AppTarget("web"), Kind: core.KindDeploy}
	first, err := plan.Before[0].Gate.Evaluate(t.Context(), gates.Request{Deployment: d, Phase: core.GatePhaseBefore})
	if err != nil || first.Status != core.GatePending {
		t.Fatalf("first = %+v, %v; want pending", first, err)
	}
	prev := core.GateResult{Status: first.Status, Evidence: first.Evidence}
	second, err := plan.Before[0].Gate.Evaluate(t.Context(), gates.Request{Deployment: d, Phase: core.GatePhaseBefore, Previous: &prev})
	if err != nil || second.Status != core.GatePassed || !strings.HasSuffix(second.Message, "succeeded; deleted 1 older Backup") {
		t.Fatalf("second = %+v, %v; want passed after pruning one Backup", second, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if selector != "app.kubernetes.io/managed-by=doorstep,doorstep/app=web" {
		t.Errorf("labelSelector = %q", selector)
	}
	var deletes []string
	for _, c := range calls {
		if strings.HasPrefix(c, "DELETE ") {
			deletes = append(deletes, c)
		}
	}
	if want := []string{"DELETE " + backupsPath + "/doorstep-1-backup-old"}; !slices.Equal(deletes, want) {
		t.Errorf("deletes = %v, want %v", deletes, want)
	}
}

func TestBackupRunnerPrunesOnlyCNPG(t *testing.T) {
	t.Parallel()

	runner, err := backups.New(&kube.Client{})
	if err != nil {
		t.Fatal(err)
	}
	prune := gates.BackupPrune{Source: config.BackupSource{Kind: config.BackupCronJob, Namespace: "web", Name: "db-backup"}, Current: "x", Keep: 1}
	if _, err := (backupRunner{runner: runner}).PruneBackups(t.Context(), prune); err == nil {
		t.Fatal("PruneBackups of a CronJob succeeded")
	}
}

func TestBackupRunnerMapsErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		err  error
		want error
	}{
		{backups.ErrNotFound, gates.ErrBackupRunNotFound},
		{backups.ErrSourceNotFound, gates.ErrBackupSourceNotFound},
		{backups.ErrNoMethod, gates.ErrBackupNotConfigured},
		{backups.ErrRejected, gates.ErrBackupRejected},
		{backups.ErrForeign, gates.ErrBackupRunForeign},
	}
	for _, tt := range tests {
		if err := gatesBackupError(tt.err); !errors.Is(err, tt.want) || !errors.Is(err, tt.err) {
			t.Errorf("gatesBackupError(%v) = %v, want %v", tt.err, err, tt.want)
		}
	}
	if gatesBackupError(nil) != nil {
		t.Error("gatesBackupError(nil) != nil")
	}
}

func TestCatalogRunsBackups(t *testing.T) {
	t.Parallel()

	webhook := config.Gate{Type: config.GateBackup, Webhook: &config.GateWebhook{URL: "https://b.example"}}
	cnpg := config.Gate{Type: config.GateBackup, CNPG: "db/pg"}
	tests := []struct {
		gates []config.Gate
		want  bool
	}{
		{nil, false},
		{[]config.Gate{webhook}, false},
		{[]config.Gate{webhook, cnpg}, true},
	}
	for _, tt := range tests {
		catalog := config.Catalog{Apps: []config.App{{Name: "web", Gates: config.Gates{Before: tt.gates}}}}
		if got := catalogRunsBackups(catalog); got != tt.want {
			t.Errorf("catalogRunsBackups(%+v) = %v, want %v", tt.gates, got, tt.want)
		}
	}
}

func mapEnv(env map[string]string) LookupEnv {
	return func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	}
}
