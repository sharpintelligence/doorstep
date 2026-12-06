package backups_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/backups"
	"github.com/sharpintelligence/doorstep/internal/kube"
)

var _ backups.Client = (*kube.Client)(nil)

type response struct {
	status int
	body   string
}

type request struct {
	method string
	path   string
	query  string
	body   map[string]any
}

type fakeAPI struct {
	mu        sync.Mutex
	responses map[string]response
	requests  []request
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(data, &body)
	f.mu.Lock()
	f.requests = append(f.requests, request{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: body})
	resp, ok := f.responses[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	if !ok {
		resp = response{status: http.StatusNotFound, body: `{"kind":"Status","reason":"NotFound","code":404,"message":"not found"}`}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.status)
	_, _ = io.WriteString(w, resp.body)
}

func (f *fakeAPI) received() []request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]request(nil), f.requests...)
}

func newRunner(t *testing.T, responses map[string]response) (*backups.Runner, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{responses: responses}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	client, err := kube.New(kube.Config{Server: srv.URL}, kube.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("kube.New: %v", err)
	}
	runner, err := backups.New(client)
	if err != nil {
		t.Fatalf("backups.New: %v", err)
	}
	return runner, api
}

const (
	cronJobPath = "/apis/batch/v1/namespaces/db/cronjobs/nightly"
	jobsPath    = "/apis/batch/v1/namespaces/db/jobs"
	clusterPath = "/apis/postgresql.cnpg.io/v1/namespaces/db/clusters/pg"
	backupsPath = "/apis/postgresql.cnpg.io/v1/namespaces/db/backups"
	created     = `{"metadata":{"uid":"new"}}`
	exists      = `{"kind":"Status","reason":"AlreadyExists","code":409,"message":"already exists"}`
)

var labels = map[string]string{"app.kubernetes.io/managed-by": "doorstep", "doorstep/deployment": "44", "doorstep/run": "abc"}

const ownMetadata = `"metadata":{"labels":{"app":"pg-dump","app.kubernetes.io/managed-by":"doorstep","doorstep/deployment":"44","doorstep/run":"abc"}}`

func cronJobRun() backups.Run {
	return backups.Run{Kind: backups.KindCronJob, Namespace: "db", Source: "nightly", Name: "doorstep-44-backup-1", Labels: labels}
}

func cnpgRun() backups.Run {
	return backups.Run{Kind: backups.KindCNPG, Namespace: "db", Source: "pg", Name: "doorstep-44-backup-1", Labels: labels}
}

func TestNewRequiresClient(t *testing.T) {
	t.Parallel()
	if _, err := backups.New(nil); err == nil {
		t.Fatal("New(nil) succeeded")
	}
}

func TestStartCreatesJobFromCronJob(t *testing.T) {
	t.Parallel()

	runner, api := newRunner(t, map[string]response{
		"GET " + cronJobPath: {http.StatusOK, `{"metadata":{"uid":"cron-uid"},"spec":{"schedule":"0 3 * * *","jobTemplate":{
			"metadata":{"labels":{"app":"pg-dump","doorstep/deployment":"stale"},"annotations":{"note":"kept"}},
			"spec":{"backoffLimit":1,"template":{"spec":{"restartPolicy":"Never","containers":[{"name":"dump","image":"postgres:18"}]}}}}}}`},
		"POST " + jobsPath: {http.StatusCreated, created},
	})
	status, err := runner.Start(t.Context(), cronJobRun())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if status.State != backups.StateRunning {
		t.Errorf("state = %s, want running", status.State)
	}
	reqs := api.received()
	if len(reqs) != 2 || reqs[1].method != http.MethodPost || reqs[1].path != jobsPath {
		t.Fatalf("requests = %+v", reqs)
	}
	var want map[string]any
	if err := json.Unmarshal([]byte(`{
		"apiVersion":"batch/v1","kind":"Job",
		"metadata":{"name":"doorstep-44-backup-1","namespace":"db",
			"labels":{"app":"pg-dump","app.kubernetes.io/managed-by":"doorstep","doorstep/deployment":"44","doorstep/run":"abc"},
			"annotations":{"note":"kept","cronjob.kubernetes.io/instantiate":"manual"},
			"ownerReferences":[{"apiVersion":"batch/v1","kind":"CronJob","name":"nightly","uid":"cron-uid","controller":true,"blockOwnerDeletion":false}]},
		"spec":{"backoffLimit":1,"template":{"spec":{"restartPolicy":"Never","containers":[{"name":"dump","image":"postgres:18"}]}}}}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reqs[1].body, want) {
		t.Errorf("job = %v\nwant %v", reqs[1].body, want)
	}
}

func TestStartCreatesCloudNativePGBackup(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cluster string
		want    string
	}{
		{
			name:    "WAL archiver plugin",
			cluster: `{"spec":{"plugins":[{"name":"other","enabled":true},{"name":"barman-cloud.cloudnative-pg.io","isWALArchiver":true,"parameters":{"barmanObjectName":"garage"}}]}}`,
			want:    `{"cluster":{"name":"pg"},"method":"plugin","pluginConfiguration":{"name":"barman-cloud.cloudnative-pg.io"}}`,
		},
		{
			name:    "disabled plugin falls back to the object store",
			cluster: `{"spec":{"plugins":[{"name":"barman-cloud.cloudnative-pg.io","isWALArchiver":true,"enabled":false}],"backup":{"barmanObjectStore":{"destinationPath":"s3://b/"}}}}`,
			want:    `{"cluster":{"name":"pg"},"method":"barmanObjectStore"}`,
		},
		{
			name:    "volume snapshots",
			cluster: `{"spec":{"backup":{"volumeSnapshot":{"className":"csi"}}}}`,
			want:    `{"cluster":{"name":"pg"},"method":"volumeSnapshot"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner, api := newRunner(t, map[string]response{
				"GET " + clusterPath:  {http.StatusOK, tt.cluster},
				"POST " + backupsPath: {http.StatusCreated, created},
			})
			if _, err := runner.Start(t.Context(), cnpgRun()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			reqs := api.received()
			if len(reqs) != 2 {
				t.Fatalf("requests = %+v", reqs)
			}
			body := reqs[1].body
			if body["apiVersion"] != "postgresql.cnpg.io/v1" || body["kind"] != "Backup" {
				t.Errorf("manifest = %v", body)
			}
			meta := body["metadata"].(map[string]any)
			if meta["name"] != "doorstep-44-backup-1" || meta["namespace"] != "db" || meta["labels"].(map[string]any)["doorstep/deployment"] != "44" {
				t.Errorf("metadata = %v", meta)
			}
			spec, _ := json.Marshal(body["spec"])
			if string(spec) != tt.want {
				t.Errorf("spec = %s, want %s", spec, tt.want)
			}
		})
	}
}

func TestStartFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		run       backups.Run
		responses map[string]response
		wantIs    error
		want      string
	}{
		{name: "missing cronjob", run: cronJobRun(), wantIs: backups.ErrSourceNotFound, want: "CronJob db/nightly"},
		{name: "missing cluster", run: cnpgRun(), wantIs: backups.ErrSourceNotFound, want: "cluster db/pg"},
		{
			name:      "cluster without backups",
			run:       cnpgRun(),
			responses: map[string]response{"GET " + clusterPath: {http.StatusOK, `{"spec":{"backup":null}}`}},
			wantIs:    backups.ErrNoMethod,
		},
		{
			name:      "cronjob without template",
			run:       cronJobRun(),
			responses: map[string]response{"GET " + cronJobPath: {http.StatusOK, `{"spec":{}}`}},
			want:      "has no job template",
		},
		{
			name: "create forbidden",
			run:  cronJobRun(),
			responses: map[string]response{
				"GET " + cronJobPath: {http.StatusOK, `{"spec":{"jobTemplate":{"spec":{}}}}`},
				"POST " + jobsPath:   {http.StatusForbidden, `{"reason":"Forbidden","code":403,"message":"cannot create jobs"}`},
			},
			wantIs: kube.ErrForbidden,
			want:   "create Job db/doorstep-44-backup-1",
		},
		{name: "invalid run name", run: backups.Run{Kind: backups.KindCronJob, Namespace: "db", Source: "nightly", Name: "../x"}, want: "invalid reference"},
		{name: "unknown kind", run: backups.Run{Kind: "velero", Namespace: "db", Source: "nightly", Name: "x"}, want: "unknown kind"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner, _ := newRunner(t, tt.responses)
			_, err := runner.Start(t.Context(), tt.run)
			if err == nil {
				t.Fatal("Start succeeded, want an error")
			}
			if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
				t.Errorf("error = %v, want %v", err, tt.wantIs)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want it to mention %q", err, tt.want)
			}
		})
	}
}

func TestStartReadsExistingRun(t *testing.T) {
	t.Parallel()

	runner, api := newRunner(t, map[string]response{
		"GET " + cronJobPath:                        {http.StatusOK, `{"spec":{"jobTemplate":{"spec":{}}}}`},
		"POST " + jobsPath:                          {http.StatusConflict, exists},
		"GET " + jobsPath + "/doorstep-44-backup-1": {http.StatusOK, `{` + ownMetadata + `,"status":{"conditions":[{"type":"Complete","status":"True"}]}}`},
	})
	status, err := runner.Start(t.Context(), cronJobRun())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if status.State != backups.StateSucceeded {
		t.Errorf("state = %s, want succeeded", status.State)
	}
	if reqs := api.received(); len(reqs) != 3 {
		t.Errorf("requests = %+v, want create then read", reqs)
	}
}

func TestStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		run  backups.Run
		body string
		want backups.Status
	}{
		{name: "job running", run: cronJobRun(), body: `{"status":{"active":1,"failed":1}}`, want: backups.Status{State: backups.StateRunning, Detail: "1 active, 1 failed"}},
		{name: "job complete", run: cronJobRun(), body: `{"status":{"conditions":[{"type":"Complete","status":"True"}]}}`, want: backups.Status{State: backups.StateSucceeded}},
		{
			name: "job failed",
			run:  cronJobRun(),
			body: `{"status":{"conditions":[{"type":"Complete","status":"False"},{"type":"Failed","status":"True","reason":"BackoffLimitExceeded","message":"Job has reached the specified backoff limit"}]}}`,
			want: backups.Status{State: backups.StateFailed, Detail: "BackoffLimitExceeded: Job has reached the specified backoff limit"},
		},
		{name: "backup new", run: cnpgRun(), body: `{}`, want: backups.Status{State: backups.StateRunning, Detail: "new"}},
		{name: "backup running", run: cnpgRun(), body: `{"status":{"phase":"running"}}`, want: backups.Status{State: backups.StateRunning, Detail: "running"}},
		{name: "backup completed", run: cnpgRun(), body: `{"status":{"phase":"completed"}}`, want: backups.Status{State: backups.StateSucceeded}},
		{name: "backup failed", run: cnpgRun(), body: `{"status":{"phase":"failed","error":"no space left"}}`, want: backups.Status{State: backups.StateFailed, Detail: "failed: no space left"}},
		{name: "backup WAL archiving failing", run: cnpgRun(), body: `{"status":{"phase":"walArchivingFailing"}}`, want: backups.Status{State: backups.StateFailed, Detail: "walArchivingFailing"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := jobsPath
			if tt.run.Kind == backups.KindCNPG {
				path = backupsPath
			}
			var object map[string]any
			if err := json.Unmarshal([]byte(tt.body), &object); err != nil {
				t.Fatal(err)
			}
			object["metadata"] = map[string]any{"labels": labels}
			body, _ := json.Marshal(object)
			runner, _ := newRunner(t, map[string]response{"GET " + path + "/doorstep-44-backup-1": {http.StatusOK, string(body)}})
			got, err := runner.Status(t.Context(), tt.run)
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if got != tt.want {
				t.Errorf("Status = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestStartRefusesAnotherRunsObject(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		metadata string
	}{
		{name: "different run id", metadata: `"metadata":{"labels":{"app.kubernetes.io/managed-by":"doorstep","doorstep/deployment":"44","doorstep/run":"old"}}`},
		{name: "no labels", metadata: `"metadata":{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner, _ := newRunner(t, map[string]response{
				"GET " + clusterPath:                           {http.StatusOK, `{"spec":{"backup":{"volumeSnapshot":{}}}}`},
				"POST " + backupsPath:                          {http.StatusConflict, exists},
				"GET " + backupsPath + "/doorstep-44-backup-1": {http.StatusOK, `{` + tt.metadata + `,"status":{"phase":"completed"}}`},
			})
			status, err := runner.Start(t.Context(), cnpgRun())
			if !errors.Is(err, backups.ErrForeign) {
				t.Fatalf("Start = %+v, %v; want ErrForeign", status, err)
			}
		})
	}
}

func TestStartRejectedRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		code     int
		rejected bool
	}{
		{http.StatusBadRequest, true},
		{http.StatusUnprocessableEntity, true},
		{http.StatusForbidden, false},
		{http.StatusTooManyRequests, false},
		{http.StatusInternalServerError, false},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.code), func(t *testing.T) {
			t.Parallel()
			runner, _ := newRunner(t, map[string]response{
				"GET " + cronJobPath: {http.StatusOK, `{"spec":{"jobTemplate":{"spec":{}}}}`},
				"POST " + jobsPath:   {tt.code, `{"code":` + strconv.Itoa(tt.code) + `,"message":"denied by policy"}`},
			})
			_, err := runner.Start(t.Context(), cronJobRun())
			if err == nil || errors.Is(err, backups.ErrRejected) != tt.rejected || !strings.Contains(err.Error(), "denied by policy") {
				t.Errorf("Start error = %v, want rejected %v", err, tt.rejected)
			}
		})
	}
}

func TestStatusNotFound(t *testing.T) {
	t.Parallel()
	runner, _ := newRunner(t, nil)
	_, err := runner.Status(t.Context(), cronJobRun())
	if !errors.Is(err, backups.ErrNotFound) || !strings.Contains(err.Error(), "Job db/doorstep-44-backup-1") {
		t.Errorf("Status error = %v, want ErrNotFound naming the Job", err)
	}
}
