package api_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/api"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

type fakeSkipped struct {
	mu      sync.Mutex
	filters []store.SkippedCommitFilter
	commits []core.TrackedCommit
	err     error
}

func (f *fakeSkipped) ListSkippedCommits(_ context.Context, filter store.SkippedCommitFilter) ([]core.TrackedCommit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filters = append(f.filters, filter)
	return f.commits, f.err
}

var webBranch = core.FollowedBranch{Target: core.AppTarget("web"), Repository: "acme/web", Branch: "main"}

func webSource(app string) (core.FollowedBranch, bool) {
	return webBranch, app == "web"
}

func skippedOptions(f *fakeSkipped) api.Options {
	return api.Options{Skipped: f, AppSources: webSource}
}

func TestListSkipped(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, 3, 1, 12, 0, 0, 0, time.FixedZone("CET", 3600))
	f := &fakeSkipped{commits: []core.TrackedCommit{
		{Commit: core.Commit{Repository: "acme/web", SHA: testSHA}, PushedBy: "octocat", SkippedAt: &at, SkipReason: "only ignored paths changed since 0123456789ab (2 files)"},
		{Commit: core.Commit{Repository: "acme/web", SHA: otherSHA}, SkippedAt: &at, SkipReason: "docs only"},
	}}
	rec := serveHistory(t, skippedOptions(f), http.MethodGet, "/api/v1/apps/web/skipped?limit=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	assertHeaders(t, rec)
	assertJSON(t, rec.Body.Bytes(), `{"items": [
		{"commit": {"repository": "acme/web", "sha": "`+testSHA+`"}, "reason": "only ignored paths changed since 0123456789ab (2 files)", "pushed_by": "octocat", "skipped_at": "2026-03-01T11:00:00Z"},
		{"commit": {"repository": "acme/web", "sha": "`+otherSHA+`"}, "reason": "docs only", "skipped_at": "2026-03-01T11:00:00Z"}
	], "next_cursor": "2026-03-01T11:00:00Z"}`)
	if len(f.filters) != 1 || f.filters[0] != (store.SkippedCommitFilter{Branch: webBranch, Limit: 2}) {
		t.Errorf("filters = %+v, want the configured branch with limit 2", f.filters)
	}
}

func TestListSkippedDefaultsAndEmpty(t *testing.T) {
	t.Parallel()

	f := &fakeSkipped{}
	rec := serveHistory(t, skippedOptions(f), http.MethodGet, "/api/v1/apps/web/skipped")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	assertJSON(t, rec.Body.Bytes(), `{"items": []}`)
	if len(f.filters) != 1 || f.filters[0].Limit != store.DefaultPageSize {
		t.Errorf("filters = %+v, want the default limit", f.filters)
	}
}

func TestListSkippedRejectsBadRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		method  string
		target  string
		status  int
		code    string
		message string
	}{
		{name: "unknown app", method: http.MethodGet, target: "/api/v1/apps/nope/skipped", status: http.StatusNotFound, code: "not_found", message: "not configured"},
		{name: "unknown parameter", method: http.MethodGet, target: "/api/v1/apps/web/skipped?page=3", status: http.StatusBadRequest, code: "invalid_request", message: `"page"`},
		{name: "bad cursor", method: http.MethodGet, target: "/api/v1/apps/web/skipped?cursor=3", status: http.StatusBadRequest, code: "invalid_request", message: "cursor"},
		{name: "limit zero", method: http.MethodGet, target: "/api/v1/apps/web/skipped?limit=0", status: http.StatusBadRequest, code: "invalid_request", message: "limit"},
		{name: "limit too large", method: http.MethodGet, target: "/api/v1/apps/web/skipped?limit=201", status: http.StatusBadRequest, code: "invalid_request", message: "limit"},
		{name: "limit not a number", method: http.MethodGet, target: "/api/v1/apps/web/skipped?limit=ten", status: http.StatusBadRequest, code: "invalid_request", message: "limit"},
		{name: "limit twice", method: http.MethodGet, target: "/api/v1/apps/web/skipped?limit=1&limit=2", status: http.StatusBadRequest, code: "invalid_request", message: "limit"},
		{name: "post", method: http.MethodPost, target: "/api/v1/apps/web/skipped", status: http.StatusMethodNotAllowed, code: "method_not_allowed", message: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeSkipped{}
			rec := serveHistory(t, skippedOptions(f), tt.method, tt.target)
			assertError(t, rec, tt.status, tt.code, tt.message)
			if len(f.filters) != 0 {
				t.Errorf("store read %+v for a rejected request", f.filters)
			}
		})
	}
}

func TestListSkippedHidesStoreErrors(t *testing.T) {
	t.Parallel()

	rec := serveHistory(t, skippedOptions(&fakeSkipped{err: errors.New("connection refused to db.internal")}), http.MethodGet, "/api/v1/apps/web/skipped")
	assertError(t, rec, http.StatusInternalServerError, "internal", "internal error")
	if body := rec.Body.String(); strings.Contains(body, "db.internal") {
		t.Errorf("response leaks the store error: %s", body)
	}
}

func TestListSkippedNeedsAStoreAndSources(t *testing.T) {
	t.Parallel()

	for name, opts := range map[string]api.Options{
		"no store":   {AppSources: webSource},
		"no sources": {Skipped: &fakeSkipped{}},
	} {
		rec := serveHistory(t, opts, http.MethodGet, "/api/v1/apps/web/skipped")
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", name, rec.Code)
		}
	}
}

func TestListSkippedPagesWithACursor(t *testing.T) {
	t.Parallel()

	first := time.Date(2026, 3, 1, 12, 0, 0, 123456000, time.UTC)
	second := first.Add(-time.Hour)
	f := &fakeSkipped{commits: []core.TrackedCommit{
		{Commit: core.Commit{Repository: "acme/web", SHA: testSHA}, SkippedAt: &first, SkipReason: "docs only"},
		{Commit: core.Commit{Repository: "acme/web", SHA: otherSHA}, SkippedAt: &second, SkipReason: "docs only"},
	}}
	rec := serveHistory(t, skippedOptions(f), http.MethodGet, "/api/v1/apps/web/skipped?limit=2")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"next_cursor":"2026-03-01T11:00:00.123456Z"`) {
		t.Fatalf("body = %s, want next_cursor at the last item", rec.Body.String())
	}

	rec = serveHistory(t, skippedOptions(f), http.MethodGet, "/api/v1/apps/web/skipped?limit=5&cursor=2026-03-01T11:00:00.123456Z")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "next_cursor") {
		t.Errorf("body = %s, want no next_cursor on a short page", rec.Body.String())
	}
	if got := f.filters[1].Until; !got.Equal(second) {
		t.Errorf("until = %v, want %v", got, second)
	}

	rec = serveHistory(t, skippedOptions(f), http.MethodGet, "/api/v1/apps/web/skipped?cursor=yesterday")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad cursor status = %d, want 400", rec.Code)
	}
}
