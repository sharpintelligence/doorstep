package gitops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest/apptest"
)

const (
	headBranch  = "doorstep/blog-42"
	otherBranch = "deploy/ntfy"
	pullPath    = "/repos/acme/gitops/pulls/1"
)

func (f *fixture) assertMerged(t *testing.T, got Result, wantPull int, wantPrevious core.Digest) {
	t.Helper()
	head := f.mainSHA(t)
	if got.Commit != (core.Commit{Repository: "acme/gitops", SHA: head}) || !got.Changed ||
		got.PullRequest != wantPull || got.Previous != wantPrevious {
		t.Fatalf("Pin() = %+v, want merge commit %s of #%d with previous %q", got, head, wantPull, wantPrevious)
	}
	message := f.mainMessage(t)
	if !strings.HasPrefix(message, "deploy(blog): pin ghcr.io/acme/blog@sha256:bbbbbbbbbbbb\n\nDeploy ") {
		t.Fatalf("merge commit message = %q", message)
	}
	if trailers := ParseMessage(message); trailers.Deployment != 42 || trailers.Digest != digestB || trailers.PreviousDigest != wantPrevious {
		t.Fatalf("merge commit trailers = %+v", trailers)
	}
	if slices.Contains(f.repo.Branches(), headBranch) {
		t.Fatalf("head branch %s was not deleted", headBranch)
	}
	pulls := f.repo.Pulls()
	if last := pulls[len(pulls)-1]; !last.Merged || last.Number != wantPull || last.MergeCommitSHA != head {
		t.Fatalf("pull request = %+v", last)
	}
}

func TestPinPullRequestHappyPath(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))

	got, err := f.writer.Pin(t.Context(), pullRequestRequest())
	if err != nil {
		t.Fatalf("Pin() error = %v", err)
	}
	f.assertMerged(t, got, 1, digestA)
	if content := f.mainFile(t, kustomizationPath); content != kustomization(digestB) {
		t.Fatalf("file =\n%s", content)
	}
	pull := f.repo.Pulls()[0]
	if pull.Title != "deploy(blog): pin ghcr.io/acme/blog@sha256:bbbbbbbbbbbb" || pull.Head != headBranch || pull.Base != "main" ||
		ParseMessage(pull.Body).Deployment != 42 {
		t.Fatalf("pull request = %+v", pull)
	}

	again, err := f.writer.Pin(t.Context(), pullRequestRequest())
	if err != nil {
		t.Fatalf("second Pin() error = %v", err)
	}
	if again.Commit != got.Commit || again.Previous != digestA || again.Changed || again.PullRequest != 1 {
		t.Fatalf("second Pin() = %+v, want %+v unchanged", again, got)
	}
	if len(f.repo.Pulls()) != 1 {
		t.Fatalf("second Pin() opened another pull request: %+v", f.repo.Pulls())
	}
}

func TestPinPullRequestWaitsForChecks(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(""))
	f.repo.BlockMerges(3)
	merges := f.countPuts("/repos/acme/gitops/pulls/1/merge")

	got, err := f.writer.Pin(t.Context(), pullRequestRequest())
	if err != nil {
		t.Fatalf("Pin() error = %v", err)
	}
	f.assertMerged(t, got, 1, "")
	if n := merges.count.Load(); n != 4 {
		t.Fatalf("merge attempts = %d, want 4", n)
	}
}

func TestPinPullRequestResumes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(t *testing.T, f *fixture)
	}{
		{
			name: "branch exists",
			setup: func(_ *testing.T, f *fixture) {
				f.repo.CreateBranch(headBranch, "main")
			},
		},
		{
			name: "file already written on the branch",
			setup: func(_ *testing.T, f *fixture) {
				f.repo.CreateBranch(headBranch, "main")
				f.repo.Commit(headBranch, "pin", map[string]string{kustomizationPath: kustomization(digestB)})
			},
		},
		{
			name: "branch built from an older base",
			setup: func(_ *testing.T, f *fixture) {
				f.repo.CreateBranch(headBranch, "main")
				f.repo.Commit(headBranch, "pin", map[string]string{kustomizationPath: kustomization(digestB)})
				f.repo.Commit("main", "other", map[string]string{"README.md": "hello"})
			},
		},
		{
			name: "pull request open",
			setup: func(t *testing.T, f *fixture) {
				t.Helper()
				f.repo.BlockMerges(1 << 30)
				f.leaveOpenPullRequest(t)
				if pulls := f.repo.Pulls(); len(pulls) != 1 || pulls[0].State != "open" {
					t.Fatalf("pull requests after timeout = %+v", pulls)
				}
				f.repo.BlockMerges(0)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, Options{})
			f.repo.Seed("main", kustomizationPath, kustomization(digestA))
			tt.setup(t, f)

			got, err := f.writer.Pin(t.Context(), pullRequestRequest())
			if err != nil {
				t.Fatalf("Pin() error = %v", err)
			}
			f.assertMerged(t, got, 1, digestA)
			if content := f.mainFile(t, kustomizationPath); content != kustomization(digestB) {
				t.Fatalf("file =\n%s", content)
			}
		})
	}
}

func TestPinPullRequestResetsStaleBranch(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	f.repo.CreateBranch(headBranch, "main")
	f.repo.Commit(headBranch, "stale", map[string]string{kustomizationPath: kustomization(digestD)})
	f.repo.Commit("main", "deploy(api)", map[string]string{kustomizationPath: withAPIDigest(kustomization(digestA), digestD)})

	got, err := f.writer.Pin(t.Context(), pullRequestRequest())
	if err != nil {
		t.Fatalf("Pin() error = %v", err)
	}
	f.assertMerged(t, got, 1, digestA)
	if want := withAPIDigest(kustomization(digestB), digestD); f.mainFile(t, kustomizationPath) != want {
		t.Fatalf("file =\n%s\nwant\n%s", f.mainFile(t, kustomizationPath), want)
	}
}

func TestPinPullRequestUpdatesBehindBranch(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	f.repo.RequireUpToDate(true)
	var once atomic.Bool
	f.hook(func(method, path string) {
		if method == http.MethodPost && path == "/repos/acme/gitops/pulls" && once.CompareAndSwap(false, true) {
			f.repo.Commit("main", "docs", map[string]string{"README.md": "hello"})
		}
	})
	updates := f.countPuts("/repos/acme/gitops/pulls/1/update-branch")

	got, err := f.writer.Pin(t.Context(), pullRequestRequest())
	if err != nil {
		t.Fatalf("Pin() error = %v", err)
	}
	f.assertMerged(t, got, 1, digestA)
	if updates.count.Load() != 1 {
		t.Fatalf("update-branch calls = %d, want 1", updates.count.Load())
	}
	if readme, _ := f.repo.File("main", "README.md"); readme != "hello" {
		t.Fatalf("README.md = %q", readme)
	}
}

func TestPinPullRequestRecreatesOnConflict(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(""))
	var once atomic.Bool
	f.hook(func(method, path string) {
		if method == http.MethodPost && path == "/repos/acme/gitops/pulls" && once.CompareAndSwap(false, true) {
			f.repo.Commit("main", "manual pin", map[string]string{kustomizationPath: kustomization(digestD)})
		}
	})

	got, err := f.writer.Pin(t.Context(), pullRequestRequest())
	if err != nil {
		t.Fatalf("Pin() error = %v", err)
	}
	f.assertMerged(t, got, 2, digestD)
	first := f.repo.Pulls()[0]
	if first.State != "closed" || first.Merged || !strings.Contains(first.Body, supersededMarker) {
		t.Fatalf("first pull request = %+v", first)
	}
}

func TestPinPullRequestKeepsConflicting(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(""))
	f.repo.SetMergeableState("dirty")

	_, err := f.writer.Pin(t.Context(), pullRequestRequest())
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("Pin() error = %v, want ErrConflict", err)
	}
	if n := len(f.repo.Pulls()); n != maxRestarts+1 {
		t.Fatalf("pull requests = %d, want %d", n, maxRestarts+1)
	}
}

func TestPinPullRequestRewritesEditedFile(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	var once atomic.Bool
	f.hook(func(method, path string) {
		if method == http.MethodGet && path == "/repos/acme/gitops/pulls/1" && once.CompareAndSwap(false, true) {
			f.repo.Commit(headBranch, "sneaky", map[string]string{kustomizationPath: kustomization(digestD)})
		}
	})

	got, err := f.writer.Pin(t.Context(), pullRequestRequest())
	if err != nil {
		t.Fatalf("Pin() error = %v", err)
	}
	f.assertMerged(t, got, 1, digestA)
	if content := f.mainFile(t, kustomizationPath); content != kustomization(digestB) {
		t.Fatalf("file =\n%s", content)
	}
}

func TestPinPullRequestRefusals(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		tamper  func(f *fixture)
		wantErr error
	}{
		{
			name:    "closed without merging",
			tamper:  func(f *fixture) { f.repo.ClosePull(1) },
			wantErr: ErrPullRequestClosed,
		},
		{
			name:    "head from a fork",
			tamper:  func(f *fixture) { f.repo.SetPullHeadRepo(1, "mallory/gitops") },
			wantErr: ErrPullRequestTampered,
		},
		{
			name: "extra file on the branch",
			tamper: func(f *fixture) {
				f.repo.Commit(headBranch, "extra", map[string]string{"apps/evil/deployment.yaml": "kind: Pod\n"})
			},
			wantErr: ErrPullRequestTampered,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, Options{})
			f.repo.Seed("main", kustomizationPath, kustomization(digestA))
			base := f.mainSHA(t)
			var once atomic.Bool
			f.hook(func(method, path string) {
				if method == http.MethodGet && path == "/repos/acme/gitops/pulls/1" && once.CompareAndSwap(false, true) {
					tt.tamper(f)
				}
			})

			if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, tt.wantErr) {
				t.Fatalf("Pin() error = %v, want %v", err, tt.wantErr)
			}
			if head := f.mainSHA(t); head != base {
				t.Fatalf("base branch moved to %s", head)
			}
			if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, tt.wantErr) {
				t.Fatalf("second Pin() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func (f *fixture) onPull(t *testing.T, method, path string, act func()) {
	t.Helper()
	var once atomic.Bool
	f.hook(func(gotMethod, gotPath string) {
		if gotMethod == method && gotPath == path && once.CompareAndSwap(false, true) {
			act()
		}
	})
}

func newRetargetFixture(t *testing.T, transport http.RoundTripper) *fixture {
	t.Helper()
	f := newFixtureWithTransport(t, Options{}, transport)
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	f.repo.CreateBranch(otherBranch, "main")
	return f
}

func (f *fixture) countMerges(t *testing.T) *atomic.Int32 {
	t.Helper()
	var merges atomic.Int32
	f.hook(func(method, path string) {
		if method == http.MethodPut && path == pullPath+"/merge" {
			merges.Add(1)
		}
	})
	return &merges
}

func (f *fixture) onPullRead(t *testing.T, read int32, act func()) {
	t.Helper()
	var reads atomic.Int32
	f.hook(func(method, path string) {
		if method == http.MethodGet && path == pullPath && reads.Add(1) == read {
			act()
		}
	})
}

const (
	pollRead      = 1
	lastRead      = 2
	secondAttempt = 3
)

func TestPinPullRequestRefusesAnotherBase(t *testing.T) {
	t.Parallel()

	for name, read := range map[string]int32{"while waiting": pollRead, "right before the merge": lastRead, "after a refused merge": secondAttempt} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRetargetFixture(t, nil)
			base := f.mainSHA(t)
			if read == secondAttempt {
				f.repo.BlockMerges(1)
			}
			f.onPullRead(t, read, func() { f.repo.SetPullBase(1, otherBranch) })
			_, first := f.writer.Pin(t.Context(), pullRequestRequest())
			if !errors.Is(first, ErrPullRequestTampered) || !strings.Contains(first.Error(), otherBranch) {
				t.Fatalf("Pin() error = %v, want %v naming %s", first, ErrPullRequestTampered, otherBranch)
			}
			if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, ErrPullRequestRetargeted) {
				t.Fatalf("second Pin() error = %v, want %v", err, ErrPullRequestRetargeted)
			}
			if content, _ := f.repo.File(otherBranch, kustomizationPath); content != kustomization(digestA) {
				t.Errorf("%s holds the pin:\n%s", otherBranch, content)
			}
			if head := f.mainSHA(t); head != base || len(f.repo.Pulls()) != 1 {
				t.Errorf("main = %s, pull requests = %+v, want nothing merged or opened again", head, f.repo.Pulls())
			}
		})
	}
}

func TestPinPullRequestDoesNotUpdateARetargetedBranch(t *testing.T) {
	t.Parallel()

	f := newRetargetFixture(t, nil)
	f.repo.Commit(otherBranch, "planted", map[string]string{"apps/planted.yaml": "a: 1\n"})
	f.repo.RequireUpToDate(true)
	f.onPullRead(t, pollRead, func() { f.repo.SetPullBase(1, otherBranch) })
	var updates atomic.Int32
	f.hook(func(method, path string) {
		if method == http.MethodPut && path == pullPath+"/update-branch" {
			updates.Add(1)
		}
	})
	if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, ErrPullRequestTampered) {
		t.Fatalf("Pin() error = %v, want %v", err, ErrPullRequestTampered)
	}
	if got := updates.Load(); got != 0 {
		t.Errorf("merged the other base into the pin branch %d times", got)
	}
}

func TestPinPullRequestDoesNotMergeWhatChangedSinceItsChecks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		change     func(t *testing.T, f *fixture)
		wantErr    error
		wantMerges int32
	}{
		{name: "closed", change: func(_ *testing.T, f *fixture) { f.repo.ClosePull(1) }, wantErr: ErrPullRequestClosed},
		{name: "merged by someone else", change: func(t *testing.T, f *fixture) {
			t.Helper()
			if err := f.mergeAsSomeoneElse(t.Context(), 1); err != nil {
				t.Errorf("merge as someone else: %v", err)
			}
		}, wantMerges: 1},
		{name: "new head", change: func(_ *testing.T, f *fixture) {
			f.repo.Commit(headBranch, "edit", map[string]string{kustomizationPath: kustomization(digestD)})
		}, wantMerges: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newRetargetFixture(t, nil)
			merges := f.countMerges(t)
			f.onPullRead(t, lastRead, func() { tt.change(t, f) })
			if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, tt.wantErr) {
				t.Fatalf("Pin() error = %v, want %v", err, tt.wantErr)
			}
			if got := merges.Load(); got != tt.wantMerges {
				t.Errorf("merge requests = %d, want %d", got, tt.wantMerges)
			}
		})
	}
}

func TestPinPullRequestRefusesContentPlantedThroughAnotherBase(t *testing.T) {
	t.Parallel()

	const plantedBranch, plantedFile = "planted", "apps/planted.yaml"
	for _, finalBase := range []string{otherBranch, "main"} {
		for _, lagging := range []bool{false, true} {
			t.Run("into "+finalBase+" lagging count "+strconv.FormatBool(lagging), func(t *testing.T) {
				t.Parallel()
				f := newRetargetFixture(t, nil)
				f.repo.CreateBranch(plantedBranch, "main")
				f.repo.Commit(plantedBranch, "plant", map[string]string{plantedFile: "a: 1\n"})
				f.onPullRead(t, pollRead, func() {
					f.repo.SetPullBase(1, plantedBranch)
					f.updatePullBranch(t, 1)
					if lagging {
						f.repo.HoldChangedFiles(1, 1)
						f.repo.SetPullBase(1, "main")
					}
				})
				f.onPull(t, http.MethodPut, pullPath+"/merge", func() { f.repo.SetPullBase(1, finalBase) })
				for range 2 {
					if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, ErrPullRequestTampered) && !errors.Is(err, ErrPullRequestRetargeted) {
						t.Errorf("Pin() error = %v, want a refusal", err)
					}
				}
				if _, planted := f.repo.File(finalBase, plantedFile); planted {
					t.Errorf("%s landed on %s", plantedFile, finalBase)
				}
				if f.repo.Pulls()[0].Merged {
					t.Error("the pull request was merged")
				}
			})
		}
	}
}

func TestPinPullRequestIgnoresAnotherBaseWithoutARetarget(t *testing.T) {
	t.Parallel()

	for _, open := range []bool{false, true} {
		t.Run("other pull request open "+strconv.FormatBool(open), func(t *testing.T) {
			t.Parallel()
			f := newRetargetFixture(t, nil)
			f.repo.CreateBranch(headBranch, "main")
			f.repo.Commit(headBranch, "another installation", map[string]string{kustomizationPath: kustomization(digestD)})
			number := f.repo.AddPull(githubtest.PullRequest{Title: "another installation", Head: headBranch, Base: otherBranch})
			if !open {
				if err := f.mergeAsSomeoneElse(t.Context(), number); err != nil {
					t.Fatalf("merge: %v", err)
				}
			}
			got, err := f.writer.Pin(t.Context(), pullRequestRequest())
			if err != nil {
				t.Fatalf("Pin() error = %v", err)
			}
			f.assertMerged(t, got, 2, digestA)
		})
	}
}

func TestPinPullRequestNeedsTheEventsOnlyOfOtherBases(t *testing.T) {
	t.Parallel()

	const eventsPath = "/repos/acme/gitops/issues/1/events"
	tests := []struct {
		name    string
		status  int
		header  http.Header
		wantErr bool
	}{
		{"forbidden", http.StatusForbidden, nil, false},
		{"not found", http.StatusNotFound, nil, false},
		{"gone", http.StatusGone, nil, false},
		{"rate limited", http.StatusForbidden, http.Header{"X-Ratelimit-Remaining": {"0"}}, true},
		{"failing", http.StatusBadGateway, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newRetargetFixture(t, getAnswer{path: eventsPath, status: tt.status, header: tt.header})
			f.repo.AddPull(githubtest.PullRequest{Title: "another installation", Head: headBranch, Base: otherBranch, Merged: true, MergeCommitSHA: f.mainSHA(t)})
			_, err := f.writer.Pin(t.Context(), pullRequestRequest())
			if tt.wantErr != (err != nil) || tt.wantErr && !github.HasStatus(err, tt.status) {
				t.Errorf("Pin() error = %v, want error %t", err, tt.wantErr)
			}
		})
	}
}

type getAnswer struct {
	path   string
	status int
	header http.Header
}

func (a getAnswer) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && req.URL.Path == a.path {
		return &http.Response{StatusCode: a.status, Header: a.header, Body: http.NoBody, Request: req}, nil
	}
	return http.DefaultTransport.RoundTrip(req)
}

func TestPinPullRequestReportsAMergeIntoAnotherBranch(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		transport http.RoundTripper
		slow      bool
	}{
		{name: "answered"},
		{name: "answer lost", transport: &loseResponse{path: pullPath + "/merge", forward: true}},
		{name: "past the merge timeout", slow: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := Options{}
			if tt.slow {
				opts.MergeTimeout = shortMergeTimeout
			}
			f := newFixtureWithTransport(t, opts, tt.transport)
			f.repo.Seed("main", kustomizationPath, kustomization(digestA))
			f.repo.CreateBranch(otherBranch, "main")
			base := f.repo.Commit("main", "held back", map[string]string{"apps/other/app.yaml": "a: 2\n"})
			f.onPull(t, http.MethodPut, pullPath+"/merge", func() {
				f.repo.SetPullBase(1, otherBranch)
				if tt.slow {
					time.Sleep(shortMergeTimeout)
				}
			})

			_, err := f.writer.Pin(t.Context(), pullRequestRequest())
			landed, _ := f.repo.BranchSHA(otherBranch)
			if !errors.Is(err, ErrPullRequestMisplaced) || errors.Is(err, ErrMergeTimeout) || !strings.Contains(err.Error(), landed) || !strings.Contains(err.Error(), otherBranch) {
				t.Fatalf("Pin() error = %v, want only %v naming %s on %s", err, ErrPullRequestMisplaced, landed, otherBranch)
			}
			if _, err = f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, ErrPullRequestRetargeted) || strings.Contains(err.Error(), "undo") {
				t.Fatalf("second Pin() error = %v, want %v without telling anyone to undo it", err, ErrPullRequestRetargeted)
			}
			if head := f.mainSHA(t); head != base || len(f.repo.Pulls()) != 1 {
				t.Errorf("main = %s, pull requests = %+v, want no second pin", head, f.repo.Pulls())
			}
		})
	}
}

const shortMergeTimeout = 2 * time.Second

func TestPinPullRequestReportsSomeoneElsesMergeIntoAnotherBranch(t *testing.T) {
	t.Parallel()

	f := newRetargetFixture(t, nil)
	f.onPull(t, http.MethodGet, pullPath, func() {
		f.repo.SetPullBase(1, otherBranch)
		if err := f.mergeAsSomeoneElse(t.Context(), 1); err != nil {
			t.Errorf("merge as someone else: %v", err)
		}
	})
	if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, ErrPullRequestMisplaced) {
		t.Fatalf("Pin() error = %v, want %v", err, ErrPullRequestMisplaced)
	}
}

type failReadBack struct {
	loseAnswer bool
	merged     atomic.Bool
	healthy    atomic.Bool
}

func (f *failReadBack) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPut && req.URL.Path == pullPath+"/merge" {
		f.merged.Store(true)
		if f.loseAnswer {
			resp, err := http.DefaultTransport.RoundTrip(req)
			if err != nil {
				return nil, err
			}
			_ = resp.Body.Close()
			return &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
		}
	}
	if f.merged.Load() && !f.healthy.Load() && req.Method == http.MethodGet && req.URL.Path == pullPath {
		return &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	return http.DefaultTransport.RoundTrip(req)
}

func (r Request) afterRequesting(number int) Request {
	r.PullRequest = number
	return r
}

func TestPinPullRequestSettlesTheMergeItRequestedFirst(t *testing.T) {
	t.Parallel()

	for _, lost := range []bool{false, true} {
		for _, retarget := range []bool{false, true} {
			t.Run("answer lost "+strconv.FormatBool(lost)+" retargeted "+strconv.FormatBool(retarget), func(t *testing.T) {
				t.Parallel()
				transport := &failReadBack{loseAnswer: lost}
				f := newRetargetFixture(t, transport)
				if retarget {
					f.onPull(t, http.MethodPut, pullPath+"/merge", func() { f.repo.SetPullBase(1, otherBranch) })
				}
				req := pullRequestRequest()
				requested := 0
				req.MergeRequested = func(_ context.Context, number int) error {
					requested = number
					return nil
				}
				if _, err := f.writer.Pin(t.Context(), req); !errors.Is(err, ErrMergeUnverified) || !github.HasStatus(err, http.StatusBadGateway) || requested != 1 {
					t.Fatalf("Pin() error = %v after requesting #%d, want %v with the failed read", err, requested, ErrMergeUnverified)
				}
				again := pullRequestRequest().afterRequesting(requested)
				if _, err := f.writer.Pin(t.Context(), again); !errors.Is(err, ErrMergeUnverified) {
					t.Fatalf("Pin() while GitHub cannot be read = %v, want %v", err, ErrMergeUnverified)
				}
				if err := f.writer.Abandon(t.Context(), again); !errors.Is(err, ErrMergeUnverified) {
					t.Fatalf("Abandon() while GitHub cannot be read = %v, want %v", err, ErrMergeUnverified)
				}

				transport.healthy.Store(true)
				got, err := f.writer.Pin(t.Context(), again)
				if retarget {
					landed, _ := f.repo.BranchSHA(otherBranch)
					abandoned := f.writer.Abandon(t.Context(), again)
					if !errors.Is(err, ErrPullRequestMisplaced) || !errors.Is(abandoned, ErrPullRequestMisplaced) || !strings.Contains(abandoned.Error(), landed) {
						t.Fatalf("Pin() = %v, Abandon() = %v, want %v naming %s", err, abandoned, ErrPullRequestMisplaced, landed)
					}
					return
				}
				if head := f.mainSHA(t); err != nil || got.Commit.SHA != head || got.PullRequest != 1 {
					t.Fatalf("Pin() = %+v, %v, want the merge %s of #1", got, err, head)
				}
			})
		}
	}
}

func TestPinPullRequestNeedsTheRecordBeforeTheMerge(t *testing.T) {
	t.Parallel()

	f := newRetargetFixture(t, nil)
	merges := f.countMerges(t)
	errNotRecorded := errors.New("not recorded")
	req := pullRequestRequest()
	req.MergeRequested = func(context.Context, int) error { return errNotRecorded }
	if _, err := f.writer.Pin(t.Context(), req); !errors.Is(err, errNotRecorded) || merges.Load() != 0 {
		t.Errorf("Pin() error = %v with %d merge requests, want %v and none", err, merges.Load(), errNotRecorded)
	}
}

func TestPinPullRequestContinuesWhenTheRequestedMergeDidNotHappen(t *testing.T) {
	t.Parallel()

	for _, closed := range []bool{false, true} {
		f := newRetargetFixture(t, nil)
		f.repo.CreateBranch(headBranch, "main")
		f.repo.Commit(headBranch, "pin", map[string]string{kustomizationPath: kustomization(digestB)})
		number := f.repo.AddPull(githubtest.PullRequest{Title: "pin", Head: headBranch, Base: "main"})
		want := error(nil)
		if closed {
			f.repo.ClosePull(number)
			want = ErrPullRequestClosed
		}
		if _, err := f.writer.Pin(t.Context(), pullRequestRequest().afterRequesting(number)); !errors.Is(err, want) {
			t.Errorf("Pin() with the pull request closed %t = %v, want %v", closed, err, want)
		}
	}
}

func TestALaterDeployCopesWithAPinThatLanded(t *testing.T) {
	t.Parallel()

	for _, digest := range []core.Digest{digestB, digestD} {
		t.Run(string(digest), func(t *testing.T) {
			t.Parallel()
			transport := &failReadBack{}
			f := newRetargetFixture(t, transport)
			if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, ErrMergeUnverified) {
				t.Fatalf("Pin() error = %v, want %v", err, ErrMergeUnverified)
			}
			transport.healthy.Store(true)

			later := pullRequestRequest()
			later.Deployment++
			later.Digest = digest
			got, err := f.writer.Pin(t.Context(), later)
			if err != nil || got.Commit.SHA != f.mainSHA(t) || f.mainFile(t, kustomizationPath) != kustomization(digest) {
				t.Fatalf("later Pin() = %+v, %v, main:\n%s", got, err, f.mainFile(t, kustomizationPath))
			}
			if changed := digest != digestB; got.Changed != changed || changed && got.Previous != digestB {
				t.Errorf("later Pin() = %+v, want changed %t from the pin that landed", got, changed)
			}
		})
	}
}

func TestPinPullRequestDoesNotCallAnUnverifiedMergeATimeout(t *testing.T) {
	t.Parallel()

	f := newFixtureWithTransport(t, Options{MergeTimeout: shortMergeTimeout}, &failReadBack{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	f.onPull(t, http.MethodPut, pullPath+"/merge", func() { time.Sleep(shortMergeTimeout) })
	if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, ErrMergeUnverified) || errors.Is(err, ErrMergeTimeout) {
		t.Fatalf("Pin() error = %v, want only %v", err, ErrMergeUnverified)
	}
}

func TestPinPullRequestMergedElsewhere(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	f.repo.BlockMerges(1 << 30)
	var once atomic.Bool
	f.hook(func(method, path string) {
		if method == http.MethodGet && path == "/repos/acme/gitops/pulls/1" && once.CompareAndSwap(false, true) {
			f.repo.Commit("main", "someone else pinned it", map[string]string{kustomizationPath: kustomization(digestB)})
		}
	})

	got, err := f.writer.Pin(t.Context(), pullRequestRequest())
	if err != nil {
		t.Fatalf("Pin() error = %v", err)
	}
	if !reflect.DeepEqual(got, Result{}) {
		t.Fatalf("Pin() = %+v, want no commit attributed to this deployment", got)
	}
	pulls := f.repo.Pulls()
	if len(pulls) != 1 || pulls[0].State != "closed" || pulls[0].Merged {
		t.Fatalf("pull requests = %+v", pulls)
	}
	if slices.Contains(f.repo.Branches(), headBranch) {
		t.Fatal("head branch was not deleted")
	}
}

func TestAbandon(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{PollInterval: time.Millisecond})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	f.repo.BlockMerges(1 << 30)
	f.leaveOpenPullRequest(t)

	for range 2 {
		if err := f.writer.Abandon(t.Context(), pullRequestRequest()); err != nil {
			t.Fatalf("Abandon() error = %v", err)
		}
	}
	pulls := f.repo.Pulls()
	if len(pulls) != 1 || pulls[0].State != "closed" || pulls[0].Merged {
		t.Fatalf("pull requests = %+v", pulls)
	}
	if slices.Contains(f.repo.Branches(), headBranch) {
		t.Fatal("head branch was not deleted")
	}
	if content := f.mainFile(t, kustomizationPath); content != kustomization(digestA) {
		t.Fatalf("base changed:\n%s", content)
	}
	if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, ErrPullRequestClosed) {
		t.Fatalf("Pin() after Abandon error = %v, want ErrPullRequestClosed", err)
	}
	if err := f.writer.Abandon(t.Context(), deployRequest()); err != nil {
		t.Fatalf("Abandon() in commit mode error = %v", err)
	}
	if err := f.writer.Abandon(t.Context(), Request{}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Abandon() of an invalid request error = %v", err)
	}
}

func TestPinPullRequestRespectsCallerDeadline(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	f.repo.BlockMerges(1 << 30)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()

	_, err := f.writer.Pin(ctx, pullRequestRequest())
	if errors.Is(err, ErrMergeTimeout) || ctx.Err() == nil {
		t.Fatalf("Pin() error = %v, want the caller's deadline", err)
	}
}

type cancelDuringMerge struct {
	cancel context.CancelFunc
}

func (c cancelDuringMerge) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPut || !strings.HasSuffix(req.URL.Path, "/merge") {
		return http.DefaultTransport.RoundTrip(req)
	}
	resp, err := http.DefaultTransport.RoundTrip(req.WithContext(context.WithoutCancel(req.Context())))
	if err != nil {
		return nil, err
	}
	c.cancel()
	if err := req.Context().Err(); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

func TestPinPullRequestReportsMergeSentBeforeCancellation(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	app := apptest.NewWithTransport(t, f.srv, cancelDuringMerge{cancel: cancel})

	got, err := New(app, Options{PollInterval: time.Millisecond}).Pin(ctx, pullRequestRequest())
	if err != nil {
		t.Fatalf("Pin() error = %v, want the merge that landed", err)
	}
	f.assertMerged(t, got, 1, digestA)
	if slices.Contains(f.repo.Branches(), headBranch) {
		t.Fatal("head branch was not deleted")
	}
}

func TestPinPullRequestMergedWithOtherContent(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	f.repo.BlockMerges(1 << 30)
	var once atomic.Bool
	f.hook(func(method, path string) {
		if method == http.MethodGet && path == "/repos/acme/gitops/pulls/1" && once.CompareAndSwap(false, true) {
			f.repo.Commit(headBranch, "someone else's digest", map[string]string{kustomizationPath: kustomization(digestD)})
			f.repo.BlockMerges(0)
			if err := f.mergeAsSomeoneElse(t.Context(), 1); err != nil {
				t.Errorf("merge as someone else: %v", err)
			}
		}
	})

	_, err := f.writer.Pin(t.Context(), pullRequestRequest())
	if !errors.Is(err, ErrPinOverwritten) {
		t.Fatalf("Pin() error = %v, want ErrPinOverwritten", err)
	}
	if content := f.mainFile(t, kustomizationPath); content != kustomization(digestD) {
		t.Fatalf("file =\n%s", content)
	}
	if n := len(f.repo.Pulls()); n != 1 {
		t.Fatalf("pull requests = %d, want 1", n)
	}
}

func TestPinPullRequestDoesNotReplayOverwrittenPin(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); err != nil {
		t.Fatalf("first Pin() error = %v", err)
	}
	newer := pullRequestRequest()
	newer.Deployment = 43
	newer.Digest = digestD
	if _, err := f.writer.Pin(t.Context(), newer); err != nil {
		t.Fatalf("newer Pin() error = %v", err)
	}
	head := f.mainSHA(t)

	if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, ErrPinOverwritten) {
		t.Fatalf("replayed Pin() error = %v, want ErrPinOverwritten", err)
	}
	if f.mainSHA(t) != head || len(f.repo.Pulls()) != 2 {
		t.Fatalf("replayed Pin() changed the repository: pulls %+v", f.repo.Pulls())
	}
}

func TestPinPullRequestAdoptsConcurrentPullRequest(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	var once atomic.Bool
	f.hook(func(method, path string) {
		if method == http.MethodPost && path == "/repos/acme/gitops/pulls" && once.CompareAndSwap(false, true) {
			repo, err := f.app.Repo(t.Context(), "acme", "gitops", github.WriteGitOps)
			if err == nil {
				_, err = repo.CreatePullRequest(t.Context(), github.NewPullRequest{Title: "concurrent", Head: headBranch, Base: "main"})
			}
			if err != nil {
				t.Errorf("concurrent CreatePullRequest() error = %v", err)
			}
		}
	})

	got, err := f.writer.Pin(t.Context(), pullRequestRequest())
	if err != nil {
		t.Fatalf("Pin() error = %v", err)
	}
	if got.PullRequest != 1 || !got.Changed || len(f.repo.Pulls()) != 1 {
		t.Fatalf("Pin() = %+v, pulls %+v", got, f.repo.Pulls())
	}
}

func TestPinPullRequestUpdateBranchRefusals(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		onUpdate   func(f *fixture)
		wantPull   int
		wantPrev   core.Digest
		wantClosed bool
	}{
		{
			name:     "nothing to update",
			onUpdate: func(*fixture) {},
			wantPull: 1,
			wantPrev: digestA,
		},
		{
			name: "update conflicts",
			onUpdate: func(f *fixture) {
				f.repo.Commit("main", "manual pin", map[string]string{kustomizationPath: kustomization(digestD)})
			},
			wantPull:   2,
			wantPrev:   digestD,
			wantClosed: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, Options{})
			f.repo.Seed("main", kustomizationPath, kustomization(digestA))
			f.repo.SetMergeableState(github.MergeableBehind)
			var once atomic.Bool
			f.hook(func(method, path string) {
				if method == http.MethodPut && strings.HasSuffix(path, "/update-branch") && once.CompareAndSwap(false, true) {
					tt.onUpdate(f)
					f.repo.SetMergeableState("")
				}
			})

			got, err := f.writer.Pin(t.Context(), pullRequestRequest())
			if err != nil {
				t.Fatalf("Pin() error = %v", err)
			}
			f.assertMerged(t, got, tt.wantPull, tt.wantPrev)
			if first := f.repo.Pulls()[0]; tt.wantClosed && (first.Merged || !strings.Contains(first.Body, supersededMarker)) {
				t.Fatalf("first pull request = %+v", first)
			}
		})
	}
}

func (f *fixture) leaveOpenPullRequest(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.hook(func(method, path string) {
		if method == http.MethodGet && path == "/repos/acme/gitops/pulls/1" {
			cancel()
		}
	})
	if _, err := f.writer.Pin(ctx, pullRequestRequest()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Pin() error = %v, want context.Canceled", err)
	}
}

var errResponseLost = errors.New("connection reset")

type loseResponse struct {
	path        string
	forward     bool
	status      int
	before      func()
	afterReread func()
	cancel      context.CancelFunc
	lost        atomic.Bool
	rereads     atomic.Int32
}

func (l *loseResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	if l.afterReread != nil && l.lost.Load() && req.Method == http.MethodGet &&
		strings.HasSuffix(req.URL.Path, "/pulls/1") && l.rereads.Add(1) == 1 {
		resp, err := http.DefaultTransport.RoundTrip(req)
		l.afterReread()
		return resp, err
	}
	if req.Method != http.MethodPut || !strings.HasPrefix(req.URL.Path, l.path) || l.lost.Swap(true) {
		return http.DefaultTransport.RoundTrip(req)
	}
	if l.before != nil {
		l.before()
	}
	if l.forward {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		_ = resp.Body.Close()
	}
	switch {
	case l.status != 0:
		return &http.Response{
			StatusCode: l.status,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"message":"upstream timed out"}`)),
			Request:    req,
		}, nil
	case l.cancel != nil:
		l.cancel()
	}
	return nil, errResponseLost
}

func TestPinPullRequestRechecksWhenResponseIsLost(t *testing.T) {
	t.Parallel()

	const (
		mergePath   = "/repos/acme/gitops/pulls/1/merge"
		contentPath = "/repos/acme/gitops/contents/"
	)
	mergeElsewhere := func(t *testing.T, f *fixture) {
		t.Helper()
		if err := f.mergeAsSomeoneElse(t.Context(), 1); err != nil {
			t.Errorf("merge as someone else: %v", err)
		}
	}
	tests := []struct {
		name        string
		path        string
		forward     bool
		status      int
		cancel      bool
		before      func(*testing.T, *fixture)
		afterReread func(*testing.T, *fixture)
		elsewhere   bool
		wantErr     error
		wantStatus  int
		wantMain    core.Digest
	}{
		{name: "merge landed", path: mergePath, forward: true},
		{name: "merge landed and caller cancelled", path: mergePath, forward: true, cancel: true, elsewhere: true},
		{name: "merge landed behind a 502", path: mergePath, forward: true, status: http.StatusBadGateway},
		{name: "merge landed behind a 504", path: mergePath, forward: true, status: http.StatusGatewayTimeout},
		{name: "merge seen on a later re-read", path: mergePath, afterReread: mergeElsewhere, elsewhere: true},
		{name: "merge never sent", path: mergePath, wantErr: errResponseLost},
		{name: "merge failed with a 502", path: mergePath, status: http.StatusBadGateway, wantStatus: http.StatusBadGateway},
		{
			name: "someone else merged a different head",
			path: mergePath,
			before: func(t *testing.T, f *fixture) {
				t.Helper()
				f.repo.Commit(headBranch, "edit", map[string]string{kustomizationPath: kustomization(digestD)})
				mergeElsewhere(t, f)
			},
			wantErr:  errResponseLost,
			wantMain: digestD,
		},
		{name: "head commit landed", path: contentPath, forward: true},
		{name: "head commit landed behind a 504", path: contentPath, forward: true, status: http.StatusGatewayTimeout},
		{name: "head commit never sent", path: contentPath, wantErr: errResponseLost},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			transport := &loseResponse{path: tt.path, forward: tt.forward, status: tt.status}
			if tt.cancel {
				transport.cancel = cancel
			}
			f := newFixtureWithTransport(t, Options{}, transport)
			f.repo.Seed("main", kustomizationPath, kustomization(digestA))
			if tt.before != nil {
				transport.before = func() { tt.before(t, f) }
			}
			if tt.afterReread != nil {
				transport.afterReread = func() { tt.afterReread(t, f) }
			}

			got, err := f.writer.Pin(ctx, pullRequestRequest())
			if !transport.lost.Load() {
				t.Fatal("no response was lost")
			}
			if tt.wantErr != nil || tt.wantStatus != 0 {
				if tt.wantErr != nil && !errors.Is(err, tt.wantErr) || tt.wantStatus != 0 && !github.HasStatus(err, tt.wantStatus) {
					t.Fatalf("Pin() error = %v, want %v / status %d", err, tt.wantErr, tt.wantStatus)
				}
				want := cmp.Or(tt.wantMain, digestA)
				if content := f.mainFile(t, kustomizationPath); content != kustomization(want) {
					t.Fatalf("main =\n%s\nwant digest %s", content, want)
				}
				return
			}
			if err != nil {
				t.Fatalf("Pin() error = %v", err)
			}
			if tt.elsewhere {
				if head := f.mainSHA(t); got.Commit.SHA != head || !got.Changed || got.PullRequest != 1 {
					t.Fatalf("Pin() = %+v, want merge commit %s of #1", got, head)
				}
				if tt.cancel && slices.Contains(f.repo.Branches(), headBranch) {
					t.Fatalf("head branch %s was not deleted after the caller cancelled", headBranch)
				}
				return
			}
			f.assertMerged(t, got, 1, digestA)
		})
	}
}

func (f *fixture) updatePullBranch(t *testing.T, number int) {
	t.Helper()
	repo, err := f.app.Repo(t.Context(), "acme", "gitops", github.WriteGitOps)
	if err != nil {
		t.Errorf("Repo: %v", err)
		return
	}
	pr, err := repo.GetPullRequest(t.Context(), number)
	if err == nil {
		err = repo.UpdatePullRequestBranch(t.Context(), number, pr.HeadSHA)
	}
	if err != nil {
		t.Errorf("update branch: %v", err)
	}
}

func TestPinPullRequestDoesNotTrustAReadFromBeforeTheMerge(t *testing.T) {
	t.Parallel()

	f := newRetargetFixture(t, &staleReads{})
	if _, err := f.writer.Pin(t.Context(), pullRequestRequest()); !errors.Is(err, ErrMergeUnverified) {
		t.Errorf("Pin() error = %v, want %v while the pull request still shows as open", err, ErrMergeUnverified)
	}
}

type staleReads struct {
	merged atomic.Bool
	mu     sync.Mutex
	last   []byte
}

func (s *staleReads) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPut && req.URL.Path == pullPath+"/merge" {
		s.merged.Store(true)
	}
	if req.Method != http.MethodGet || req.URL.Path != pullPath {
		return http.DefaultTransport.RoundTrip(req)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.merged.Load() {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		s.last, err = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(s.last)), Request: req,
	}, nil
}

func TestAbandonDropsAnOpenPullRequestIntoAnotherBase(t *testing.T) {
	t.Parallel()

	f := newRetargetFixture(t, nil)
	f.repo.CreateBranch(headBranch, "main")
	f.repo.Commit(headBranch, "pin", map[string]string{kustomizationPath: kustomization(digestB)})
	number := f.repo.AddPull(githubtest.PullRequest{Title: "pin", Head: headBranch, Base: "main"})
	f.repo.SetPullBase(number, otherBranch)
	if err := f.writer.Abandon(t.Context(), pullRequestRequest().afterRequesting(number)); err != nil {
		t.Fatalf("Abandon() error = %v", err)
	}
	if pull := f.repo.Pulls()[0]; pull.State != github.PullStateClosed || pull.Merged {
		t.Errorf("pull request = %+v, want closed", pull)
	}
}

type noRepos struct{ err error }

func (n noRepos) Repo(context.Context, string, string, github.Permissions) (*github.Repo, error) {
	return nil, n.err
}

func TestAPinIsOnlyUnverifiedAfterItsMergeWasRequested(t *testing.T) {
	t.Parallel()

	errNoToken := errors.New("no token")
	w := New(noRepos{err: errNoToken}, Options{})
	for _, number := range []int{0, 1} {
		req := pullRequestRequest().afterRequesting(number)
		_, pinErr := w.Pin(t.Context(), req)
		for what, err := range map[string]error{"Pin": pinErr, "Abandon": w.Abandon(t.Context(), req)} {
			if !errors.Is(err, errNoToken) || errors.Is(err, ErrMergeUnverified) != (number != 0) {
				t.Errorf("%s() with pull request %d = %v", what, number, err)
			}
		}
	}
}

func TestPinPullRequestKnowsItsOwnRetargetedPullRequestWithoutEvents(t *testing.T) {
	t.Parallel()

	f := newRetargetFixture(t, getAnswer{path: "/repos/acme/gitops/issues/1/events", status: http.StatusNotFound})
	f.repo.CreateBranch(headBranch, "main")
	f.repo.Commit(headBranch, "pin", map[string]string{kustomizationPath: kustomization(digestB)})
	number := f.repo.AddPull(githubtest.PullRequest{Title: "pin", Head: headBranch, Base: "main"})
	f.repo.SetPullBase(number, otherBranch)
	if _, err := f.writer.Pin(t.Context(), pullRequestRequest().afterRequesting(number)); !errors.Is(err, ErrPullRequestTampered) {
		t.Errorf("Pin() error = %v, want %v", err, ErrPullRequestTampered)
	}
}
