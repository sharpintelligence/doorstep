package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/api"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/promote"
	"github.com/sharpintelligence/doorstep/internal/store"
)

type fakePromotions struct {
	pending    promote.Pending
	pendingErr error
	pull       *promote.PullRequest
	pullErr    error
}

func (f *fakePromotions) Pending(_ context.Context, t core.Target) (promote.Pending, error) {
	if t.App != "ntfy" {
		return promote.Pending{}, fmt.Errorf("%w: %s", promote.ErrNotPromoted, t)
	}
	return f.pending, f.pendingErr
}

func (f *fakePromotions) MergedPullRequest(context.Context, core.Deployment) (promote.PullRequest, bool, error) {
	if f.pull == nil {
		return promote.PullRequest{}, false, f.pullErr
	}
	return *f.pull, true, nil
}

func TestPending(t *testing.T) {
	t.Parallel()

	carried := promote.Pending{
		Branch: "deploy/ntfy", Main: "main", Head: otherSHA,
		Carries: core.Commit{Repository: "example-user/homelab", SHA: testSHA}, MainHead: otherSHA,
		Files: []string{"kubernetes/apps/ntfy/app.yaml"}, Truncated: true,
	}
	tests := []struct {
		name       string
		target     string
		pending    promote.Pending
		err        error
		wantStatus int
		wantCode   string
		want       map[string]any
	}{
		{
			name: "files pending", target: "/api/v1/apps/ntfy/pending", pending: carried, wantStatus: http.StatusOK,
			want: map[string]any{
				"app": "ntfy", "deploy_branch": "deploy/ntfy", "deploy_head": otherSHA, "main_branch": "main", "main_head": otherSHA,
				"carries": map[string]any{"repository": "example-user/homelab", "sha": testSHA},
				"files":   []any{"kubernetes/apps/ntfy/app.yaml"}, "truncated": true,
			},
		},
		{
			name: "no deploy branch", target: "/api/v1/apps/ntfy/pending", pending: promote.Pending{Branch: "deploy/ntfy", Main: "main"}, wantStatus: http.StatusOK,
			want: map[string]any{"app": "ntfy", "deploy_branch": "deploy/ntfy", "main_branch": "main", "files": []any{}, "truncated": false},
		},
		{name: "image app", target: "/api/v1/apps/blog/pending", wantStatus: http.StatusNotFound, wantCode: "not_found"},
		{name: "github down", target: "/api/v1/apps/ntfy/pending", err: errors.New("github down"), wantStatus: http.StatusServiceUnavailable, wantCode: "unavailable"},
		{name: "query parameters", target: "/api/v1/apps/ntfy/pending?verbose=1", wantStatus: http.StatusBadRequest, wantCode: "invalid_request"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakePromotions{pending: tt.pending, pendingErr: tt.err}
			rec := serveHistory(t, api.Options{Promotions: f}, http.MethodGet, tt.target)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.wantStatus, rec.Body.String())
			}
			assertHeaders(t, rec)
			body := decode(t, rec)
			if tt.wantCode != "" {
				if got := body["error"].(map[string]any)["code"]; got != tt.wantCode {
					t.Errorf("code = %v, want %s", got, tt.wantCode)
				}
				if tt.wantStatus == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") == "" {
					t.Error("503 without Retry-After")
				}
				return
			}
			if !reflect.DeepEqual(body, tt.want) {
				t.Errorf("body = %v, want %v", body, tt.want)
			}
		})
	}

	if rec := serveHistory(t, api.Options{Promotions: &fakePromotions{}}, http.MethodPost, "/api/v1/apps/ntfy/pending"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST pending = %d, want 405", rec.Code)
	}
	if rec := serveHistory(t, api.Options{}, http.MethodGet, "/api/v1/apps/ntfy/pending"); rec.Code != http.StatusNotFound {
		t.Errorf("GET pending without promoted apps = %d, want 404", rec.Code)
	}
}

func TestDeploymentPullRequest(t *testing.T) {
	t.Parallel()

	history := &fakeHistory{history: store.DeploymentHistory{Deployment: core.Deployment{ID: 7, Target: core.AppTarget("ntfy"), Commit: core.Commit{Repository: "example-user/homelab", SHA: testSHA}}}}
	tests := []struct {
		name       string
		promotions api.Promotions
		want       any
	}{
		{name: "merged pull request", promotions: &fakePromotions{pull: &promote.PullRequest{Number: 12, URL: "https://github.com/example-user/homelab/pull/12"}}, want: map[string]any{"number": float64(12), "url": "https://github.com/example-user/homelab/pull/12"}},
		{name: "none", promotions: &fakePromotions{}},
		{name: "github down", promotions: &fakePromotions{pullErr: errors.New("github down")}},
		{name: "no promoted apps"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := serveHistory(t, api.Options{History: history, Promotions: tt.promotions}, http.MethodGet, "/api/v1/deployments/7")
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
			}
			if got := decode(t, rec)["pull_request"]; !reflect.DeepEqual(got, tt.want) {
				t.Errorf("pull_request = %v, want %v", got, tt.want)
			}
		})
	}
}
