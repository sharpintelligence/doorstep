package web

import (
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

var (
	searchChange = core.NewChange("Add search (#41)", 41, "Add search "+hostile)
	bumpChange   = core.NewChange("Bump the feed library\n\nbody", 0, "")
)

const searchHTML = `<span class="change" title="Add search &lt;script&gt;alert(1)&lt;/script&gt;"><a href="https://github.example/acme/blog/pull/41" rel="noopener noreferrer">PR #41</a> · <bdi>Add search &lt;script&gt;alert(1)&lt;/script&gt;</bdi></span>`

const bumpHTML = `<span class="change" title="Bump the feed library"><bdi>Bump the feed library</bdi></span>`

func changeFakes() *fakes {
	f := appFakes()
	current := *f.history.current
	current.Change = searchChange
	f.history.current = &current
	page := f.history.pages[0]
	items := append([]core.Deployment(nil), page.Items...)
	for i := range items {
		switch items[i].ID {
		case current.ID:
			items[i] = current
		case 17:
			items[i].Change = bumpChange
		}
	}
	f.history.pages[0] = store.DeploymentPage{Items: items, Next: page.Next}
	f.queue.entries[1].Deployment.Change = bumpChange
	f.rollbacks.blocks[0].Commit = core.Commit{Repository: "acme/blog", SHA: shaApp}
	f.rollbacks.blocks[0].Change = searchChange
	rollback := deployment(30, core.StateQueued)
	rollback.Kind = core.KindRollback
	rollback.RollbackOfID = new(core.DeploymentID(20))
	rollback.Change = bumpChange
	f.history.histories[30] = store.DeploymentHistory{Deployment: rollback}
	f.history.histories[20] = store.DeploymentHistory{Deployment: current}
	f.history.currents = []core.Deployment{current}
	return f
}

func TestDeploymentTablesNameTheChange(t *testing.T) {
	t.Parallel()

	f := changeFakes()
	html := pageAs(t, f, "/apps/blog", deployer)
	if strings.Contains(html, hostile) {
		t.Fatal("app page renders a pull request title unescaped")
	}
	now := between(t, html, `<section class="app-now"`, `</section>`)
	if want := `<dt>Change</dt><dd>` + searchHTML + `</dd>`; !strings.Contains(now, want) {
		t.Errorf("running card lacks %q:\n%s", want, now)
	}
	queue := between(t, html, `<section aria-labelledby="queue-heading">`, `</section>`)
	if want := `<td>` + bumpHTML + `<div class="change-version"><a href="https://github.example/acme/blog/commit/` + shaApp + `"`; !strings.Contains(queue, want) {
		t.Errorf("queue lacks %q:\n%s", want, queue)
	}
	history := between(t, html, `<section aria-labelledby="history-heading">`, `</section>`)
	for _, want := range []string{
		`<td>` + searchHTML + `<div class="change-version">`,
		`<td>` + bumpHTML + `<div class="change-version">`,
		`<td><div class="change-version"><a href="https://github.example/acme/blog/commit/` + shaApp + `"`,
	} {
		if !strings.Contains(history, want) {
			t.Errorf("history lacks %q", want)
		}
	}
	rail := between(t, html, `<aside class="app-rail"`, `</aside>`)
	if want := `<option value="17">#17 · Bump the feed library · aaaaaaa (1 hour ago)</option>`; !strings.Contains(rail, want) {
		t.Errorf("rollback targets lack %q:\n%s", want, rail)
	}
	blocks := between(t, html, `<section aria-labelledby="blocks-heading">`, `</section>`)
	if want := `<div>` + searchHTML + `</div>`; !strings.Contains(blocks, want) {
		t.Errorf("blocked versions lack %q:\n%s", want, blocks)
	}
}

func TestDeploymentPageHeadNamesTheChange(t *testing.T) {
	t.Parallel()

	f := changeFakes()
	if html := pageAs(t, f, "/apps/blog/deployments/20", viewer); !strings.Contains(html, `<p class="change-line">`+searchHTML+`</p>`) {
		t.Errorf("deployment page head lacks the change:\n%s", between(t, html, `<div class="page-head">`, `</div>`))
	}
	if html := pageAs(t, f, "/apps/blog/deployments/30", viewer); !strings.Contains(html, `<p class="change-line">Back to `+bumpHTML+`</p>`) {
		t.Errorf("rollback page head lacks the target's change:\n%s", between(t, html, `<div class="page-head">`, `</div>`))
	}
	if html := pageAs(t, f, "/apps/blog/deployments/25", viewer); strings.Contains(html, `class="change-line"`) {
		t.Error("a deployment without a recorded change shows one")
	}
}

func TestLocksAndOverviewNameTheChange(t *testing.T) {
	t.Parallel()

	f := changeFakes()
	locks := pageAs(t, f, "/locks", viewer)
	if want := `<td>` + searchHTML + `<div class="change-version"><code title="` + string(digestB) + `">`; !strings.Contains(locks, want) {
		t.Errorf("locks page lacks %q", want)
	}
	overview := pageAs(t, f, "/", viewer)
	if want := `<td><span class="line">` + searchHTML + `</span><span class="line">`; !strings.Contains(overview, want) {
		t.Errorf("overview lacks %q", want)
	}
	for _, html := range []string{locks, overview} {
		if strings.Contains(html, hostile) {
			t.Error("page renders a pull request title unescaped")
		}
	}
}

func TestShortChange(t *testing.T) {
	t.Parallel()

	long := core.NewChange(strings.Repeat("word ", 30), 0, "")
	got := shortChange(long)
	if n := len([]rune(got)); n > shortChangeLength || !strings.HasSuffix(got, "…") {
		t.Errorf("shortChange = %q (%d runes)", got, n)
	}
	if got := shortChange(searchChange); got != "PR #41 · Add search "+hostile {
		t.Errorf("shortChange = %q", got)
	}
	if got := shortChange(core.Change{}); got != "" {
		t.Errorf("shortChange of nothing = %q", got)
	}
}
