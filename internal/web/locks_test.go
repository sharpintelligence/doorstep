package web

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/auth"
	"github.com/sharpintelligence/doorstep/internal/core"
)

func blocksAcrossApps() *fakes {
	f := richFakes()
	rollback := core.DeploymentID(12)
	f.rollbacks.otherBlocks = []core.Block{
		{ID: 5, Target: core.AppTarget("retired"), Commit: core.Commit{SHA: shaApp}, Reason: "gone " + hostile, CreatedBy: "user:oidc:bob", CreatedAt: testNow.Add(-time.Hour)},
		{ID: 4, Target: blog, Digest: digestA, Commit: core.Commit{SHA: shaPin}, Reason: "health failed", CreatedBy: "doorstep", RollbackID: &rollback, RollbackNumber: 12, CreatedAt: testNow.Add(-2 * time.Hour)},
	}
	rollbackEntry := deployment(13, core.StateQueued)
	rollbackEntry.Kind = core.KindRollback
	f.queue.entries = append(f.queue.entries,
		core.QueueEntry{Position: 3, Deployment: rollbackEntry, AvailableAt: testNow.Add(-time.Minute)},
		core.QueueEntry{Position: 4, Deployment: deployment(14, core.StateQueued), AvailableAt: testNow.Add(time.Minute)},
	)
	return f
}

func TestLocksPageShowsWhatStopsDeploys(t *testing.T) {
	t.Parallel()

	f := blocksAcrossApps()
	html := pageAs(t, f, "/locks", deployer)
	for _, want := range []string{
		`<h1>Locks and blocks</h1>`,
		`<p id="status" class="status" aria-live="polite">A global freeze and 1 app lock are stopping deploys. 3 versions are blocked.</p>`,
		`<section id="global" class="freeze-card frozen" aria-labelledby="global-heading">`,
		`<div class="section-head"><h2 id="global-heading">Global freeze</h2>` + chipHTML(roleLock, iconLock, "frozen") + `</div>`,
		`<dt>Owner</dt><dd>user:oidc:bob</dd>`,
		`<dt>Expires</dt><dd>never; release it by hand</dd>`,
		`<dt>Holding</dt><dd>2 queued deploys: <a href="/apps/blog/deployments/10">blog #10</a>, <a href="/apps/other/deployments/3">other #3</a></dd>`,
		`<button type="submit" class="danger">Release the global freeze</button>`,
		`<h2 id="app-locks-heading">App locks <span class="count">1</span></h2>`,
		`<h2 id="blocks-heading">Blocked versions <span class="count">3, across all apps</span></h2>`,
		`<th scope="row">retired/default<br><span class="muted">app not in the current config, so it cannot be unblocked here</span></th>`,
		`gone &lt;script&gt;`,
		`<code title="` + string(digestA) + `">` + shortDigest(digestA) + `</code> <span class="muted">commit</span> <code title="` + shaPin + `">` + shortSHA(shaPin) + `</code>`,
		`health failed <span class="muted">(rollback <a href="/apps/blog/deployments/12">#12</a>)</span>`,
		`<input type="hidden" name="ref" value="` + string(digestA) + `">`,
		`<li><time datetime="2026-11-24T11:50:00Z">10 minutes ago <span class="abs">2026-11-24 11:50 UTC</span></time><strong>locked</strong><span>blog · user:oidc:carol · db work</span></li>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("locks page does not contain %s", want)
		}
	}
	for _, reject := range []string{hostile, `action="/apps/retired/unblock"`, `action="/locks/global"`, "<progress"} {
		if strings.Contains(html, reject) {
			t.Errorf("locks page contains %s", reject)
		}
	}
	if got := strings.Count(html, `action="/apps/blog/unblock"`); got != 2 {
		t.Errorf("%d unblock forms for blog, want 2", got)
	}
	if f.rollbacks.blockLists != 1 {
		t.Errorf("blocks read %d times, want once", f.rollbacks.blockLists)
	}
}

func TestLocksPageWithoutAFreeze(t *testing.T) {
	t.Parallel()

	f := unlockedFakes()
	f.rollbacks.blocks = nil
	for _, tt := range []struct {
		name      string
		principal auth.Principal
		want      []string
		reject    []string
	}{
		{
			name:      "deployer",
			principal: deployer,
			want: []string{
				`<section id="global" class="freeze-card" aria-labelledby="global-heading">`,
				"No global freeze.",
				`action="/locks/global"`,
				`<summary>Freeze all apps</summary>`,
				`<span class="count">0</span>`,
				"No app is locked.",
				"No versions are blocked.",
			},
			reject: []string{"Holding", `action="/locks/global/release"`},
		},
		{
			name:      "viewer",
			principal: viewer,
			want:      []string{"No global freeze."},
			reject:    []string{"<form", "<details"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			html := pageAs(t, f, "/locks", tt.principal)
			if line := statusLine.FindString(html); !strings.Contains(line, ">Nothing is stopping deploys.<") {
				t.Errorf("status sentence = %q", line)
			}
			_, live, _ := strings.Cut(html, `<div id="live"`)
			for _, want := range tt.want {
				if !strings.Contains(live, want) {
					t.Errorf("locks page does not contain %s", want)
				}
			}
			for _, reject := range tt.reject {
				if strings.Contains(live, reject) {
					t.Errorf("locks page contains %s", reject)
				}
			}
		})
	}
}

func TestFreezeProgress(t *testing.T) {
	t.Parallel()

	expires := testNow.Add(3 * time.Hour)
	past := testNow.Add(-time.Hour)
	tests := []struct {
		name string
		lock *core.Lock
		want *freezeProgress
	}{
		{name: "no freeze"},
		{name: "never expires", lock: &core.Lock{CreatedAt: testNow.Add(-time.Hour)}},
		{name: "running", lock: &core.Lock{CreatedAt: testNow.Add(-time.Hour), ExpiresAt: &expires}, want: &freezeProgress{Elapsed: 3600, Span: 4 * 3600}},
		{name: "overdue", lock: &core.Lock{CreatedAt: testNow.Add(-2 * time.Hour), ExpiresAt: &past}, want: &freezeProgress{Elapsed: 3600, Span: 3600}},
		{name: "clock skew", lock: &core.Lock{CreatedAt: testNow.Add(time.Minute), ExpiresAt: &expires}, want: &freezeProgress{Elapsed: 0, Span: 3*3600 - 60}},
		{name: "expiry before creation", lock: &core.Lock{CreatedAt: testNow, ExpiresAt: &past}},
	}
	for _, tt := range tests {
		got := newFreezeProgress(tt.lock, testNow)
		if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
			t.Errorf("%s: progress = %+v, want %+v", tt.name, got, tt.want)
		}
	}

	f := richFakes()
	f.locks.locks[0].ExpiresAt = &expires
	html := pageAs(t, f, "/locks", viewer)
	want := `<progress class="freeze-progress" max="11400" value="600" aria-label="Share of the freeze that has passed"></progress>`
	if !strings.Contains(html, want) {
		t.Errorf("locks page does not show %s", want)
	}
}

func TestLocksPageCapsLongLists(t *testing.T) {
	t.Parallel()

	f := richFakes()
	f.queue.entries = nil
	for i := range heldMax + 2 {
		f.queue.entries = append(f.queue.entries, core.QueueEntry{Position: i + 1, Deployment: deployment(core.DeploymentID(100+i), core.StateQueued)})
	}
	f.rollbacks.blocks = nil
	for i := range blocksMax + 3 {
		f.rollbacks.blocks = append(f.rollbacks.blocks, core.Block{ID: core.BlockID(i + 1), Target: blog, Digest: digestA, Reason: "r", CreatedBy: "u", CreatedAt: testNow})
	}
	html := pageAs(t, f, "/locks", viewer)
	for _, want := range []string{
		`<dt>Holding</dt><dd>7 queued deploys: `,
		`<a href="/apps/blog/deployments/104">blog #104</a> and 2 more</dd>`,
		`<span class="count">203, across all apps</span>`,
		`<p class="muted">Showing the newest 200 of 203 blocked versions.</p>`,
		"203 versions are blocked.",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("locks page does not contain %s", want)
		}
	}
	if strings.Contains(html, "blog #105") {
		t.Error("locks page lists more held deploys than the cap")
	}
}

func TestLocksPageReadFailures(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		fail func(*fakes)
	}{
		{name: "blocks", fail: func(f *fakes) { f.rollbacks.listErr = errors.New("db down") }},
		{name: "locks", fail: func(f *fakes) { f.locks.listErr = errors.New("db down") }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := richFakes()
			tt.fail(f)
			var logs strings.Builder
			rec := serve(t, newMux(t, f.options(&logs)), call{path: "/locks", principal: &viewer})
			if rec.Code != http.StatusInternalServerError || !strings.Contains(logs.String(), "db down") {
				t.Errorf("GET /locks = %d, logs %q", rec.Code, logs.String())
			}
		})
	}
}

func TestAuditEntriesShowActorAndRole(t *testing.T) {
	t.Parallel()

	html := pageAs(t, richFakes(), "/audit?app=blog", viewer)
	for _, want := range []string{
		`<form method="get" action="/audit" class="filters filter-bar">`,
		`<a class="clear" href="/audit">Clear filters</a>`,
		`<th scope="row"><code>deploy.request</code></th>`,
		`<td class="actor">alice <span class="muted">user:oidc:alice</span> ` + chipHTML(roleNeutral, iconUser, "deployer") + `</td>`,
		`<details class="detail"><summary>Detail</summary>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("audit page does not contain %s", want)
		}
	}
	if html := pageAs(t, richFakes(), "/audit", viewer); strings.Contains(html, "Clear filters") {
		t.Error("unfiltered audit page offers to clear filters")
	}
}

func TestTokensPageKeepsTheCreateFormInARail(t *testing.T) {
	t.Parallel()

	html := pageAs(t, richFakes(), "/tokens", admin)
	list, rail := strings.Index(html, `<section class="tokens-list"`), strings.Index(html, `<aside class="tokens-rail" aria-labelledby="create-token-heading">`)
	if list < 0 || rail < list || strings.Index(html, `action="/tokens"`) < rail {
		t.Errorf("token list at %d, create rail at %d; want the list then the rail holding the form", list, rail)
	}
	for _, want := range []string{
		`<h2 id="tokens-heading">Tokens <span class="count">1</span></h2>`,
		`<th scope="row"><code>ci</code></th>`,
		`<td>` + chipHTML(roleNeutral, iconUser, "reporter") + `</td>`,
		`<td><span class="muted">never</span></td>`,
		`aria-describedby="token_name_hint"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("tokens page does not contain %s", want)
		}
	}
}

func TestLocksPageAddForm(t *testing.T) {
	t.Parallel()

	f := unlockedFakes()
	html := pageAs(t, f, "/locks", deployer)
	for _, want := range []string{
		`<summary id="add-heading">Lock an app or block a version</summary>`,
		`<form method="post" action="/locks/app">`,
		`<form method="post" action="/blocks">`,
		`<select id="lock_app" name="app" required aria-describedby="add_lock_hint">`,
		`<select id="block_app" name="app" required aria-describedby="add_block_hint">`,
		`<option value="blog">blog</option>`,
		`<label for="block_ref">`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("locks page does not contain %s", want)
		}
	}
	if strings.Contains(html, `class="add-restriction" open`) {
		t.Errorf("the add form is open without an error")
	}
	if strings.Contains(pageAs(t, f, "/locks", viewer), `action="/locks/app"`) {
		t.Errorf("viewer sees the add form")
	}
}

func TestLocksPageReturnsToItself(t *testing.T) {
	t.Parallel()

	html := pageAs(t, blocksAcrossApps(), "/locks", deployer)
	if got := strings.Count(html, `<input type="hidden" name="return" value="/locks">`); got != 3 {
		t.Errorf("%d return fields, want 3 (one unlock and two unblock forms)", got)
	}
}

func TestLocksPageKeepsTheAddFormOnError(t *testing.T) {
	t.Parallel()

	f := unlockedFakes()
	rec := serve(t, newMux(t, f.options(io.Discard)), call{
		method: http.MethodPost, path: "/blocks", principal: &deployer,
		form: url.Values{"app": {"blog"}, "ref": {"latest"}, "reason": {"why"}},
	})
	html := rec.Body.String()
	for _, want := range []string{
		`<details class="add-restriction" open>`,
		`<option value="blog" selected>blog</option>`,
		`value="latest"`,
		`value="why"`,
		`role="alert"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("error page does not contain %s", want)
		}
	}
}

func TestLocksPageListsRetiredBlocksApart(t *testing.T) {
	t.Parallel()

	f := richFakes()
	retiredAt := testNow.Add(-time.Hour)
	f.rollbacks.blocks = []core.Block{
		{ID: 1, Target: blog, Digest: digestA, Reason: "broke checkout", CreatedBy: "u", CreatedAt: testNow, RetiredAt: &retiredAt, RetiredByNumber: 30},
		{ID: 2, Target: blog, Digest: digestB, Reason: "broke feeds", CreatedBy: "u", CreatedAt: testNow},
	}
	f.rollbacks.otherBlocks = nil
	html := pageAs(t, f, "/locks", deployer)
	blocks := between(t, html, `<section aria-labelledby="blocks-heading">`, `</section>`)
	holding, retired, ok := strings.Cut(blocks, `<details class="retired-blocks">`)
	if !ok {
		t.Fatalf("no retired group:\n%s", blocks)
	}
	for _, want := range []string{`<span class="count">1, across all apps</span>`, "broke feeds"} {
		if !strings.Contains(holding, want) {
			t.Errorf("holding blocks lack %q:\n%s", want, holding)
		}
	}
	for _, want := range []string{
		`<summary>Retired blocks <span class="count">1</span></summary>`,
		"broke checkout",
		`(retired by <a href="/apps/blog/deployments/30">#30</a>)`,
		`action="/apps/blog/unblock"`,
	} {
		if !strings.Contains(retired, want) {
			t.Errorf("retired blocks lack %q:\n%s", want, retired)
		}
	}
	if strings.Contains(holding, "broke checkout") || strings.Contains(retired, "broke feeds") {
		t.Error("a block is listed in the wrong group")
	}
	if !strings.Contains(html, "1 version is blocked.") {
		t.Error("status sentence counts the retired block")
	}

	f.rollbacks.blocks = f.rollbacks.blocks[:1]
	html = pageAs(t, f, "/locks", viewer)
	blocks = between(t, html, `<section aria-labelledby="blocks-heading">`, `</section>`)
	for _, want := range []string{`<span class="count">0</span>`, "No blocks are holding anything back.", `<details class="retired-blocks">`} {
		if !strings.Contains(blocks, want) {
			t.Errorf("only retired blocks: section lacks %q:\n%s", want, blocks)
		}
	}
	if strings.Contains(blocks, "unblock") {
		t.Error("a viewer sees an unblock control")
	}
}
