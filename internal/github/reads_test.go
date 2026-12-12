package github

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
)

type conditionRecorder struct {
	mu   sync.Mutex
	sent []string
}

func (c *conditionRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && req.URL.Path != "/repos/acme/gitops/installation" {
		c.mu.Lock()
		c.sent = append(c.sent, req.Header.Get("If-None-Match"))
		c.mu.Unlock()
	}
	return http.DefaultTransport.RoundTrip(req)
}

func (c *conditionRecorder) conditions() []bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]bool, 0, len(c.sent))
	for _, etag := range c.sent {
		out = append(out, etag != "")
	}
	return out
}

type readsFixture struct {
	srv      *githubtest.Server
	repo     *githubtest.Repo
	app      *App
	recorder *conditionRecorder
}

func newReadsFixture(t *testing.T) *readsFixture {
	t.Helper()
	srv := githubtest.NewServer(t)
	f := &readsFixture{srv: srv, repo: srv.AddRepo("acme", "gitops", 9), recorder: &conditionRecorder{}}
	f.repo.Commit("main", "seed", map[string]string{"README.md": "hello\n"})
	app, err := New(Options{AppID: srv.AppID, PrivateKey: srv.PrivateKey, BaseURL: srv.URL, HTTPClient: &http.Client{Transport: f.recorder}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	f.app = app
	return f
}

func (f *readsFixture) open(t *testing.T, permissions Permissions) *Repo {
	t.Helper()
	repo, err := f.app.Repo(t.Context(), "acme", "gitops", permissions)
	if err != nil {
		t.Fatalf("Repo: %v", err)
	}
	return repo
}

func TestConditionalReadsAreAnsweredNotModified(t *testing.T) {
	t.Parallel()

	f := newReadsFixture(t)
	repo := f.open(t, WriteGitOps)
	main, _ := f.repo.BranchSHA("main")
	for range 3 {
		if got, err := repo.BranchSHA(t.Context(), "main"); err != nil || got != main {
			t.Fatalf("BranchSHA = %q, %v, want %s", got, err, main)
		}
	}
	if got := f.srv.Usage(9); got != (githubtest.Usage{Requests: 3, Charged: 1, NotModified: 2}) {
		t.Errorf("usage = %+v, want one full read and two 304s", got)
	}

	moved := f.repo.Commit("main", "change", map[string]string{"README.md": "bye\n"})
	if got, err := repo.BranchSHA(t.Context(), "main"); err != nil || got != moved {
		t.Fatalf("BranchSHA after a push = %q, %v, want %s", got, err, moved)
	}
	if got := f.srv.Usage(9); got.Charged != 2 {
		t.Errorf("usage = %+v, want the changed ref read in full", got)
	}
}

func TestConditionalReadsKeepTokenScopesApart(t *testing.T) {
	t.Parallel()

	f := newReadsFixture(t)
	for _, permissions := range []Permissions{WriteGitOps, ReadRepository, WriteGitOps, ReadRepository} {
		if _, err := f.open(t, permissions).BranchSHA(t.Context(), "main"); err != nil {
			t.Fatalf("BranchSHA: %v", err)
		}
	}
	if got, want := f.recorder.conditions(), []bool{false, false, true, true}; !slices.Equal(got, want) {
		t.Errorf("conditional requests = %v, want %v: a token scope never revalidates another scope's read", got, want)
	}
}

func TestSharedReadsLastUntilAWrite(t *testing.T) {
	t.Parallel()

	f := newReadsFixture(t)
	repo := f.open(t, WriteGitOps)
	reader := f.open(t, ReadRepository)
	cycle := ShareReads(t.Context())
	heads := func() map[string]string {
		t.Helper()
		heads, err := reader.BranchHeads(cycle, "deploy/")
		if err != nil {
			t.Fatalf("BranchHeads: %v", err)
		}
		return heads
	}
	main, _ := f.repo.BranchSHA("main")
	if got := heads(); len(got) != 0 {
		t.Fatalf("heads = %v, want none", got)
	}
	f.repo.CreateBranch("deploy/blog", "main")
	if got := heads(); len(got) != 0 {
		t.Errorf("heads = %v, want the cycle's first read", got)
	}
	if requests := f.srv.Usage(9).Requests; requests != 1 {
		t.Errorf("requests = %d, want 1 in the cycle", requests)
	}
	if err := repo.CreateBranch(t.Context(), "deploy/api", main); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	if got, want := heads(), map[string]string{"deploy/blog": main, "deploy/api": main}; !maps.Equal(got, want) {
		t.Errorf("heads after doorstep wrote to the repository = %v, want %v", got, want)
	}
}

func TestBranchHeads(t *testing.T) {
	t.Parallel()

	f := newReadsFixture(t)
	main, _ := f.repo.BranchSHA("main")
	f.repo.CreateBranch("deploy/blog", "main")
	f.repo.CreateBranch("deploy/api", "main")
	f.repo.CreateBranch("deployments", "main")
	heads, err := f.open(t, WriteGitOps).BranchHeads(t.Context(), "deploy/")
	if err != nil {
		t.Fatalf("BranchHeads: %v", err)
	}
	if want := map[string]string{"deploy/blog": main, "deploy/api": main}; !maps.Equal(heads, want) {
		t.Errorf("heads = %v, want %v", heads, want)
	}
	if _, err := f.open(t, WriteGitOps).BranchHeads(t.Context(), "../"); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("BranchHeads(../) error = %v, want ErrInvalidPath", err)
	}
}

func TestRateLimitHoldsRequestsUntilItResets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		limit func(*githubtest.Server, time.Time)
		wait  time.Duration
	}{
		{name: "primary limit", limit: func(s *githubtest.Server, now time.Time) { s.LimitRate(9, 1, now.Add(10*time.Minute)) }, wait: 10 * time.Minute},
		{name: "secondary limit", limit: func(s *githubtest.Server, _ time.Time) { s.LimitSecondary(9, 30*time.Second) }, wait: 30 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			repo := f.repo(t)
			f.srv.AddRepo("acme", "gitops", 9).Commit("main", "seed", map[string]string{"a": "b"})
			tt.limit(f.srv, f.clock.Now())
			read := func() error {
				_, err := repo.BranchHeads(t.Context(), "deploy/")
				return err
			}
			if tt.name == "primary limit" {
				if err := read(); err != nil {
					t.Fatalf("first read: %v", err)
				}
			}
			var apiErr *APIError
			if err := read(); !errors.As(err, &apiErr) || !apiErr.RateLimited() || errors.Is(err, ErrRateLimited) {
				t.Fatalf("limited read error = %v, want GitHub's rate limit response", err)
			}
			sent := f.srv.Usage(9).Requests
			f.clock.Advance(tt.wait - time.Second)
			err := read()
			if !errors.Is(err, ErrRateLimited) || !errors.As(err, &apiErr) || !apiErr.RateLimited() || apiErr.RetryAfter != time.Second {
				t.Fatalf("held read error = %v, want ErrRateLimited with a second left to wait", err)
			}
			if got := f.srv.Usage(9).Requests; got != sent {
				t.Errorf("requests = %d, want %d: a held request is not sent", got, sent)
			}
			f.clock.Advance(time.Second)
			if err := read(); err != nil {
				t.Errorf("read after the reset: %v", err)
			}
		})
	}
}

func TestRateLimitIgnoresOtherForbiddenResponses(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.srv.Install("acme", "app", 7)
	f.srv.Handle("GET /repos/{owner}/{repo}/thing", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		githubtest.WriteError(w, http.StatusForbidden, "Resource not accessible by integration")
	}))
	client := f.repoClient(t, "acme", "app")
	for range 2 {
		if err := client.Do(t.Context(), http.MethodGet, "/repos/acme/app/thing", nil, nil); !HasStatus(err, http.StatusForbidden) || errors.Is(err, ErrRateLimited) {
			t.Fatalf("Do error = %v, want the 403 from GitHub", err)
		}
	}
	if got := f.srv.Usage(7).Requests; got != 2 {
		t.Errorf("requests = %d, want 2", got)
	}
}

func TestRateLimitsReportTheLastHeaders(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	repo := f.repo(t)
	f.srv.AddRepo("acme", "gitops", 9)
	reset := f.clock.Now().Add(time.Hour)
	f.srv.LimitRate(9, 100, reset)
	for range 3 {
		if _, err := repo.BranchHeads(t.Context(), "deploy/"); err != nil {
			t.Fatalf("BranchHeads: %v", err)
		}
	}
	want := []RateLimit{{Installation: 9, Resource: "core", Limit: 100, Remaining: 99, Reset: reset}}
	if got := f.app.RateLimits(); !slices.Equal(got, want) {
		t.Errorf("RateLimits() = %+v, want %+v: 304s do not count", got, want)
	}
}

func TestFreshReadsBypassASharedReadCycle(t *testing.T) {
	t.Parallel()

	f := newReadsFixture(t)
	reader := f.open(t, ReadRepository)
	cycle := ShareReads(t.Context())
	before, err := reader.BranchSHA(cycle, "main")
	if err != nil {
		t.Fatalf("BranchSHA: %v", err)
	}
	moved := f.repo.Commit("main", "move", map[string]string{"a": "b"})
	if got, _ := reader.BranchSHA(cycle, "main"); got != before {
		t.Fatalf("shared read = %s, want the cycle's first read %s", got, before)
	}
	if got, err := reader.BranchSHA(FreshReads(cycle), "main"); err != nil || got != moved {
		t.Errorf("fresh read = %s, %v, want %s", got, err, moved)
	}
}
