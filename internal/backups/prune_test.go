package backups_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/backups"
)

var pruneSelector = map[string]string{"app.kubernetes.io/managed-by": "doorstep", "doorstep/app": "blog"}

const ownLabels = `{"app.kubernetes.io/managed-by":"doorstep","doorstep/app":"blog","doorstep/run":"r"}`

type listed struct {
	name, created, labels, cluster, method, phase string
	deleting                                      bool
}

func own(name, created string) listed {
	return listed{name: name, created: created, labels: ownLabels, cluster: "pg", method: "barmanObjectStore", phase: "completed"}
}

func backupList(items ...listed) string {
	parts := make([]string, len(items))
	for i, b := range items {
		deletion := ""
		if b.deleting {
			deletion = `,"deletionTimestamp":"2026-12-05T00:00:00Z"`
		}
		parts[i] = fmt.Sprintf(`{"metadata":{"name":%q,"uid":"uid-%s","creationTimestamp":%q,"labels":%s%s},"spec":{"cluster":{"name":%q},"method":%q},"status":{"phase":%q}}`,
			b.name, b.name, b.created, b.labels, deletion, b.cluster, b.method, b.phase)
	}
	return `{"items":[` + strings.Join(parts, ",") + `]}`
}

func pruneRequest(keep int) backups.Prune {
	return backups.Prune{Namespace: "db", Cluster: "pg", Current: "current", Selector: pruneSelector, Keep: keep}
}

func deletes(api *fakeAPI) ([]string, []string) {
	var names, uids []string
	for _, req := range api.received() {
		if req.method != http.MethodDelete {
			continue
		}
		names = append(names, strings.TrimPrefix(req.path, backupsPath+"/"))
		pre, _ := req.body["preconditions"].(map[string]any)
		uid, _ := pre["uid"].(string)
		policy, _ := req.body["propagationPolicy"].(string)
		uids = append(uids, uid+" "+policy)
	}
	return names, uids
}

func TestPruneDeletesOwnCompletedBackupsBeyondKeep(t *testing.T) {
	t.Parallel()

	foreign := own("foreign", "2026-11-01T00:00:00Z")
	foreign.labels = `{"app.kubernetes.io/managed-by":"someone-else","doorstep/app":"blog"}`
	otherApp := own("other-app", "2026-11-01T00:00:00Z")
	otherApp.labels = `{"app.kubernetes.io/managed-by":"doorstep","doorstep/app":"shop"}`
	unlabelled := own("unlabelled", "2026-11-01T00:00:00Z")
	unlabelled.labels = `{}`
	otherCluster := own("other-cluster", "2026-11-01T00:00:00Z")
	otherCluster.cluster = "pg2"
	running := own("running", "2026-11-01T00:00:00Z")
	running.phase = "running"
	failed := own("failed", "2026-11-01T00:00:00Z")
	failed.phase = "failed"
	snapshot := own("snapshot", "2026-11-01T00:00:00Z")
	snapshot.method = "volumeSnapshot"
	deleting := own("deleting", "2026-11-01T00:00:00Z")
	deleting.deleting = true
	plugin := own("plugin-old", "2026-11-04T00:00:00Z")
	plugin.method = "plugin"

	runner, api := newRunner(t, map[string]response{
		"GET " + backupsPath: {http.StatusOK, backupList(
			own("oldest", "2026-11-02T00:00:00Z"),
			own("current", "2026-12-05T00:00:00Z"),
			foreign, otherApp, unlabelled, otherCluster, running, failed, snapshot, deleting,
			own("newer", "2026-12-04T00:00:00Z"),
			plugin,
			own("middle", "2026-12-01T00:00:00Z"),
		)},
		"DELETE " + backupsPath + "/oldest":     {http.StatusOK, `{}`},
		"DELETE " + backupsPath + "/plugin-old": {http.StatusOK, `{}`},
	})
	result, err := runner.Prune(t.Context(), pruneRequest(3))
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if want := []string{"plugin-old", "oldest"}; !reflect.DeepEqual(result.Deleted, want) {
		t.Errorf("deleted = %v, want %v", result.Deleted, want)
	}
	names, uids := deletes(api)
	if want := []string{"plugin-old", "oldest"}; !reflect.DeepEqual(names, want) {
		t.Errorf("DELETE requests = %v, want %v", names, want)
	}
	if want := []string{"uid-plugin-old Orphan", "uid-oldest Orphan"}; !reflect.DeepEqual(uids, want) {
		t.Errorf("delete options = %v, want %v", uids, want)
	}
	query, _ := url.ParseQuery(api.received()[0].query)
	if got := query.Get("labelSelector"); got != "app.kubernetes.io/managed-by=doorstep,doorstep/app=blog" {
		t.Errorf("labelSelector = %q", got)
	}
}

func TestPruneNeverDeletesTheCurrentBackup(t *testing.T) {
	t.Parallel()

	runner, api := newRunner(t, map[string]response{
		"GET " + backupsPath: {http.StatusOK, backupList(
			own("current", "2026-10-01T00:00:00Z"),
			own("newer", "2026-12-04T00:00:00Z"),
		)},
	})
	result, err := runner.Prune(t.Context(), pruneRequest(1))
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(result.Deleted) != 0 {
		t.Errorf("deleted = %v, want none", result.Deleted)
	}
	if names, _ := deletes(api); len(names) != 0 {
		t.Errorf("DELETE requests = %v", names)
	}
}

func TestPruneSkips(t *testing.T) {
	t.Parallel()

	snapshot := own("current", "2026-12-05T00:00:00Z")
	snapshot.method = "volumeSnapshot"
	tests := []struct {
		name     string
		list     string
		keep     int
		wantSkip string
		wantErr  error
	}{
		{name: "volume snapshot", list: backupList(snapshot, own("old", "2026-11-01T00:00:00Z")), keep: 1, wantSkip: "method volumeSnapshot is not pruned"},
		{name: "keep zero", list: backupList(own("current", "2026-12-05T00:00:00Z"), own("old", "2026-11-01T00:00:00Z")), keep: 0, wantSkip: "keep is 0"},
		{name: "current not listed", list: backupList(own("old", "2026-11-01T00:00:00Z")), keep: 1, wantErr: backups.ErrCurrentNotListed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runner, api := newRunner(t, map[string]response{"GET " + backupsPath: {http.StatusOK, tt.list}})
			result, err := runner.Prune(t.Context(), pruneRequest(tt.keep))
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Prune error = %v, want %v", err, tt.wantErr)
			}
			if result.Skipped != tt.wantSkip || len(result.Deleted) != 0 {
				t.Errorf("result = %+v, want skipped %q", result, tt.wantSkip)
			}
			if names, _ := deletes(api); len(names) != 0 {
				t.Errorf("DELETE requests = %v", names)
			}
		})
	}
}

func TestPruneContinuesPastFailedDeletes(t *testing.T) {
	t.Parallel()

	runner, _ := newRunner(t, map[string]response{
		"GET " + backupsPath: {http.StatusOK, backupList(
			own("current", "2026-12-05T00:00:00Z"),
			own("forbidden", "2026-11-03T00:00:00Z"),
			own("gone", "2026-11-02T00:00:00Z"),
			own("old", "2026-11-01T00:00:00Z"),
		)},
		"DELETE " + backupsPath + "/forbidden": {http.StatusForbidden, `{"kind":"Status","code":403,"message":"forbidden"}`},
		"DELETE " + backupsPath + "/old":       {http.StatusOK, `{}`},
	})
	result, err := runner.Prune(t.Context(), pruneRequest(1))
	if err == nil || !strings.Contains(err.Error(), "delete Backup db/forbidden") {
		t.Fatalf("Prune error = %v, want the forbidden delete", err)
	}
	if want := []string{"old"}; !reflect.DeepEqual(result.Deleted, want) {
		t.Errorf("deleted = %v, want %v", result.Deleted, want)
	}
}

func TestPruneRejectsUnsafeRequests(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*backups.Prune){
		"no selector":       func(p *backups.Prune) { p.Selector = nil },
		"selector syntax":   func(p *backups.Prune) { p.Selector = map[string]string{"doorstep/app": "blog,app=x"} },
		"empty label value": func(p *backups.Prune) { p.Selector = map[string]string{"doorstep/app": ""} },
		"negative keep":     func(p *backups.Prune) { p.Keep = -1 },
		"no current":        func(p *backups.Prune) { p.Current = "" },
		"cluster path":      func(p *backups.Prune) { p.Cluster = "../pg" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			runner, api := newRunner(t, nil)
			p := pruneRequest(3)
			mutate(&p)
			if _, err := runner.Prune(t.Context(), p); err == nil {
				t.Fatal("Prune succeeded")
			}
			if reqs := api.received(); len(reqs) != 0 {
				t.Errorf("requests = %v, want none", reqs)
			}
		})
	}
}

func TestPruneListFailure(t *testing.T) {
	t.Parallel()

	runner, _ := newRunner(t, map[string]response{"GET " + backupsPath: {http.StatusForbidden, `{"kind":"Status","code":403,"message":"forbidden"}`}})
	if _, err := runner.Prune(t.Context(), pruneRequest(3)); err == nil || !strings.Contains(err.Error(), "list Backups in db") {
		t.Fatalf("Prune error = %v", err)
	}
}
