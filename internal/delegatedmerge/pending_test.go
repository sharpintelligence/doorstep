package delegatedmerge_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/delegatedmerge"
	"github.com/sharpintelligence/doorstep/internal/github"
)

func (f *fixture) lastOutcome() string {
	f.t.Helper()
	results := f.details(core.AuditMergeResult)
	if len(results) == 0 {
		return ""
	}
	return results[len(results)-1].Outcome
}

func TestSettlePendingVerifiesAMergeNobodyAsksAboutAgain(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, base, outcome string
		alerts              int
	}{
		{"source branch", "main", "merged", 0},
		{"wrong branch", "deploy/ntfy", "merged_into_wrong_base", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.repo.CreateBranch("deploy/ntfy", "main")
			f.onRequest(http.MethodPut, mergePath, 1, func() {
				f.repo.SetPullBase(1, tt.base)
				f.repo.FailPullReads(true)
			})
			if _, err := f.service().Merge(t.Context(), f.request()); err == nil {
				t.Fatal("Merge reported a merge it could not verify")
			}
			restarted := f.service()
			restarted.SettlePending(t.Context())
			if got := f.lastOutcome(); got != "merged_unverified" {
				t.Errorf("outcome while GitHub cannot be read = %q", got)
			}
			f.repo.FailPullReads(false)
			for range 2 {
				restarted.SettlePending(t.Context())
			}
			if got := f.lastOutcome(); got != tt.outcome || len(f.alerts.merges) != tt.alerts || len(f.details(core.AuditMergeResult)) != 2 {
				t.Errorf("outcome = %q, alerts = %+v, results = %+v", got, f.alerts.merges, f.details(core.AuditMergeResult))
			}
		})
	}
}

func TestSettlePendingFinishesAfterACrash(t *testing.T) {
	t.Parallel()

	for _, merged := range []bool{true, false} {
		f := newFixture(t)
		want := "merged"
		if !merged {
			want = "not_merged"
			f.repo.BlockMerges(1)
		}
		f.onRequest(http.MethodPut, mergePath, 1, func() { f.audit.setFail(true) })
		result, err := f.service().Merge(t.Context(), f.request())
		if merged != (err == nil) || merged != (result.MergeCommitSHA != "") {
			t.Fatalf("Merge = %+v, %v", result, err)
		}
		f.audit.setFail(false)
		f.service().SettlePending(t.Context())
		if got := f.lastOutcome(); got != want {
			t.Errorf("outcome = %q, want %q", got, want)
		}
	}
}

func TestSettlePendingRecordsABaseThatMovedBeforeACrash(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	late := ""
	f.onRequest(http.MethodPut, mergePath, 1, func() {
		late = f.repo.Commit("main", "late", map[string]string{"README": "hello\n"})
		f.audit.setFail(true)
	})
	if _, err := f.service().Merge(t.Context(), f.request()); err == nil {
		t.Fatal("Merge reported success")
	}
	f.audit.setFail(false)
	f.alerts.before = func() {
		if results := f.details(core.AuditMergeResult); len(results) != 0 {
			t.Errorf("the final result was written before the alert, which a stop in between would lose: %+v", results)
		}
	}
	for range 2 {
		f.service().SettlePending(t.Context())
	}
	results := f.details(core.AuditMergeResult)
	if len(results) != 1 || results[0].Outcome != "merged_onto_moved_base" || results[0].BaseSHA != f.base || results[0].MergedOntoSHA != late {
		t.Errorf("audited results = %+v", results)
	}
	merged := f.repo.Commits("main")[0].SHA
	want := core.MisplacedMerge{
		PullRequest: 1, Commit: core.Commit{Repository: "example-user/homelab", SHA: merged}, ExpectedBranch: "main", ActualBranch: "main", ExpectedBase: f.base, ActualBase: late,
	}
	if len(f.alerts.merges) != 1 || f.alerts.merges[0] != want {
		t.Errorf("alerts = %+v, want one %+v", f.alerts.merges, want)
	}
}

func TestSettlePendingIsSilentAboutAMergeThatWasReviewedAgain(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.repo.BlockMerges(1)
	f.onRequest(http.MethodPut, mergePath, 1, func() { f.audit.setFail(true) })
	if _, err := f.service().Merge(t.Context(), f.request()); err == nil {
		t.Fatal("Merge reported success")
	}
	f.audit.setFail(false)
	late := f.repo.Commit("main", "late", map[string]string{"README": "hello\n"})
	if result, err := f.service().Merge(t.Context(), f.request()); err != nil || result.MergedOntoSHA != late {
		t.Fatalf("the renewed request = %+v, %v", result, err)
	}
	f.service().SettlePending(t.Context())
	if got := f.lastOutcome(); got != "merged_onto_moved_base" || len(f.alerts.merges) != 0 {
		t.Errorf("outcome = %q, alerts = %+v, want none, because the merge was reviewed against its base", got, f.alerts.merges)
	}
}

func TestSettlePendingLeavesAPersonsMergeOntoAnotherCommitAlone(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.onRequest(http.MethodPut, mergePath, 1, func() {
		f.repo.Commit("main", "late", map[string]string{"README": "hello\n"})
		f.repo.MergePull(1, "merged by hand")
		f.audit.setFail(true)
	})
	if result, err := f.service().Merge(t.Context(), f.request()); err != nil || !result.AlreadyMerged {
		t.Fatalf("Merge = %+v, %v", result, err)
	}
	f.audit.setFail(false)
	f.service().SettlePending(t.Context())
	if got := f.lastOutcome(); got != "already_merged" || len(f.alerts.merges) != 0 {
		t.Errorf("outcome = %q, alerts = %+v, want none", got, f.alerts.merges)
	}
}

func TestSettlePendingLeavesAPersonsMergeElsewhereAlone(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.repo.CreateBranch("release", "main")
	f.onRequest(http.MethodPut, mergePath, 1, func() {
		f.repo.SetPullBase(1, "release")
		f.repo.MergePull(1, "merged by hand")
		f.audit.setFail(true)
	})
	if _, err := f.service().Merge(t.Context(), f.request()); err == nil {
		t.Fatal("Merge reported success")
	}
	f.audit.setFail(false)
	f.service().SettlePending(t.Context())
	if got := f.lastOutcome(); got != "not_merged" || len(f.alerts.merges) != 0 {
		t.Errorf("outcome = %q, alerts = %+v, want none", got, f.alerts.merges)
	}
}

func TestSettlePendingAlertsOnceWhenItCannotVerify(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.onRequest(http.MethodPut, mergePath, 1, func() { f.repo.FailPullReads(true) })
	if _, err := f.service().Merge(t.Context(), f.request()); err == nil {
		t.Fatal("Merge reported a merge it could not verify")
	}
	f.age = 5 * time.Minute
	f.service().SettlePending(t.Context())
	if len(f.alerts.merges) != 0 {
		t.Fatalf("alerts after a short outage = %+v", f.alerts.merges)
	}
	f.age = 20 * time.Minute
	for range 3 {
		f.service().SettlePending(t.Context())
	}
	want := core.MisplacedMerge{PullRequest: 1, Commit: core.Commit{Repository: "example-user/homelab"}, ExpectedBranch: "main"}
	if len(f.alerts.merges) != 1 || f.alerts.merges[0] != want {
		t.Errorf("alerts = %+v, want one %+v", f.alerts.merges, want)
	}
	f.repo.FailPullReads(false)
	f.service().SettlePending(t.Context())
	if got := f.lastOutcome(); got != "merged" {
		t.Errorf("outcome = %q, want merged", got)
	}
}

func TestMergeTellsTheCallerWhatWasMergedWithoutTheAuditLog(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.repo.CreateBranch("deploy/ntfy", "main")
	f.onRequest(http.MethodPut, mergePath, 1, func() {
		f.repo.SetPullBase(1, "deploy/ntfy")
		f.audit.setFail(true)
	})
	service := f.service()
	for range 2 {
		_, err := service.Merge(t.Context(), f.request())
		f.assertMisplaced(err, "deploy/ntfy")
	}

	f = newFixture(t)
	f.onRequest(http.MethodPut, mergePath, 1, func() {
		f.repo.Commit("main", "late", map[string]string{"README": "hello\n"})
		f.audit.setFail(true)
	})
	service, req := f.service(), f.request()
	for range 2 {
		_, err := service.Merge(t.Context(), req)
		if refusal, ok := errors.AsType[*delegatedmerge.Refusal](err); !ok || refusal.Code != delegatedmerge.CodeMergedMovedBase {
			t.Errorf("error = %v, want %s", err, delegatedmerge.CodeMergedMovedBase)
		}
	}

	f = newFixture(t)
	f.onRequest(http.MethodPut, mergePath, 1, func() {
		f.repo.FailPullReads(true)
		f.audit.setFail(true)
	})
	_, err := f.service().Merge(t.Context(), f.request())
	if refusal, ok := errors.AsType[*delegatedmerge.Refusal](err); !ok || refusal.Code != delegatedmerge.CodeUnavailable {
		t.Errorf("error = %v, want %s", err, delegatedmerge.CodeUnavailable)
	}
}

func TestMergeSortsGitHubsRefusals(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		message string
		want    delegatedmerge.Code
	}{
		{"base moved", http.StatusMethodNotAllowed, "Base branch was modified. Review and try the merge again.", delegatedmerge.CodeUnavailable},
		{"unfamiliar", http.StatusMethodNotAllowed, "Pull Request is not mergeable", delegatedmerge.CodeUnavailable},
		{"unfamiliar conflict", http.StatusConflict, "Merge already in progress", delegatedmerge.CodeUnavailable},
		{"unprocessable", http.StatusUnprocessableEntity, "Validation Failed", delegatedmerge.CodeUnavailable},
		{"head moved", http.StatusConflict, "Head branch was modified. Review and try the merge again.", delegatedmerge.CodeHeadMoved},
		{"squash merging off", http.StatusMethodNotAllowed, "Squash merges are not allowed on this repository.", delegatedmerge.CodeMergeRejected},
		{"review missing", http.StatusMethodNotAllowed, "At least 1 approving review is required by reviewers with write access.", delegatedmerge.CodeMergeRejected},
		{"ruleset", http.StatusMethodNotAllowed, "Repository rule violations found", delegatedmerge.CodeMergeRejected},
		{"workflow file", http.StatusForbidden, "refusing to allow a GitHub App to create or update workflow `.github/workflows/ci.yml` without `workflows` permission", delegatedmerge.CodeWorkflowsNotAllowed},
		{"permission missing", http.StatusForbidden, "Resource not accessible by integration", delegatedmerge.CodeMergeRejected},
		{"unfamiliar prohibition", http.StatusForbidden, "Forbidden", delegatedmerge.CodeUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			_, err := f.serviceVia(answerMerge(tt.status, tt.message)).Merge(t.Context(), f.request())
			f.assertStopped(err, tt.want, "not_merged")
		})
	}
}

func TestMergeOfABranchBehindItsBase(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		message string
		want    delegatedmerge.Code
	}{
		{"ruleset", http.StatusMethodNotAllowed, "Repository rule violations found", delegatedmerge.CodeNotMergeable},
		{"branch protection", http.StatusMethodNotAllowed, "Head branch is not up to date with the base branch.", delegatedmerge.CodeNotMergeable},
		{"head moved", http.StatusConflict, "Head branch was modified. Review and try the merge again.", delegatedmerge.CodeHeadMoved},
		{"workflow file", http.StatusForbidden, "refusing to allow a GitHub App to create or update workflow `.github/workflows/ci.yml` without `workflows` permission", delegatedmerge.CodeWorkflowsNotAllowed},
		{"permission missing", http.StatusForbidden, "Resource not accessible by integration", delegatedmerge.CodeMergeRejected},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.repo.SetMergeableState(github.MergeableBehind)
			_, err := f.serviceVia(answerMerge(tt.status, tt.message)).Merge(t.Context(), f.request())
			f.assertStopped(err, tt.want, "not_merged")
		})
	}
	t.Run("the App may bypass the rule", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.repo.SetMergeableState(github.MergeableBehind)
		if _, err := f.service().Merge(t.Context(), f.request()); err != nil {
			t.Errorf("error = %v, want a merge", err)
		}
	})
}
