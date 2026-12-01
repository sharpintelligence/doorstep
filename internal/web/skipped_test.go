package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

var skippedRowPattern = regexp.MustCompile(`(?s)<tr class="skipped">.*?</tr>`)

func deployedAt(id core.DeploymentID, ago time.Duration) core.Deployment {
	d := deployment(id, core.StateSucceeded)
	d.Digest = digestA
	d.CreatedAt = testNow.Add(-ago)
	return d
}

func skippedCommit(sha, reason, pushedBy string, ago time.Duration) core.TrackedCommit {
	at := testNow.Add(-ago)
	return core.TrackedCommit{
		Target: blog, Commit: core.Commit{Repository: "acme/blog", SHA: sha}, Branch: "main",
		PushedBy: pushedBy, SkippedAt: &at, SkipReason: reason,
	}
}

func skippedFakes() (*fakes, []core.Deployment) {
	f := newFakes()
	deployments := []core.Deployment{deployedAt(5, time.Hour), deployedAt(4, 3*time.Hour), deployedAt(2, 5*time.Hour)}
	f.history.pages[0] = store.DeploymentPage{Items: deployments[:2], Next: 4}
	f.history.pages[4] = store.DeploymentPage{Items: deployments[2:]}
	f.history.pages[5] = store.DeploymentPage{Items: deployments[1:2]}
	f.skipped.commits = []core.TrackedCommit{
		skippedCommit(strings.Repeat("c", 40), "only ignored paths changed since aaaaaaaaaaaa (1 files)", "octocat", 30*time.Minute),
		skippedCommit(strings.Repeat("d", 40), hostile, "", 2*time.Hour),
		skippedCommit(strings.Repeat("e", 40), "docs only", "hubot", 4*time.Hour),
	}
	return f, deployments
}

func assertOrder(t *testing.T, page string, markers ...string) {
	t.Helper()
	last := -1
	for _, m := range markers {
		i := strings.Index(page, m)
		if i < 0 {
			t.Fatalf("page lacks %q", m)
		}
		if i < last {
			t.Errorf("%q is out of order in the history", m)
		}
		last = i
	}
}

func TestAppHistoryInterleavesSkippedCommits(t *testing.T) {
	t.Parallel()

	f, deployments := skippedFakes()
	page := pageAs(t, f, "/apps/blog", deployer)
	assertOrder(t, page,
		"<h2>History</h2>",
		"commit/"+strings.Repeat("c", 40),
		`<a href="/deployments/5">#5</a>`,
		"commit/"+strings.Repeat("d", 40),
		`<a href="/deployments/4">#4</a>`,
		`<a href="/apps/blog?before=4">Older deployments</a>`,
	)
	if strings.Contains(page, strings.Repeat("e", 40)) {
		t.Error("the first page shows a skipped commit older than its deployments")
	}
	rows := skippedRowPattern.FindAllString(page, -1)
	if len(rows) != 2 {
		t.Fatalf("found %d skipped rows, want 2:\n%s", len(rows), page)
	}
	for _, want := range []string{
		`<span class="badge skipped">skipped</span>`,
		"only ignored paths changed since aaaaaaaaaaaa (1 files)",
		`octocat, <time datetime="2026-11-24T11:30:00Z">30 minutes ago</time>`,
		`href="https://github.example/acme/blog/commit/` + strings.Repeat("c", 40) + `"`,
	} {
		if !strings.Contains(rows[0], want) {
			t.Errorf("skipped row lacks %q:\n%s", want, rows[0])
		}
	}
	if strings.Contains(page, hostile) || !strings.Contains(rows[1], "&lt;script&gt;") {
		t.Errorf("skip reason not escaped:\n%s", rows[1])
	}
	for _, row := range rows {
		for _, reject := range []string{"<form", "Roll back", "/deployments/", "sha256:"} {
			if strings.Contains(row, reject) {
				t.Errorf("skipped row contains %q:\n%s", reject, row)
			}
		}
	}
	if !strings.Contains(rows[1], `<td><time datetime="2026-11-24T10:00:00Z">`) {
		t.Errorf("skipped row without a pusher does not show just the time:\n%s", rows[1])
	}

	want := store.SkippedCommitFilter{
		Branch: core.FollowedBranch{Target: blog, Repository: "acme/blog", Branch: "main"},
		Since:  deployments[1].CreatedAt,
		Limit:  store.MaxPageSize,
	}
	if len(f.skipped.filters) != 1 || f.skipped.filters[0] != want {
		t.Errorf("skipped filters = %+v, want %+v", f.skipped.filters, want)
	}
}

func TestAppHistoryOlderPageShowsSkippedCommitsBeforeTheCursor(t *testing.T) {
	t.Parallel()

	f, deployments := skippedFakes()
	page := pageAs(t, f, "/apps/blog?before=4", viewer)
	assertOrder(t, page,
		"commit/"+strings.Repeat("e", 40),
		`<a href="/deployments/2">#2</a>`,
	)
	for _, sha := range []string{"c", "d"} {
		if strings.Contains(page, strings.Repeat(sha, 40)) {
			t.Errorf("an older page shows skipped commit %s from a newer page", sha)
		}
	}
	want := store.SkippedCommitFilter{
		Branch: core.FollowedBranch{Target: blog, Repository: "acme/blog", Branch: "main"},
		Until:  deployments[1].CreatedAt,
		Limit:  store.MaxPageSize,
	}
	if len(f.skipped.filters) != 1 || f.skipped.filters[0] != want {
		t.Errorf("skipped filters = %+v, want %+v", f.skipped.filters, want)
	}
}

func TestAppHistoryWithOnlySkippedCommits(t *testing.T) {
	t.Parallel()

	f := newFakes()
	f.skipped.commits = []core.TrackedCommit{skippedCommit(strings.Repeat("c", 40), "docs only", "octocat", time.Hour)}
	page := pageAs(t, f, "/apps/blog", deployer)
	if rows := skippedRowPattern.FindAllString(page, -1); len(rows) != 1 {
		t.Errorf("found %d skipped rows, want 1", len(rows))
	}
	if strings.Contains(page, "No deployments") {
		t.Error("the history says it is empty while it lists a skipped commit")
	}
}

func TestAppHistorySkippedCommitsError(t *testing.T) {
	t.Parallel()

	f, _ := skippedFakes()
	f.skipped.err = errors.New("database down")
	rec := serve(t, newMux(t, f.options(io.Discard)), call{path: "/apps/blog", principal: &viewer})
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
}

func TestInterleave(t *testing.T) {
	t.Parallel()

	d := []core.Deployment{deployedAt(3, time.Hour), deployedAt(2, 2*time.Hour)}
	s := []core.TrackedCommit{
		skippedCommit(strings.Repeat("c", 40), "r", "", 0),
		skippedCommit(strings.Repeat("d", 40), "r", "", time.Hour),
		skippedCommit(strings.Repeat("e", 40), "r", "", 3*time.Hour),
	}
	var got []string
	for _, row := range interleave(d, s) {
		if row.Deployment != nil {
			got = append(got, fmt.Sprintf("d%d", row.Deployment.ID))
		} else {
			got = append(got, "s"+row.Skipped.Commit.SHA[:1])
		}
	}
	if want := "sc d3 sd d2 se"; strings.Join(got, " ") != want {
		t.Errorf("interleave = %s, want %s", strings.Join(got, " "), want)
	}
}

func TestAppHistoryRejectsTheLargestCursor(t *testing.T) {
	t.Parallel()

	f, _ := skippedFakes()
	rec := serve(t, newMux(t, f.options(io.Discard)), call{path: "/apps/blog?before=9223372036854775807", principal: &viewer})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestAppHistorySaysWhenSkippedCommitsAreCapped(t *testing.T) {
	t.Parallel()

	f := newFakes()
	for i := range store.MaxPageSize {
		f.skipped.commits = append(f.skipped.commits, skippedCommit(fmt.Sprintf("%040x", i+1), "docs only", "octocat", time.Duration(i+1)*time.Minute))
	}
	page := pageAs(t, f, "/apps/blog", viewer)
	if !strings.Contains(page, "Only the newest 200 skipped commits of this page are shown") {
		t.Error("a capped page does not say older skipped commits are hidden")
	}
}
