package delegatedmerge_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/delegatedmerge"
)

func (f *fixture) assertStopped(err error, want delegatedmerge.Code, outcome string) {
	f.t.Helper()
	refusal, ok := errors.AsType[*delegatedmerge.Refusal](err)
	if !ok || refusal.Code != want {
		f.t.Fatalf("error = %v, want a refusal with code %s", err, want)
	}
	f.assertNotMerged()
	requests, results := f.details(core.AuditMergeRequest), f.details(core.AuditMergeResult)
	if len(requests) != 1 || requests[0].Outcome != "accepted" || len(results) != 1 || results[0].Outcome != outcome || results[0].Code != string(want) {
		f.t.Errorf("audit = %+v %+v, want an accepted request and the result %s", requests, results, outcome)
	}
}

func TestMergeIsIdempotent(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	service := f.service()
	req := f.request()
	req.Migration = true
	first, err := service.Merge(t.Context(), req)
	if err != nil {
		t.Fatalf("first Merge: %v", err)
	}
	second, err := service.Merge(t.Context(), req)
	if err != nil {
		t.Fatalf("second Merge: %v", err)
	}
	want := first
	want.AlreadyMerged = true
	if second != want {
		t.Errorf("second result = %+v, want %+v", second, want)
	}
	requests := f.details(core.AuditMergeRequest)
	if len(requests) != 2 || requests[1].Outcome != "already_merged" || requests[1].MergeCommitSHA != first.MergeCommitSHA {
		t.Errorf("audited requests = %+v, want the second to be already_merged", requests)
	}
	if commits := f.repo.Commits("main"); len(commits) != 2 {
		t.Errorf("main has %d commits, want 2", len(commits))
	}
}

func TestMergeReportsAMergeWithoutTheMigrationTrailer(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	service := f.service()
	req := f.request()
	if _, err := service.Merge(t.Context(), req); err != nil {
		t.Fatalf("first Merge: %v", err)
	}
	req.Migration = true
	result, err := service.Merge(t.Context(), req)
	if err != nil || !result.AlreadyMerged || result.Migration {
		t.Errorf("result = %+v, %v, want already merged without the migration trailer", result, err)
	}
}

func TestMergeRefusesAMergedPullRequestAtAnotherHead(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	service := f.service()
	req := f.request()
	if _, err := service.Merge(t.Context(), req); err != nil {
		t.Fatalf("first Merge: %v", err)
	}
	req.HeadSHA = f.base
	_, err := service.Merge(t.Context(), req)
	if refusal, ok := errors.AsType[*delegatedmerge.Refusal](err); !ok || refusal.Code != delegatedmerge.CodeHeadMoved {
		t.Errorf("error = %v, want %s", err, delegatedmerge.CodeHeadMoved)
	}
}

func TestMergeStopsWhenTheHeadMovesDuringTheMerge(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.onRequest(http.MethodPut, mergePath, 1, func() { f.repo.Commit(branch, "late", map[string]string{ntfyFile: "image: evil\n"}) })
	_, err := f.service().Merge(t.Context(), f.request())
	f.assertStopped(err, delegatedmerge.CodeHeadMoved, "not_merged")
}

func TestMergeReportsABaseThatMovedDuringTheMerge(t *testing.T) {
	t.Parallel()

	for _, lost := range []bool{false, true} {
		t.Run("answer lost "+strconv.FormatBool(lost), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			late := ""
			f.onRequest(http.MethodPut, mergePath, 1, func() { late = f.repo.Commit("main", "late", map[string]string{"README": "hello\n"}) })
			var transport http.RoundTripper
			if lost {
				transport = failOnce(http.MethodPut, mergePath, http.StatusBadGateway, true)
			}
			service, req := f.serviceVia(transport), f.request()
			for range 2 {
				_, err := service.Merge(t.Context(), req)
				refusal, ok := errors.AsType[*delegatedmerge.Refusal](err)
				merged := f.repo.Commits("main")[0].SHA
				if !ok || refusal.Code != delegatedmerge.CodeMergedMovedBase || !strings.Contains(refusal.Message, merged) || !strings.Contains(refusal.Message, late) {
					t.Fatalf("error = %v, want %s with %s and %s", err, delegatedmerge.CodeMergedMovedBase, merged, late)
				}
			}
			if results := f.details(core.AuditMergeResult); len(results) != 1 || results[0].Outcome != "merged_onto_moved_base" || results[0].BaseSHA != f.base || results[0].MergedOntoSHA != late {
				t.Errorf("audited results = %+v, want checked base %s and merged onto %s", results, f.base, late)
			}
			if len(f.alerts.merges) != 0 {
				t.Errorf("alerts = %+v, want none for the right branch", f.alerts.merges)
			}
			f.service().SettlePending(t.Context())
			if results := f.details(core.AuditMergeResult); len(results) != 1 {
				t.Errorf("settled again: %+v", results)
			}
			req.BaseSHA = late
			if result, err := service.Merge(t.Context(), req); err != nil || !result.AlreadyMerged || result.MergedOntoSHA != late {
				t.Errorf("after a review against the new base = %+v, %v", result, err)
			}
		})
	}
}

func TestMergeReportsAMovedBaseWhicheverRequestMerged(t *testing.T) {
	t.Parallel()

	for _, crash := range []bool{false, true} {
		t.Run("settled later "+strconv.FormatBool(crash), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			service, req := f.service(), f.request()
			other := req
			other.EvidenceURL = "https://reviews.example.com/runs/43"
			late := ""
			f.overtake(func() {
				_, err := service.Merge(t.Context(), other)
				assertMovedBase(t, err)
				f.audit.setFail(crash)
			}, func() { late = f.repo.Commit("main", "late", map[string]string{"README": "hello\n"}) })
			_, err := service.Merge(t.Context(), req)
			assertMovedBase(t, err)
			f.audit.setFail(false)
			service.SettlePending(t.Context())
			results := f.details(core.AuditMergeResult)
			if len(results) != 2 {
				t.Fatalf("audited results = %+v, want one for each request", results)
			}
			for _, r := range results {
				if r.Outcome != "merged_onto_moved_base" || r.MergedOntoSHA != late {
					t.Errorf("audited result = %+v", r)
				}
			}
			_, err = service.Merge(t.Context(), req)
			assertMovedBase(t, err)
		})
	}
}

func TestMergeReportsAnotherRequestsMergeIntoTheWrongBranch(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.repo.CreateBranch("release", "main")
	service, req := f.service(), f.request()
	other := req
	other.EvidenceURL = "https://reviews.example.com/runs/43"
	f.overtake(func() { _, _ = service.Merge(t.Context(), other) }, func() { f.repo.SetPullBase(1, "release") })
	_, err := service.Merge(t.Context(), req)
	if refusal, ok := errors.AsType[*delegatedmerge.Refusal](err); !ok || refusal.Code != delegatedmerge.CodeMergedWrongBase {
		t.Errorf("error = %v, want %s", err, delegatedmerge.CodeMergedWrongBase)
	}
	if len(f.alerts.merges) != 1 {
		t.Errorf("alerts = %+v, want one", f.alerts.merges)
	}
}

// overtake runs first when a merge arrives at GitHub, and second when the merge arrives that first leads to.
func (f *fixture) overtake(first, second func()) {
	var merges atomic.Int64
	f.repo.OnRequest(func(method, path string) {
		if method != http.MethodPut || path != mergePath {
			return
		}
		switch merges.Add(1) {
		case 1:
			first()
		case 2:
			second()
		}
	})
}

func assertMovedBase(t *testing.T, err error) {
	t.Helper()
	if refusal, ok := errors.AsType[*delegatedmerge.Refusal](err); !ok || refusal.Code != delegatedmerge.CodeMergedMovedBase {
		t.Errorf("error = %v, want %s", err, delegatedmerge.CodeMergedMovedBase)
	}
}

func TestMergeFindsThatTheSameRequestHasMergedMeanwhile(t *testing.T) {
	t.Parallel()

	for _, read := range []int{1, 2} {
		t.Run("at read "+strconv.Itoa(read)+" of the base", func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			var merges atomic.Int64
			service, req := f.serviceVia(roundTripper(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPut && r.URL.Path == mergePath {
					merges.Add(1)
				}
				return http.DefaultTransport.RoundTrip(r)
			})), f.request()
			f.onRequest(http.MethodGet, "/repos/example-user/homelab/git/ref/heads/main", read, func() {
				if result, err := service.Merge(t.Context(), req); err != nil || result.AlreadyMerged {
					t.Errorf("the first request = %+v, %v", result, err)
				}
			})
			result, err := service.Merge(t.Context(), req)
			if err != nil || result.MergeCommitSHA != f.repo.Commits("main")[0].SHA || result.MergedOntoSHA != f.base {
				t.Errorf("the second request = %+v, %v, want the merge onto %s", result, err, f.base)
			}
			if commits := f.repo.Commits("main"); len(commits) != 2 || merges.Load() != 1 {
				t.Errorf("main has %d commits after %d merge calls, want 2 after 1", len(commits), merges.Load())
			}
		})
	}
}

// TestMergeSaysThatTheBaseMovedOnlyIfItKnows has a first request that merges while a second one reads the base, and a
// GitHub that then does not say clearly what became of the pull request.
func TestMergeSaysThatTheBaseMovedOnlyIfItKnows(t *testing.T) {
	t.Parallel()

	withoutCommit := roundTripper(func(r *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil || r.Method != http.MethodGet || r.URL.Path != pullPath {
			return resp, err
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var pull map[string]any
		if err == nil {
			err = json.Unmarshal(body, &pull)
		}
		if pull["merged"] == true {
			pull["merge_commit_sha"] = nil
		}
		changed, encodeErr := json.Marshal(pull)
		resp.Body, resp.ContentLength = io.NopCloser(strings.NewReader(string(changed))), int64(len(changed))
		resp.Header.Del("Content-Length")
		return resp, errors.Join(err, encodeErr)
	})
	for _, read := range []int{1, 2} {
		for name, unclear := range map[string]struct {
			transport http.RoundTripper
			after     func(f *fixture)
		}{
			"cannot be read":      {nil, func(f *fixture) { f.repo.FailPullReads(true) }},
			"has no merge commit": {withoutCommit, func(*fixture) {}},
		} {
			t.Run(name+" at read "+strconv.Itoa(read), func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				first, req := f.service(), f.request()
				f.onRequest(http.MethodGet, "/repos/example-user/homelab/git/ref/heads/main", read, func() {
					if _, err := first.Merge(t.Context(), req); err != nil {
						t.Errorf("the first request: %v", err)
					}
					unclear.after(f)
				})
				_, err := f.serviceVia(unclear.transport).Merge(t.Context(), req)
				if refusal, ok := errors.AsType[*delegatedmerge.Refusal](err); !ok || refusal.Code != delegatedmerge.CodeUnavailable {
					t.Errorf("error = %v, want %s", err, delegatedmerge.CodeUnavailable)
				}
			})
		}
	}
}

func TestMergeFindsThatAnotherHeadWasMergedMeanwhile(t *testing.T) {
	t.Parallel()

	const lastRead = 2
	f := newFixture(t)
	f.onRequest(http.MethodGet, pullPath, lastRead, func() {
		f.repo.Commit(branch, "late", map[string]string{ntfyFile: "image: ntfy:3\n"})
		f.repo.MergePull(1, "merged by hand")
	})
	_, err := f.service().Merge(t.Context(), f.request())
	if refusal, ok := errors.AsType[*delegatedmerge.Refusal](err); !ok || refusal.Code != delegatedmerge.CodeHeadMoved {
		t.Errorf("error = %v, want %s", err, delegatedmerge.CodeHeadMoved)
	}
}

func TestMergeReportsAMovedBaseWithoutItsTrailers(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.onRequest(http.MethodPut, mergePath, 1, func() { f.repo.Commit("main", "late", map[string]string{"README": "hello\n"}) })
	_, err := f.serviceVia(roundTripper(func(r *http.Request) (*http.Response, error) {
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil || !strings.Contains(r.URL.Path, "/git/commits/") {
			return resp, err
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		resp.Body, resp.ContentLength = io.NopCloser(strings.NewReader(strings.ReplaceAll(string(body), "Doorstep-Approved", "Dropped"))), -1
		resp.Header.Del("Content-Length")
		return resp, err
	})).Merge(t.Context(), f.request())
	assertMovedBase(t, err)
}

func TestMergeLeavesABaseThatMovedToThePersonWhoMerged(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	req := f.request()
	late := f.repo.Commit("main", "late", map[string]string{"README": "hello\n"})
	f.repo.MergePull(1, "merged by hand")
	result, err := f.service().Merge(t.Context(), req)
	if err != nil || !result.AlreadyMerged || result.MergedOntoSHA != late {
		t.Errorf("result = %+v, %v, want already merged onto %s", result, err, late)
	}
}

func (f *fixture) assertMisplaced(err error, branch string) {
	f.t.Helper()
	refusal, ok := errors.AsType[*delegatedmerge.Refusal](err)
	if !ok || refusal.Code != delegatedmerge.CodeMergedWrongBase {
		f.t.Fatalf("error = %v, want %s", err, delegatedmerge.CodeMergedWrongBase)
	}
	sha, _ := f.repo.BranchSHA(branch)
	want := core.MisplacedMerge{PullRequest: 1, Commit: core.Commit{Repository: "example-user/homelab", SHA: sha}, ExpectedBranch: "main", ActualBranch: branch}
	if len(f.alerts.merges) == 0 || f.alerts.merges[len(f.alerts.merges)-1] != want {
		f.t.Errorf("alerts = %+v, want %+v", f.alerts.merges, want)
	}
	if head, _ := f.repo.BranchSHA("main"); head != f.base {
		f.t.Errorf("main moved to %s", head)
	}
}

func TestMergeReportsAMergeIntoTheWrongBranch(t *testing.T) {
	t.Parallel()

	for _, target := range []string{"deploy/ntfy", "release"} {
		for _, lost := range []bool{false, true} {
			t.Run(target+" answer lost "+strconv.FormatBool(lost), func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				f.repo.CreateBranch(target, "main")
				f.onRequest(http.MethodPut, mergePath, 1, func() { f.repo.SetPullBase(1, target) })
				var transport http.RoundTripper
				if lost {
					transport = failOnce(http.MethodPut, mergePath, http.StatusBadGateway, true)
				}
				service := f.serviceVia(transport)
				_, err := service.Merge(t.Context(), f.request())
				f.assertMisplaced(err, target)
				results := f.details(core.AuditMergeResult)
				if len(results) != 1 || results[0].Outcome != "merged_into_wrong_base" || results[0].MergedInto != target {
					t.Errorf("audited results = %+v", results)
				}

				_, err = service.Merge(t.Context(), f.request())
				f.assertMisplaced(err, target)
				service.SettlePending(t.Context())
				if len(f.alerts.merges) != 1 {
					t.Errorf("alerts = %+v, want one", f.alerts.merges)
				}
			})
		}
	}
}

func TestMergeDoesNotClaimAMergeItCannotVerify(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.onRequest(http.MethodPut, mergePath, 1, func() { f.repo.FailPullReads(true) })
	service, req := f.service(), f.request()
	_, err := service.Merge(t.Context(), req)
	if refusal, ok := errors.AsType[*delegatedmerge.Refusal](err); !ok || refusal.Code != delegatedmerge.CodeUnavailable {
		t.Fatalf("error = %v, want %s", err, delegatedmerge.CodeUnavailable)
	}
	if results := f.details(core.AuditMergeResult); len(results) != 1 || results[0].Outcome != "merged_unverified" || results[0].MergeCommitSHA == "" {
		t.Errorf("audited results = %+v", results)
	}
	f.repo.FailPullReads(false)
	if result, err := service.Merge(t.Context(), req); err != nil || !result.AlreadyMerged {
		t.Errorf("repeated request = %+v, %v, want already merged", result, err)
	}
}

func TestMergeDoesNotAlertOnTrailersAlone(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.repo.CreateBranch("release", "main")
	f.repo.SetPullBase(1, "release")
	f.repo.MergePull(1, "by hand\n\nDoorstep-Approved-Head: "+f.head+"\nDoorstep-Approved-Base: main")
	service := f.service()
	_, err := service.Merge(t.Context(), f.request())
	refusal, ok := errors.AsType[*delegatedmerge.Refusal](err)
	if !ok || refusal.Code != delegatedmerge.CodeMergedWrongBase || strings.Contains(refusal.Message, "undone") {
		t.Errorf("error = %v, want %s without asking anyone to undo it", err, delegatedmerge.CodeMergedWrongBase)
	}
	service.SettlePending(t.Context())
	if len(f.alerts.merges) != 0 {
		t.Errorf("alerts = %+v, want none", f.alerts.merges)
	}
}

func TestMergeDoesNotCreditTheApproverForSomeoneElsesMerge(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, base, outcome string
		late                bool
		want                delegatedmerge.Code
	}{
		{name: "into the source branch", base: "main", outcome: "already_merged"},
		{name: "onto a commit that came in between", base: "main", late: true, outcome: "already_merged"},
		{name: "into another branch", base: "release", outcome: "not_merged", want: delegatedmerge.CodeWrongBase},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.repo.CreateBranch("release", "main")
			f.onRequest(http.MethodPut, mergePath, 1, func() {
				f.repo.SetPullBase(1, tt.base)
				if tt.late {
					f.repo.Commit(tt.base, "late", map[string]string{"README": "hello\n"})
				}
				f.repo.MergePull(1, "merged by hand")
			})
			result, err := f.service().Merge(t.Context(), f.request())
			refusal, refused := errors.AsType[*delegatedmerge.Refusal](err)
			if tt.want == "" && (err != nil || !result.AlreadyMerged) || tt.want != "" && (!refused || refusal.Code != tt.want) {
				t.Errorf("result = %+v, %v, want code %q", result, err, tt.want)
			}
			if results := f.details(core.AuditMergeResult); len(results) != 1 || results[0].Outcome != tt.outcome {
				t.Errorf("audited results = %+v, want %s", results, tt.outcome)
			}
			if len(f.alerts.merges) != 0 {
				t.Errorf("alerts = %+v, want none", f.alerts.merges)
			}
		})
	}
}

func TestMergeStopsWhenGitHubRefuses(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.repo.BlockMerges(1)
	_, err := f.service().Merge(t.Context(), f.request())
	f.assertStopped(err, delegatedmerge.CodeMergeRejected, "not_merged")
}

func TestMergeStopsWhenTheApproverIsRevokedWhileChecking(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		tokens tokenRoles
		want   delegatedmerge.Code
	}{
		{"revoked", tokenRoles{err: core.ErrNotFound}, delegatedmerge.CodeForbidden},
		{"database down", tokenRoles{err: errors.New("connection refused")}, delegatedmerge.CodeUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.tokens = &tt.tokens
			_, err := f.service().Merge(t.Context(), f.request())
			f.assertStopped(err, tt.want, "not_merged")
		})
	}
}

func TestMergeNeedsTheAuditRecordFirst(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.audit.fail = true
	if _, err := f.service().Merge(t.Context(), f.request()); err == nil {
		t.Error("Merge succeeded without an audit record")
	}
	f.assertNotMerged()
}

func TestMergeSettlesAnUnknownOutcome(t *testing.T) {
	t.Parallel()

	for _, reached := range []bool{true, false} {
		name := "merge lost on the way"
		if reached {
			name = "answer lost on the way"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			service := f.serviceVia(failOnce(http.MethodPut, mergePath, http.StatusBadGateway, reached))
			result, err := service.Merge(t.Context(), f.request())
			if reached {
				if err != nil || result.MergeCommitSHA != f.repo.Commits("main")[0].SHA {
					t.Errorf("result = %+v, %v, want the merge that happened", result, err)
				}
				return
			}
			f.assertStopped(err, delegatedmerge.CodeUnavailable, "unknown")
		})
	}
}

func TestMergeRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	const repository = "/repos/example-user/homelab/"
	paths := func(f *fixture) map[string]string {
		return map[string]string{
			"pull request": pullPath,
			"base branch":  repository + "git/ref/heads/main",
			"commits":      repository + "compare/" + f.base + "..." + f.head,
			"push history": repository + "activity",
			"check runs":   repository + "commits/" + f.head + "/check-runs",
			"statuses":     repository + "commits/" + f.head + "/status",
		}
	}
	for name := range paths(newFixture(t)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			service := f.serviceVia(failOnce(http.MethodGet, paths(f)[name], http.StatusInternalServerError, false))
			_, err := service.Merge(t.Context(), f.request())
			f.assertRefused(err, delegatedmerge.CodeUnavailable)
		})
	}
}

func TestRejectRecordsUnreadableRequests(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	req := f.request()
	req.Reason = "bad\x00\nreason"
	f.assertRefused(f.service().Reject(t.Context(), req, "malformed JSON"), delegatedmerge.CodeInvalidRequest)
	if got := f.details(core.AuditMergeRequest)[0].Reason; got != "bad reason" {
		t.Errorf("audited reason = %q, want it cleaned", got)
	}
}

func TestNewNeedsItsDependencies(t *testing.T) {
	t.Parallel()

	if _, err := delegatedmerge.New(delegatedmerge.Options{}); err == nil {
		t.Error("New accepted a catalog without delegated_merge")
	}
	if _, err := delegatedmerge.New(delegatedmerge.Options{Catalog: config.Catalog{DelegatedMerge: &config.DelegatedMerge{}}}); err == nil {
		t.Error("New accepted missing dependencies")
	}
}
