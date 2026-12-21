package github

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
)

func TestBranchUpdates(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	fake := f.srv.AddRepo("acme", "gitops", 9)
	first, second := strings.Repeat("1", 40), strings.Repeat("2", 40)
	bot, person := githubtest.Account{ID: 5, Login: "bot"}, githubtest.Account{ID: 6, Login: "person"}
	fake.RecordBranchCreation("renovate/a", first, bot)
	fake.RecordBranchCreation("renovate/b", second, bot)
	fake.RecordBranchUpdate("renovate/a", "force_push", first, second, person)
	client, err := f.app.RepoClient(t.Context(), "acme", "gitops", ReadRepository)
	if err != nil {
		t.Fatalf("RepoClient: %v", err)
	}

	got, err := client.BranchUpdates(t.Context(), "acme", "gitops", "renovate/a")
	if err != nil {
		t.Fatalf("BranchUpdates: %v", err)
	}
	want := []BranchUpdate{
		{Type: BranchForcePushed, Before: first, After: second, ActorID: person.ID},
		{Type: BranchCreated, Before: strings.Repeat("0", 40), After: first, ActorID: bot.ID},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("updates = %+v, want %+v", got, want)
	}
	if _, err := client.BranchUpdates(t.Context(), "acme", "gitops", "../main"); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("error for a bad branch = %v, want %v", err, ErrInvalidPath)
	}
}

func TestCommitRangeReportsWhoMadeEachCommit(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	fake := f.srv.AddRepo("acme", "gitops", 9)
	base := fake.Seed("main", "a.yaml", "a: 1\n")
	head := fake.Commit("side", "change", map[string]string{"a.yaml": "a: 2\n"})
	fake.IdentifyCommit(head, githubtest.CommitIdentity{Author: githubtest.Account{ID: 5}, Committer: githubtest.Account{ID: 6, Login: "web-flow"}, Verified: true})
	client, err := f.app.RepoClient(t.Context(), "acme", "gitops", ReadRepository)
	if err != nil {
		t.Fatalf("RepoClient: %v", err)
	}
	got, err := client.CommitRange(t.Context(), "acme", "gitops", base, head, 1)
	if err != nil {
		t.Fatalf("CommitRange: %v", err)
	}
	want := []CommitInfo{{SHA: head, Message: "change", AuthorID: 5, CommitterID: 6, CommitterLogin: "web-flow", Verified: true}}
	if !reflect.DeepEqual(got.Commits, want) {
		t.Errorf("commits = %+v, want %+v", got.Commits, want)
	}
}

func TestOutcomeUnknown(t *testing.T) {
	t.Parallel()

	for status, want := range map[int]bool{http.StatusBadGateway: true, http.StatusInternalServerError: true, http.StatusConflict: false, http.StatusMethodNotAllowed: false} {
		if got := OutcomeUnknown(&APIError{StatusCode: status}); got != want {
			t.Errorf("OutcomeUnknown(%d) = %t, want %t", status, got, want)
		}
	}
	if OutcomeUnknown(nil) || OutcomeUnknown(errors.New("not sent")) {
		t.Error("an error without a request has an unknown outcome")
	}
}
