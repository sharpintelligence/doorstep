package api

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/delegatedmerge"
)

const (
	mergeURL  = "/api/v1/repos/example-user/homelab/pulls/7/merge"
	baseSHA   = "fedcba9876543210fedcba9876543210fedcba98"
	mergeBody = `{"head_sha":"` + gateSHA + `","base_sha":"` + baseSHA + `","reason":"reviewed","policy_version":"v1","evidence_url":"https://reviews.example.com/1","migration":true}`
)

type fakeMerges struct {
	merged   []delegatedmerge.Request
	rejected []string
	err      error
}

func (f *fakeMerges) Merge(_ context.Context, req delegatedmerge.Request) (delegatedmerge.Result, error) {
	f.merged = append(f.merged, req)
	if f.err != nil {
		return delegatedmerge.Result{}, f.err
	}
	return delegatedmerge.Result{
		Repository: req.Repository, PullRequest: req.PullRequest, HeadSHA: req.HeadSHA, MergeCommitSHA: strings.Repeat("a", 40), MergedOntoSHA: req.BaseSHA, Migration: req.Migration,
	}, nil
}

func (f *fakeMerges) Reject(_ context.Context, _ delegatedmerge.Request, message string) error {
	f.rejected = append(f.rejected, message)
	if f.err != nil {
		return f.err
	}
	return &delegatedmerge.Refusal{Code: delegatedmerge.CodeInvalidRequest, Message: message}
}

func TestMergePullRequest(t *testing.T) {
	t.Parallel()

	merges := &fakeMerges{}
	h := New(Options{Merges: merges, Authenticator: roleAuth{role: core.RoleViewer}})
	rec := do(t, h, request{method: http.MethodPost, path: mergeURL, body: mergeBody})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"repository": "example-user/homelab", "pull_request": float64(7), "head_sha": gateSHA,
		"merge_commit_sha": strings.Repeat("a", 40), "merged_onto_sha": baseSHA, "already_merged": false, "migration": true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("response = %v, want %v", got, want)
	}
	wantReq := delegatedmerge.Request{
		Repository: "example-user/homelab", PullRequest: 7, HeadSHA: gateSHA, BaseSHA: baseSHA, Reason: "reviewed", PolicyVersion: "v1",
		EvidenceURL: "https://reviews.example.com/1", Migration: true, Actor: alice, Role: core.RoleViewer,
	}
	if len(merges.merged) != 1 || merges.merged[0] != wantReq {
		t.Errorf("requests = %+v, want %+v", merges.merged, wantReq)
	}
}

func TestMergePullRequestErrors(t *testing.T) {
	t.Parallel()

	refusal := func(code delegatedmerge.Code) error {
		return &delegatedmerge.Refusal{Code: code, Message: "no", Cause: errBoom}
	}
	tests := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantRetry  string
	}{
		{"invalid", refusal(delegatedmerge.CodeInvalidRequest), http.StatusBadRequest, "invalid_request", ""},
		{"forbidden", refusal(delegatedmerge.CodeForbidden), http.StatusForbidden, "forbidden", ""},
		{"not found", refusal(delegatedmerge.CodeNotFound), http.StatusNotFound, "not_found", ""},
		{"unavailable", refusal(delegatedmerge.CodeUnavailable), http.StatusServiceUnavailable, "unavailable", unavailableRetryAfter},
		{"refused", refusal(delegatedmerge.CodeHeadMoved), http.StatusConflict, "head_moved", ""},
		{"app not installed", refusal(delegatedmerge.CodeNotInstalled), http.StatusConflict, "app_not_installed", ""},
		{"workflows not permitted", refusal(delegatedmerge.CodeWorkflowsNotAllowed), http.StatusConflict, "workflows_not_permitted", ""},
		{"base moved", refusal(delegatedmerge.CodeBaseMoved), http.StatusConflict, "base_moved", ""},
		{"merged onto a moved base", refusal(delegatedmerge.CodeMergedMovedBase), http.StatusConflict, "merged_onto_moved_base", ""},
		{"not recorded", errBoom, http.StatusInternalServerError, "internal", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := New(Options{Merges: &fakeMerges{err: tt.err}, Authenticator: roleAuth{role: core.RoleViewer}})
			rec := do(t, h, request{method: http.MethodPost, path: mergeURL, body: mergeBody})
			if rec.Code != tt.wantStatus || errorCode(t, rec) != tt.wantCode || rec.Header().Get("Retry-After") != tt.wantRetry {
				t.Errorf("response = %d %v %s, want %d %s", rec.Code, rec.Header(), rec.Body, tt.wantStatus, tt.wantCode)
			}
			if strings.Contains(rec.Body.String(), "hunter2") {
				t.Errorf("response leaks the cause: %s", rec.Body)
			}
		})
	}
}

func TestMergePullRequestRecordsUnreadableRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		req        request
		wantStatus int
		wantCode   string
	}{
		{"malformed", request{path: mergeURL, body: `{`}, http.StatusBadRequest, "invalid_request"},
		{"empty", request{path: mergeURL, contentType: "application/json"}, http.StatusBadRequest, "invalid_request"},
		{"unknown field", request{path: mergeURL, body: `{"force":true}`}, http.StatusBadRequest, "invalid_request"},
		{"not JSON", request{path: mergeURL, body: mergeBody, contentType: "text/plain"}, http.StatusUnsupportedMediaType, "unsupported_media_type"},
		{"too large", request{path: mergeURL, body: `{"reason":"` + strings.Repeat("a", MaxRequestBytes) + `"}`}, http.StatusRequestEntityTooLarge, "invalid_request"},
		{"number not a number", request{path: strings.Replace(mergeURL, "/7/", "/seven/", 1), body: mergeBody}, http.StatusBadRequest, "invalid_request"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			merges := &fakeMerges{}
			h := New(Options{Merges: merges, Authenticator: roleAuth{role: core.RoleViewer}})
			tt.req.method = http.MethodPost
			rec := do(t, h, tt.req)
			if rec.Code != tt.wantStatus || errorCode(t, rec) != tt.wantCode {
				t.Errorf("response = %d %s, want %d %s", rec.Code, rec.Body, tt.wantStatus, tt.wantCode)
			}
			if len(merges.merged) != 0 || len(merges.rejected) != 1 {
				t.Errorf("merged %d, rejected %v, want one rejection", len(merges.merged), merges.rejected)
			}
		})
	}
}

func TestMergePullRequestChecksTheCallerOfUnreadableRequests(t *testing.T) {
	t.Parallel()

	merges := &fakeMerges{err: &delegatedmerge.Refusal{Code: delegatedmerge.CodeForbidden, Message: "no"}}
	h := New(Options{Merges: merges, Authenticator: roleAuth{role: core.RoleViewer}})
	rec := do(t, h, request{method: http.MethodPost, path: mergeURL, body: `{`})
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d: %s, want 403", rec.Code, rec.Body)
	}
}

func TestMergePullRequestRoute(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		opts       Options
		method     string
		wantStatus int
	}{
		{"off without configuration", Options{Authenticator: fakeAuth{}}, http.MethodPost, http.StatusNotFound},
		{"off without authentication", Options{Merges: &fakeMerges{}}, http.MethodPost, http.StatusNotFound},
		{"unauthenticated", Options{Merges: &fakeMerges{}, Authenticator: rejectAll{}}, http.MethodPost, http.StatusUnauthorized},
		{"wrong method", Options{Merges: &fakeMerges{}, Authenticator: fakeAuth{}}, http.MethodPut, http.StatusMethodNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := do(t, New(tt.opts), request{method: tt.method, path: mergeURL, body: mergeBody})
			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d: %s, want %d", rec.Code, rec.Body, tt.wantStatus)
			}
		})
	}
}
