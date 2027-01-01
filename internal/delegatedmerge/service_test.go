package delegatedmerge_test

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/delegatedmerge"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

func TestMerge(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	req := f.request()
	result, err := f.service().Merge(t.Context(), req)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	merged := f.repo.Commits("main")[0]
	want := delegatedmerge.Result{Repository: "example-user/homelab", PullRequest: 1, HeadSHA: f.head, MergeCommitSHA: merged.SHA, MergedOntoSHA: f.base}
	if result != want {
		t.Errorf("result = %+v, want %+v", result, want)
	}
	wantMessage := strings.Join([]string{
		"Update ntfy (#1)",
		"",
		"Doorstep-Approved-By: token:reviewer",
		"Doorstep-Approved-Head: " + f.head,
		"Doorstep-Approved-Base: main",
		"Doorstep-Approved-Base-Commit: " + f.base,
		"Doorstep-Approval-Reason: minor release, changelog reviewed",
		"Doorstep-Approval-Policy: policy-2026.1",
		"Doorstep-Approval-Evidence: https://reviews.example.com/runs/42",
	}, "\n")
	if merged.Message != wantMessage {
		t.Errorf("merge commit message:\n%s\nwant:\n%s", merged.Message, wantMessage)
	}
	requests, results := f.details(core.AuditMergeRequest), f.details(core.AuditMergeResult)
	if len(requests) != 1 || len(results) != 1 {
		t.Fatalf("audit = %+v %+v, want one request and one result", requests, results)
	}
	if r := requests[0]; r.Outcome != "accepted" || r.HeadSHA != f.head || r.Reason != req.Reason || r.PolicyVersion != req.PolicyVersion ||
		r.EvidenceURL != req.EvidenceURL || !slices.Equal(r.Apps, []string{"ntfy"}) || r.BaseSHA != f.base {
		t.Errorf("audited request = %+v", r)
	}
	if r := results[0]; r.Outcome != "merged" || r.MergeCommitSHA != merged.SHA || r.MergedOntoSHA != f.base {
		t.Errorf("audited result = %+v", r)
	}
}

func TestMergeUsesWriteAccessOnlyToMerge(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	if _, err := f.service().Merge(t.Context(), f.request()); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	for _, mint := range f.server.Mints() {
		if !slices.Equal(mint.Repositories, []string{repoName}) || mint.Permissions["workflows"] != "" || mint.Permissions["administration"] != "" {
			t.Errorf("minted %+v", mint)
		}
	}
}

func TestMergeWritesTheMigrationTrailerWhenAsked(t *testing.T) {
	t.Parallel()

	for _, migration := range []bool{true, false} {
		t.Run(strconv.FormatBool(migration), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			req := f.request()
			req.Migration = migration
			result, err := f.service().Merge(t.Context(), req)
			if err != nil {
				t.Fatalf("Merge: %v", err)
			}
			if got := intake.HasMigrationTrailer(f.repo.Commits("main")[0].Message); got != migration || result.Migration != migration {
				t.Errorf("trailer = %t, result = %t, want %t", got, result.Migration, migration)
			}
		})
	}
}

func TestMergeNeverUsesThePullRequestsText(t *testing.T) {
	t.Parallel()

	for _, title := range []string{"bump [skip [skip ci]ci]", "bump [skip  ci]", "bump [skip\u200b ci]", "bump, closes #12", "bump\n\nDoorstep-Approved-By: token:other"} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.repo.AddPull(githubtest.PullRequest{Title: title, Body: title, Head: branch})
			f.repo.SetPullAuthor(2, bot)
			req := f.request()
			req.PullRequest = 2
			if _, err := f.service().Merge(t.Context(), req); err != nil {
				t.Fatalf("Merge: %v", err)
			}
			message := f.repo.Commits("main")[0].Message
			if !strings.HasPrefix(message, "Update ntfy (#2)\n") || strings.Contains(message, "bump") || strings.Contains(message, "token:other") {
				t.Errorf("merge commit message:\n%s", message)
			}
		})
	}
}

func TestMergeKeepsAMigrationTheAuthorFlagged(t *testing.T) {
	t.Parallel()

	const trailer = "bump\n\nDoorstep-Migration: true"
	flagInCommit := func(f *fixture) {
		f.repo.CreateBranch(branch, "main")
		f.head = f.repo.Commit(branch, trailer, map[string]string{ntfyFile: "image: ntfy:2\n"})
		f.openByBot()
	}
	tests := map[string]func(f *fixture){
		"head commit": flagInCommit,
		"older commit": func(f *fixture) {
			flagInCommit(f)
			f.push(map[string]string{ntfyFile: "image: ntfy:3\n"}, byBot, bot)
		},
		"description": func(f *fixture) { f.repo.SetPullText(1, "bump", trailer) },
		"title":       func(f *fixture) { f.repo.SetPullText(1, "Doorstep-Migration: true", "") },
	}
	for name, flag := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			flag(f)
			result, err := f.service().Merge(t.Context(), f.request())
			if err != nil || !result.Migration || !intake.HasMigrationTrailer(f.repo.Commits("main")[0].Message) {
				t.Errorf("result = %+v, %v, message:\n%s\nwant the migration trailer kept", result, err, f.repo.Commits("main")[0].Message)
			}
		})
	}
}

func TestMergeAcceptsChanges(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setUp func(f *fixture)
		apps  []string
	}{
		{"several apps with all their checks", func(f *fixture) {
			f.repropose(map[string]string{ntfyFile: "image: ntfy:2\n", grafanaFile: "version: 2\n"})
			f.server.SetCheckRuns(owner, repoName, f.head, green, githubtest.CheckRun{ID: 2, Name: "render", Status: "completed", Conclusion: "success"})
		}, []string{"ntfy", "grafana"}},
		{"several pushes by the author", func(f *fixture) {
			f.push(map[string]string{ntfyFile: "image: ntfy:3\n"}, byBot, bot)
		}, []string{"ntfy"}},
		{"a commit the author signed", func(f *fixture) {
			f.repo.IdentifyCommit(f.head, githubtest.CommitIdentity{Author: bot, Committer: bot, Verified: true})
		}, []string{"ntfy"}},
		{"a base that moved on since the branch started", func(f *fixture) {
			f.base = f.repo.Commit("main", "unrelated", map[string]string{"kubernetes/apps/unmanaged/app.yaml": "image: unmanaged:2\n"})
		}, []string{"ntfy"}},
		{"the largest file list that is complete", func(f *fixture) {
			f.repropose(manyFiles(299))
		}, []string{"ntfy"}},
		{"activity of an earlier branch of the same name", func(f *fixture) {
			f.repo.ForgetBranchActivity(branch)
			f.repo.RecordBranchCreation(branch, f.base, intruder)
			f.repo.RecordBranchUpdate(branch, "branch_deletion", f.base, strings.Repeat("0", 40), intruder)
			f.repo.RecordBranchCreation(branch, f.head, bot)
		}, []string{"ntfy"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tt.setUp(f)
			if _, err := f.service().Merge(t.Context(), f.request()); err != nil {
				t.Fatalf("Merge: %v", err)
			}
			if requests := f.details(core.AuditMergeRequest); len(requests) != 1 || !slices.Equal(requests[0].Apps, tt.apps) {
				t.Errorf("audited requests = %+v, want one for apps %v", requests, tt.apps)
			}
		})
	}
}

type refusalCase struct {
	name   string
	want   delegatedmerge.Code
	setUp  func(f *fixture)
	change func(req *delegatedmerge.Request)
}

func runRefusals(t *testing.T, tests []refusalCase) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			if tt.setUp != nil {
				tt.setUp(f)
			}
			req := f.request()
			if tt.change != nil {
				tt.change(&req)
			}
			_, err := f.service().Merge(t.Context(), req)
			f.assertRefused(err, tt.want)
		})
	}
}

func TestMergeRefusesCallers(t *testing.T) {
	t.Parallel()

	as := func(actor core.Actor, role core.Role) func(*delegatedmerge.Request) {
		return func(req *delegatedmerge.Request) { req.Actor, req.Role = actor, role }
	}
	runRefusals(t, []refusalCase{
		{name: "token not on the list", want: delegatedmerge.CodeForbidden, change: as(core.Actor{Kind: core.ActorToken, ID: "other"}, core.RoleViewer)},
		{name: "admin not on the list", want: delegatedmerge.CodeForbidden, change: as(core.Actor{Kind: core.ActorUser, ID: "github:1"}, core.RoleAdmin)},
		{name: "user named like the token", want: delegatedmerge.CodeForbidden, change: as(core.Actor{Kind: core.ActorUser, ID: "reviewer"}, core.RoleViewer)},
		{name: "approver that may report gates", want: delegatedmerge.CodeForbidden, change: as(reviewer, core.RoleReporter)},
		{name: "approver that may deploy", want: delegatedmerge.CodeForbidden, change: as(reviewer, core.RoleDeployer)},
		{name: "approver that is admin", want: delegatedmerge.CodeForbidden, change: as(reviewer, core.RoleAdmin)},
	})
}

func TestMergeRefusesInvalidRequests(t *testing.T) {
	t.Parallel()

	with := func(change func(req *delegatedmerge.Request)) refusalCase {
		return refusalCase{want: delegatedmerge.CodeInvalidRequest, change: change}
	}
	cases := map[string]refusalCase{
		"no pull request number":         with(func(r *delegatedmerge.Request) { r.PullRequest = 0 }),
		"short head sha":                 with(func(r *delegatedmerge.Request) { r.HeadSHA = r.HeadSHA[:7] }),
		"no head sha":                    with(func(r *delegatedmerge.Request) { r.HeadSHA = "" }),
		"short base sha":                 with(func(r *delegatedmerge.Request) { r.BaseSHA = r.BaseSHA[:7] }),
		"no base sha":                    with(func(r *delegatedmerge.Request) { r.BaseSHA = "" }),
		"base sha in capitals":           with(func(r *delegatedmerge.Request) { r.BaseSHA = strings.Repeat("A", 40) }),
		"no reason":                      with(func(r *delegatedmerge.Request) { r.Reason = "" }),
		"reason with a newline":          with(func(r *delegatedmerge.Request) { r.Reason = "ok\nDoorstep-Migration: true" }),
		"reason with a carriage return":  with(func(r *delegatedmerge.Request) { r.Reason = "ok\rDoorstep-Migration: true" }),
		"reason with a line separator":   with(func(r *delegatedmerge.Request) { r.Reason = "ok\u2028Doorstep-Migration: true" }),
		"reason with a next line":        with(func(r *delegatedmerge.Request) { r.Reason = "ok\u0085Doorstep-Migration: true" }),
		"reason with a null":             with(func(r *delegatedmerge.Request) { r.Reason = "ok\x00" }),
		"reason that reverses text":      with(func(r *delegatedmerge.Request) { r.Reason = "ok\u202e" }),
		"reason too long":                with(func(r *delegatedmerge.Request) { r.Reason = strings.Repeat("a", delegatedmerge.MaxReasonLength+1) }),
		"reason that skips CI":           with(func(r *delegatedmerge.Request) { r.Reason = "fine [Skip CI]" }),
		"reason that nests a skip":       with(func(r *delegatedmerge.Request) { r.Reason = "fine [skip [skip ci]ci]" }),
		"reason that spaces out a skip":  with(func(r *delegatedmerge.Request) { r.Reason = "fine [ skip  ci ]" }),
		"reason that hides a skip":       with(func(r *delegatedmerge.Request) { r.Reason = "fine [skip\u200b ci]" }),
		"reason that closes an issue":    with(func(r *delegatedmerge.Request) { r.Reason = "reviewed, Closes #12" }),
		"reason that closes elsewhere":   with(func(r *delegatedmerge.Request) { r.Reason = "fixes: example-user/other#12" }),
		"reason that closes by GH":       with(func(r *delegatedmerge.Request) { r.Reason = "resolved GH-12" }),
		"reason that closes by link":     with(func(r *delegatedmerge.Request) { r.Reason = "fixed https://github.com/example-user/homelab/issues/12" }),
		"policy version that closes":     with(func(r *delegatedmerge.Request) { r.PolicyVersion = "fixes:GH-12" }),
		"evidence that closes":           with(func(r *delegatedmerge.Request) { r.EvidenceURL = "https://reviews.example.com/fixes:a/b#12" }),
		"evidence with brackets":         with(func(r *delegatedmerge.Request) { r.EvidenceURL = "https://reviews.example.com/[ci]" }),
		"no policy version":              with(func(r *delegatedmerge.Request) { r.PolicyVersion = "" }),
		"policy version with a newline":  with(func(r *delegatedmerge.Request) { r.PolicyVersion = "1\nDoorstep-Migration: true" }),
		"no evidence":                    with(func(r *delegatedmerge.Request) { r.EvidenceURL = "" }),
		"evidence with a newline":        with(func(r *delegatedmerge.Request) { r.EvidenceURL += "\nDoorstep-Migration: true" }),
		"evidence over http":             with(func(r *delegatedmerge.Request) { r.EvidenceURL = "http://reviews.example.com/" }),
		"evidence with a password":       with(func(r *delegatedmerge.Request) { r.EvidenceURL = "https://a:b@reviews.example.com/" }),
		"evidence that is not a web URL": with(func(r *delegatedmerge.Request) { r.EvidenceURL = "javascript:alert(1)" }),
	}
	var tests []refusalCase
	for name, tt := range cases {
		tt.name = name
		tests = append(tests, tt)
	}
	runRefusals(t, tests)
}

func TestMergeRefusesPullRequests(t *testing.T) {
	t.Parallel()

	runRefusals(t, []refusalCase{
		{name: "unknown repository", want: delegatedmerge.CodeNotFound, change: func(r *delegatedmerge.Request) { r.Repository = "example-user/other" }},
		{name: "unknown pull request", want: delegatedmerge.CodeNotFound, change: func(r *delegatedmerge.Request) { r.PullRequest = 99 }},
		{name: "stale head", want: delegatedmerge.CodeHeadMoved, setUp: func(f *fixture) {
			approved := f.head
			f.push(map[string]string{ntfyFile: "image: ntfy:3\n"}, byBot, bot)
			f.head = approved
		}},
		{name: "another base commit", want: delegatedmerge.CodeBaseMoved, change: func(r *delegatedmerge.Request) { r.BaseSHA = r.HeadSHA }},
		{name: "draft", want: delegatedmerge.CodeDraft, setUp: func(f *fixture) { f.repo.SetPullDraft(1, true) }},
		{name: "closed", want: delegatedmerge.CodeClosed, setUp: func(f *fixture) { f.repo.ClosePull(1) }},
		{name: "fork", want: delegatedmerge.CodeFork, setUp: func(f *fixture) { f.repo.SetPullHeadRepo(1, "mallory/homelab") }},
		{name: "deleted fork", want: delegatedmerge.CodeFork, setUp: func(f *fixture) { f.repo.SetPullHeadRepo(1, "") }},
		{name: "base is not the source branch", want: delegatedmerge.CodeWrongBase, setUp: func(f *fixture) {
			f.repo.CreateBranch("release", "main")
			f.repo.SetPullBase(1, "release")
		}},
		{name: "conflict with the base", want: delegatedmerge.CodeNotMergeable, setUp: func(f *fixture) {
			f.repo.Commit("main", "other bump", map[string]string{ntfyFile: "image: ntfy:1.5\n"})
		}},
		{name: "behind a base that requires up-to-date branches", want: delegatedmerge.CodeNotMergeable, setUp: func(f *fixture) {
			f.repo.RequireUpToDate(true)
			f.repo.Commit("main", "unrelated", map[string]string{"README": "hello\n"})
		}},
		{name: "mergeability not known yet", want: delegatedmerge.CodeUnavailable, setUp: func(f *fixture) { f.repo.HoldTestMerge(1, false) }},
		{name: "test merge of an older base", want: delegatedmerge.CodeUnavailable, setUp: func(f *fixture) {
			f.repo.HoldTestMerge(1, true)
			f.repo.Commit("main", "unrelated", map[string]string{"README": "hello\n"})
		}},
	})
}

func TestMergeRefusesAuthors(t *testing.T) {
	t.Parallel()

	identified := func(identity githubtest.CommitIdentity) func(f *fixture) {
		return func(f *fixture) { f.repo.IdentifyCommit(f.head, identity) }
	}
	runRefusals(t, []refusalCase{
		{name: "pull request author not on the list", want: delegatedmerge.CodeAuthorNotAllowed, setUp: func(f *fixture) { f.repo.SetPullAuthor(1, intruder) }},
		{name: "pull request author unknown", want: delegatedmerge.CodeAuthorNotAllowed, setUp: func(f *fixture) { f.repo.SetPullAuthor(1, githubtest.Account{}) }},
		{name: "same login under another id", want: delegatedmerge.CodeAuthorNotAllowed, setUp: func(f *fixture) {
			f.repo.SetPullAuthor(1, githubtest.Account{ID: 7, Login: bot.Login})
		}},
		{name: "commit by someone else", want: delegatedmerge.CodeCommitAuthor, setUp: identified(githubtest.CommitIdentity{Author: intruder, Committer: webFlow, Verified: true})},
		{name: "commit GitHub matches to nobody", want: delegatedmerge.CodeCommitAuthor, setUp: identified(githubtest.CommitIdentity{Committer: webFlow, Verified: true})},
		{name: "forged author without a signature", want: delegatedmerge.CodeCommitUnverified, setUp: identified(githubtest.CommitIdentity{Author: bot, Committer: webFlow})},
		{name: "forged author signed by the forger", want: delegatedmerge.CodeCommitAuthor, setUp: identified(githubtest.CommitIdentity{Author: bot, Committer: intruder, Verified: true})},
		{name: "older commit by someone else", want: delegatedmerge.CodeCommitAuthor, setUp: func(f *fixture) {
			f.repo.IdentifyCommit(f.head, githubtest.CommitIdentity{Author: intruder, Committer: intruder, Verified: true})
			f.push(map[string]string{ntfyFile: "image: ntfy:3\n"}, byBot, bot)
		}},
		{name: "signed commit pushed by someone else", want: delegatedmerge.CodePushedByOther, setUp: func(f *fixture) {
			f.push(map[string]string{ntfyFile: "image: evil:1\n"}, byBot, intruder)
		}},
		{name: "branch updated from another base by someone else", want: delegatedmerge.CodeCommitAuthor, setUp: func(f *fixture) {
			f.updateFromAnotherBase(githubtest.CommitIdentity{Author: intruder, Committer: intruder, Verified: true})
		}},
		{name: "branch updated from another base whose commits look like the author's", want: delegatedmerge.CodePushedByOther, setUp: func(f *fixture) {
			f.updateFromAnotherBase(byBot)
		}},
		{name: "branch created by someone else", want: delegatedmerge.CodePushedByOther, setUp: func(f *fixture) {
			f.repo.ForgetBranchActivity(branch)
			f.repo.RecordBranchCreation(branch, f.head, intruder)
		}},
		{name: "another pull request merged into the branch", want: delegatedmerge.CodePushedByOther, setUp: func(f *fixture) {
			before := f.head
			f.head = f.repo.Commit(branch, "squashed", map[string]string{ntfyFile: "image: evil:1\n"})
			f.repo.IdentifyCommit(f.head, byBot)
			f.repo.RecordBranchUpdate(branch, "pr_merge", before, f.head, bot)
		}},
		{name: "push history missing", want: delegatedmerge.CodeUnavailable, setUp: func(f *fixture) { f.repo.ForgetBranchActivity(branch) }},
		{name: "push history behind the head", want: delegatedmerge.CodeUnavailable, setUp: func(f *fixture) {
			f.head = f.repo.Commit(branch, "more", map[string]string{ntfyFile: "image: ntfy:3\n"})
			f.repo.IdentifyCommit(f.head, byBot)
		}},
		{name: "push history without the creation", want: delegatedmerge.CodeIncompleteChange, setUp: func(f *fixture) {
			f.repo.ForgetBranchActivity(branch)
			f.repo.RecordBranchUpdate(branch, "push", f.base, f.head, bot)
		}},
	})
}

func TestMergeRefusesPaths(t *testing.T) {
	t.Parallel()

	changing := func(files map[string]string) func(f *fixture) {
		return func(f *fixture) { f.repropose(files) }
	}
	renaming := func(from, to string) func(f *fixture) {
		return func(f *fixture) {
			content, _ := f.repo.File("main", from)
			f.repo.CreateBranch(branch, "main")
			f.repo.Remove(branch, "move out", from)
			f.head = f.repo.Commit(branch, "move in", map[string]string{to: content})
			for _, commit := range f.repo.Commits(branch)[:2] {
				f.repo.IdentifyCommit(commit.SHA, byBot)
			}
			f.openByBot()
		}
	}
	runRefusals(t, []refusalCase{
		{name: "outside every promoted app", want: delegatedmerge.CodePathNotPromoted, setUp: changing(map[string]string{ntfyFile: "image: ntfy:2\n", "kubernetes/apps/unmanaged/app.yaml": "image: evil\n"})},
		{name: "directory that shares a prefix", want: delegatedmerge.CodePathNotPromoted, setUp: changing(map[string]string{"kubernetes/apps/ntfy-other/app.yaml": "a: b\n"})},
		{name: "workflow", want: delegatedmerge.CodePathProtected, setUp: changing(map[string]string{".github/workflows/ci.yaml": "on: push\n"})},
		{name: "promoted path under .github", want: delegatedmerge.CodePathProtected, setUp: changing(map[string]string{".github/ntfy/app.yaml": "a: b\n"})},
		{name: "promoted path of doorstep itself", want: delegatedmerge.CodePathProtected, setUp: changing(map[string]string{"kubernetes/doorstep/config.yaml": "delegated_merge: {}\n"})},
		{name: "configured never-merge path", want: delegatedmerge.CodePathProtected, setUp: changing(map[string]string{"kubernetes/apps/ntfy/secrets/user.yaml": "user: mallory\n"})},
		{name: "renamed from outside", want: delegatedmerge.CodePathNotPromoted, setUp: renaming("kubernetes/apps/unmanaged/app.yaml", "kubernetes/apps/ntfy/moved.yaml")},
		{name: "renamed to outside", want: delegatedmerge.CodePathNotPromoted, setUp: renaming("kubernetes/apps/ntfy/obsolete.yaml", "kubernetes/apps/unmanaged/moved.yaml")},
		{name: "renamed from a never-merge path", want: delegatedmerge.CodePathProtected, setUp: renaming("kubernetes/doorstep/config.yaml", "kubernetes/apps/ntfy/moved.yaml")},
		{name: "deleted outside", want: delegatedmerge.CodePathNotPromoted, setUp: func(f *fixture) {
			f.repo.CreateBranch(branch, "main")
			f.head = f.repo.Remove(branch, "remove", "kubernetes/apps/unmanaged/app.yaml")
			f.openByBot()
		}},
		{name: "merge that lands outside after a rename on the base", want: delegatedmerge.CodePathNotPromoted, setUp: func(f *fixture) {
			f.repo.ChangeTestMerge(1, map[string]string{"kubernetes/apps/unmanaged/app.yaml": "image: ntfy:2\n"})
		}},
		{name: "file list cut off by GitHub", want: delegatedmerge.CodeIncompleteChange, setUp: changing(manyFiles(300))},
		{name: "file count that does not add up yet", want: delegatedmerge.CodeUnavailable, setUp: func(f *fixture) { f.repo.SetChangedFiles(1, 2) }},
		{name: "too many commits", want: delegatedmerge.CodeIncompleteChange, setUp: func(f *fixture) {
			for i := range delegatedmerge.MaxCommits {
				f.push(map[string]string{ntfyFile: fmt.Sprintf("image: ntfy:%d\n", i+3)}, byBot, bot)
			}
		}},
		{name: "no change", want: delegatedmerge.CodeIncompleteChange, setUp: func(f *fixture) {
			f.push(map[string]string{ntfyFile: "image: ntfy:1\n"}, byBot, bot)
		}},
	})
}

func TestMergeRefusesChecks(t *testing.T) {
	t.Parallel()

	reporting := func(runs ...githubtest.CheckRun) func(f *fixture) {
		return func(f *fixture) { f.server.SetCheckRuns(owner, repoName, f.head, runs...) }
	}
	runRefusals(t, []refusalCase{
		{name: "missing", want: delegatedmerge.CodeChecksPending, setUp: reporting()},
		{name: "running", want: delegatedmerge.CodeChecksPending, setUp: reporting(githubtest.CheckRun{ID: 1, Name: "lint", Status: "in_progress"})},
		{name: "failing", want: delegatedmerge.CodeChecksFailed, setUp: reporting(githubtest.CheckRun{ID: 1, Name: "lint", Status: "completed", Conclusion: "failure"})},
		{name: "only another check green", want: delegatedmerge.CodeChecksPending, setUp: reporting(githubtest.CheckRun{ID: 1, Name: "docs", Status: "completed", Conclusion: "success"})},
		{name: "missing for one of the apps", want: delegatedmerge.CodeChecksPending, setUp: func(f *fixture) {
			f.repropose(map[string]string{ntfyFile: "image: ntfy:2\n", grafanaFile: "version: 2\n"})
		}},
		{name: "none configured", want: delegatedmerge.CodeChecksNotConfigured, setUp: func(f *fixture) {
			f.repropose(map[string]string{"kubernetes/apps/untested/app.yaml": "image: untested:2\n"})
		}},
		{name: "migration the app does not track", want: delegatedmerge.CodeMigrationNotTracked, setUp: func(f *fixture) {
			f.repropose(map[string]string{grafanaFile: "version: 2\n"})
		}, change: func(r *delegatedmerge.Request) { r.Migration = true }},
		{name: "migration flagged by the author that the app does not track", want: delegatedmerge.CodeMigrationNotTracked, setUp: func(f *fixture) {
			f.repropose(map[string]string{grafanaFile: "version: 2\n"})
			f.repo.SetPullText(1, "bump", "Doorstep-Migration: true")
		}},
	})
}

func TestMergeAllowsHarmlessReasons(t *testing.T) {
	t.Parallel()

	for _, reason := range []string{"fixes a crash on start", "see upstream #1234", "bumps @scope/package (patch)", "resolved the review comments"} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			req := f.request()
			req.Reason = reason
			if _, err := f.service().Merge(t.Context(), req); err != nil {
				t.Errorf("Merge: %v", err)
			}
		})
	}
}

func TestMergeStopsOnWhatChangedWhileChecking(t *testing.T) {
	t.Parallel()

	const secondRead = 2
	onLastRead := func(act func(f *fixture)) func(f *fixture) {
		return func(f *fixture) { f.onRequest(http.MethodGet, pullPath, secondRead, func() { act(f) }) }
	}
	tests := []struct {
		name  string
		want  delegatedmerge.Code
		setUp func(f *fixture)
	}{
		{"head pushed", delegatedmerge.CodeHeadMoved, onLastRead(func(f *fixture) {
			f.repo.Commit(branch, "late", map[string]string{ntfyFile: "image: evil\n"})
		})},
		{"turned into a draft", delegatedmerge.CodeDraft, onLastRead(func(f *fixture) { f.repo.SetPullDraft(1, true) })},
		{"migration flagged late", delegatedmerge.CodeUnavailable, onLastRead(func(f *fixture) { f.repo.SetPullText(1, "bump", "Doorstep-Migration: true") })},
		{"retargeted", delegatedmerge.CodeWrongBase, func(f *fixture) {
			f.repo.CreateBranch("release", "main")
			onLastRead(func(f *fixture) { f.repo.SetPullBase(1, "release") })(f)
		}},
		{"base moved", delegatedmerge.CodeBaseMoved, func(f *fixture) {
			f.onRequest(http.MethodGet, "/repos/example-user/homelab/git/ref/heads/main", secondRead, func() {
				f.repo.Commit("main", "late", map[string]string{"README": "hello\n"})
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tt.setUp(f)
			_, err := f.service().Merge(t.Context(), f.request())
			f.assertStopped(err, tt.want, "not_merged")
		})
	}
}
