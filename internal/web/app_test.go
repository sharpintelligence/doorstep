package web

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/rollback"
	"github.com/sharpintelligence/doorstep/internal/store"
)

var digestC = core.Digest("sha256:" + strings.Repeat("3", 64))

func appFakes() *fakes {
	f := newFakes()
	current := deployment(20, core.StateSucceeded)
	current.Digest = digestA
	f.history.current = &current
	verifying := deployment(25, core.StateVerifying)
	verifying.Digest = digestB
	queued := deployment(26, core.StateQueued)
	urgent := deployment(27, core.StateQueued)
	older := deployment(18, core.StateSucceeded)
	older.Digest = digestB
	oldest := deployment(17, core.StateSucceeded)
	oldest.Digest = digestC
	f.history.pages[0] = store.DeploymentPage{Items: []core.Deployment{
		verifying, skippedDeployment(24), skippedDeployment(23), skippedDeployment(22), current,
		skippedDeployment(19), older, skippedDeployment(16), skippedDeployment(15), oldest,
	}, Next: 17}
	f.history.pages[17] = store.DeploymentPage{Items: []core.Deployment{oldest}}
	started := testNow.Add(-10 * time.Minute)
	f.history.histories[25] = store.DeploymentHistory{Deployment: verifying, Gates: []core.GateResult{
		{DeploymentID: 25, Name: "checks", Phase: core.GatePhaseBefore, Status: core.GatePassed, StartedAt: started},
		{DeploymentID: 25, Name: "health", Phase: core.GatePhaseAfter, Status: core.GatePassed, StartedAt: started},
		{DeploymentID: 25, Name: "soak", Phase: core.GatePhaseAfter, Status: core.GatePending, Message: "soaking until 12:05", StartedAt: started},
	}}
	f.queue.entries = []core.QueueEntry{
		{Position: 1, Deployment: verifying, EnqueuedAt: started},
		{Position: 2, Deployment: urgent, Priority: core.PriorityUrgent, EnqueuedAt: started},
		{Position: 3, Deployment: queued, EnqueuedAt: started},
	}
	f.rollbacks.blocks = []core.Block{{ID: 1, Target: blog, Digest: digestB, Reason: "RSS feed returns 500", CreatedBy: "user:oidc:bob", RollbackID: new(core.DeploymentID(121)), RollbackNumber: 21, CreatedAt: started}}
	return f
}

func TestAppNowCardShowsTheRunningAndInFlightDeployments(t *testing.T) {
	t.Parallel()

	html := pageAs(t, appFakes(), "/apps/blog", viewer)
	now := between(t, html, `<section class="app-now"`, `</section>`)
	for _, want := range []string{
		`<h3 class="app-now-label">Running</h3>`,
		chipHTML(roleOK, iconCheck, "succeeded") + ` <a href="/apps/blog/deployments/20">#20</a>`,
		`<dt>Digest</dt><dd><code title="` + string(digestA) + `">` + shortDigest(digestA) + `</code></dd>`,
		chipHTML(roleRun, iconArc, "verifying") + ` <a href="/apps/blog/deployments/25">#25</a>`,
		`<ol class="app-phases" aria-label="Phases of #25">`,
		`<li class="app-phase app-phase-done"><span class="visually-hidden">syncing, done</span></li>`,
		`<li class="app-phase app-phase-current"><span class="visually-hidden">after gates, in progress</span></li>`,
		`<li class="app-phase app-phase-todo"><span class="visually-hidden">done, not reached</span></li>`,
		`<p class="app-phase-detail">Step 5 of 6: after gates: health passed · soak pending (soaking until 12:05)</p>`,
	} {
		if !strings.Contains(now, want) {
			t.Errorf("now card lacks %q:\n%s", want, now)
		}
	}
	if strings.Contains(now, "checks") {
		t.Error("now card lists a gate from a finished phase")
	}
	if !strings.Contains(liveRegion(html), now) {
		t.Error("now card is outside the refreshed region")
	}
}

func TestAppNowCardWithNothingDeployedOrInFlight(t *testing.T) {
	t.Parallel()

	html := pageAs(t, newFakes(), "/apps/blog", viewer)
	for _, want := range []string{"Nothing has been deployed yet.", "Nothing is in flight.", "Nothing is waiting.", "No versions are blocked."} {
		if !strings.Contains(html, want) {
			t.Errorf("app page lacks %q", want)
		}
	}
}

func TestNowSteps(t *testing.T) {
	t.Parallel()

	tests := []struct {
		state core.State
		want  string
	}{
		{core.StateQueued, "current todo todo todo todo todo"},
		{core.StateResolving, "done current todo todo todo todo"},
		{core.StateStaging, "done done current todo todo todo"},
		{core.StatePinning, "done done current todo todo todo"},
		{core.StateSyncing, "done done done current todo todo"},
		{core.StateVerifying, "done done done done current todo"},
	}
	for _, tt := range tests {
		var classes []string
		for _, s := range nowSteps(tt.state) {
			classes = append(classes, s.Class)
		}
		if got := strings.Join(classes, " "); got != tt.want {
			t.Errorf("nowSteps(%s) = %q, want %q", tt.state, got, tt.want)
		}
	}
}

func TestAppQueueListsWaitingDeploymentsInOrder(t *testing.T) {
	t.Parallel()

	html := pageAs(t, appFakes(), "/apps/blog", viewer)
	queue := between(t, html, `<section aria-labelledby="queue-heading">`, `</section>`)
	for _, want := range []string{
		`<h2 id="queue-heading">Queue <span class="app-count">2 waiting</span></h2>`,
		`<td>1</td>` + "\n" + `<th scope="row" class="app-row-head">` + chipHTML(roleWait, iconClock, "queued") + ` <a href="/apps/blog/deployments/27">#27</a> deploy<div class="app-note">` + chipHTML(roleWait, iconAlert, "urgent") + `</div></th>`,
		`<td>2</td>` + "\n" + `<th scope="row" class="app-row-head">` + chipHTML(roleWait, iconClock, "queued") + ` <a href="/apps/blog/deployments/26">#26</a> deploy</th>`,
	} {
		if !strings.Contains(queue, want) {
			t.Errorf("queue lacks %q:\n%s", want, queue)
		}
	}
	if strings.Contains(queue, "/apps/blog/deployments/25") {
		t.Error("queue repeats the deployment in flight")
	}
}

func TestAppBlockedVersionsAreCards(t *testing.T) {
	t.Parallel()

	html := pageAs(t, appFakes(), "/apps/blog", deployer)
	blocks := between(t, html, `<section aria-labelledby="blocks-heading">`, `</section>`)
	for _, want := range []string{
		`Blocked versions <span class="app-count">1</span>`,
		chipHTML(roleLock, iconBan, "blocked"),
		`RSS feed returns 500 · user:oidc:bob`,
		`· by rollback <a href="/apps/blog/deployments/21">#21</a>`,
		`action="/apps/blog/unblock"`,
	} {
		if !strings.Contains(blocks, want) {
			t.Errorf("blocked versions lack %q:\n%s", want, blocks)
		}
	}
}

func TestAppHistoryFoldsConsecutiveSkippedRuns(t *testing.T) {
	t.Parallel()

	html := pageAs(t, appFakes(), "/apps/blog", deployer)
	history := between(t, html, `<section aria-labelledby="history-heading">`, `</section>`)
	for _, want := range []string{
		chipHTML(roleSkip, iconSkip, "3 skipped"),
		`<a href="/apps/blog/deployments/24">#24</a> to <a href="/apps/blog/deployments/22">#22</a>`,
		chipHTML(roleSkip, iconSkip, "2 skipped"),
		`<a href="/apps/blog/deployments/16">#16</a> and <a href="/apps/blog/deployments/15">#15</a>`,
		`<a href="/apps/blog/deployments/19">#19</a> deploy`,
		`<span class="muted">Showing #25 to #17</span> <a href="/apps/blog?before=17">Older deployments</a>`,
	} {
		if !strings.Contains(history, want) {
			t.Errorf("history lacks %q:\n%s", want, history)
		}
	}
	if n := strings.Count(history, "<tr"); n != 8 {
		t.Errorf("history has %d rows, want the header and 7 deployments or folds", n)
	}
	if strings.Contains(history, "1 skipped") {
		t.Error("a single skipped run is folded")
	}
	if strings.Contains(history, "<details") {
		t.Error("the refreshed region has a read-only disclosure, which would pause polling while open")
	}
}

func TestAppRollbackTargets(t *testing.T) {
	t.Parallel()

	html := pageAs(t, appFakes(), "/apps/blog", deployer)
	history := between(t, html, `<section aria-labelledby="history-heading">`, `</section>`)
	if want := `<td class="app-row-action"><a href="/apps/blog?rollback_to=17#rollback">Roll back to this</a></td>`; !strings.Contains(history, want) {
		t.Errorf("history lacks %q", want)
	}
	if n := strings.Count(history, "Roll back to this"); n != 1 {
		t.Errorf("history offers %d rollbacks, want only #17: #20 runs now and #18 is blocked", n)
	}
	rail := between(t, html, `<aside class="app-rail"`, `</aside>`)
	for _, want := range []string{
		`<details id="rollback" class="app-action">`,
		`<option value="">Last good version: the newest successful, unblocked one</option>`,
		`<option value="17">#17 · aaaaaaa (1 hour ago)</option>`,
		`<button type="submit" class="danger">Roll back blog</button>`,
	} {
		if !strings.Contains(rail, want) {
			t.Errorf("rail lacks %q:\n%s", want, rail)
		}
	}
	if strings.Contains(rail, `value="18"`) || strings.Contains(rail, `value="20"`) {
		t.Error("rail offers a blocked or running version")
	}
}

func TestAppRollbackLinkPreselectsTheTarget(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		path     string
		selected bool
	}{
		{"/apps/blog?rollback_to=17", true},
		{"/apps/blog?before=17&rollback_to=17", true},
		{"/apps/blog?rollback_to=18", false},
		{"/apps/blog?rollback_to=x", false},
	} {
		html := pageAs(t, appFakes(), tt.path, deployer)
		rail := between(t, html, `<aside class="app-rail"`, `</aside>`)
		hasSelected := strings.Contains(rail, `<option value="17" selected>`) &&
			strings.Contains(rail, `<details id="rollback" class="app-action" open>`) &&
			strings.Contains(rail, `Roll back blog to #17</button>`)
		if hasSelected != tt.selected {
			t.Errorf("%s: preselected = %t, want %t:\n%s", tt.path, hasSelected, tt.selected, rail)
		}
	}
	html := pageAs(t, appFakes(), "/apps/blog?before=17", deployer)
	if want := `<a href="/apps/blog?before=17&amp;rollback_to=17#rollback">Roll back to this</a>`; !strings.Contains(html, want) {
		t.Errorf("older page lacks %q", want)
	}
}

func TestAppRollbackErrorKeepsTheTarget(t *testing.T) {
	t.Parallel()

	f := appFakes()
	f.rollbacks.rollbackErr = func(rollback.Request) error { return core.ErrNoRollbackTarget }
	rec := serve(t, newMux(t, f.options(io.Discard)), call{
		method: http.MethodPost, path: "/apps/blog/rollback", principal: &deployer,
		form: url.Values{"to_deployment_number": {"17"}, "reason": {"spike"}},
	})
	html := rec.Body.String()
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d", rec.Code)
	}
	for _, want := range []string{`<option value="17" selected>`, `<details id="rollback" class="app-action" open>`, `id="rollback_reason" name="reason" maxlength="500" value="spike"`} {
		if !strings.Contains(html, want) {
			t.Errorf("re-rendered page lacks %q", want)
		}
	}

	rec = serve(t, newMux(t, f.options(io.Discard)), call{
		method: http.MethodPost, path: "/apps/blog/rollback", principal: &deployer,
		form: url.Values{"to_deployment_number": {"5"}},
	})
	if want := `<option value="5" selected>#5, as chosen</option>`; !strings.Contains(rec.Body.String(), want) {
		t.Errorf("a target from an older history page is lost after an error; want %q", want)
	}
}

func TestAppRunningAndRollbackTargetsFollowTheReplacedDeployment(t *testing.T) {
	t.Parallel()

	f := appFakes()
	inFlight := f.history.pages[0].Items[0]
	f.history.current = &inFlight
	html := pageAs(t, f, "/apps/blog", deployer)
	now := between(t, html, `<section class="app-now"`, `</section>`)
	if !strings.Contains(now, `<a href="/apps/blog/deployments/20">#20</a></p>`) || !strings.Contains(html, ">Running #20. #25 is verifying. 2 waiting.<") {
		t.Errorf("running side does not show the last succeeded deployment while #25 is in flight:\n%s", now)
	}
	rail := between(t, html, `<aside class="app-rail"`, `</aside>`)
	if !strings.Contains(rail, `<option value="20">`) || strings.Contains(rail, `value="18"`) {
		t.Errorf("rollback targets ignore the in-flight digest the server replaces:\n%s", rail)
	}
}

func TestAppWithOnlyAQueuedDeployOffersNoRollbackTarget(t *testing.T) {
	t.Parallel()

	f := newFakes()
	f.queue.entries = []core.QueueEntry{{Position: 1, Deployment: deployment(1, core.StateQueued), EnqueuedAt: testNow}}
	f.history.pages[0] = store.DeploymentPage{Items: []core.Deployment{deployment(1, core.StateQueued)}}
	f.rollbacks.rollbackErr = func(rollback.Request) error { return core.ErrNoRollbackTarget }
	html := pageAs(t, f, "/apps/blog", deployer)
	for _, want := range []string{">Nothing deployed yet. 1 waiting.<", "Nothing has been deployed yet.", `<select id="rollback_to" name="to_deployment_number" aria-describedby="rollback_hint">` + "\n" + `<option value="">Last good version: the newest successful, unblocked one</option>` + "\n" + `</select>`} {
		if !strings.Contains(html, want) {
			t.Errorf("app page lacks %q", want)
		}
	}
	rec := serve(t, newMux(t, f.options(io.Discard)), call{method: http.MethodPost, path: "/apps/blog/rollback", principal: &deployer, form: url.Values{}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "there is no earlier successful, unblocked version") {
		t.Errorf("rollback with nothing deployed = %d", rec.Code)
	}
}

func TestAppRailIsOnlyForOperators(t *testing.T) {
	t.Parallel()

	html := pageAs(t, appFakes(), "/apps/blog", viewer)
	for _, reject := range []string{`<aside`, "Roll back to this", `<span class="visually-hidden">Actions</span>`, "Unblock"} {
		if strings.Contains(html, reject) {
			t.Errorf("viewer sees %q", reject)
		}
	}
	operator := pageAs(t, appFakes(), "/apps/blog", deployer)
	if live := liveRegion(operator); strings.Contains(live, `<aside`) || !strings.Contains(operator, `<aside class="app-rail" aria-label="Operate blog">`) {
		t.Error("the operate rail is missing or inside the refreshed region")
	}
}

func between(t *testing.T, html, start, end string) string {
	t.Helper()
	i := strings.Index(html, start)
	if i < 0 {
		t.Fatalf("page lacks %q:\n%s", start, html)
	}
	j := strings.Index(html[i:], end)
	if j < 0 {
		t.Fatalf("page lacks %q after %q", end, start)
	}
	return html[i : i+j+len(end)]
}

func TestAppRetiredBlocksAreFolded(t *testing.T) {
	t.Parallel()

	f := appFakes()
	retiredAt := testNow.Add(-time.Hour)
	f.rollbacks.blocks = append(f.rollbacks.blocks, core.Block{
		ID: 9, Target: blog, Digest: digestB, Reason: "old outage", CreatedBy: "u", CreatedAt: testNow, RetiredAt: &retiredAt, RetiredByNumber: 24,
	})
	html := pageAs(t, f, "/apps/blog", deployer)
	blocks := between(t, html, `<section aria-labelledby="blocks-heading">`, `</section>`)
	holding, retired, ok := strings.Cut(blocks, `<details class="retired-blocks">`)
	if !ok {
		t.Fatalf("no retired group:\n%s", blocks)
	}
	if !strings.Contains(holding, `Blocked versions <span class="app-count">1</span>`) || !strings.Contains(holding, "RSS feed returns 500") {
		t.Errorf("holding blocks:\n%s", holding)
	}
	for _, want := range []string{
		`<summary>Retired blocks <span class="app-count">1</span></summary>`,
		"old outage",
		`· retired by <a href="/apps/blog/deployments/24">#24</a>`,
	} {
		if !strings.Contains(retired, want) {
			t.Errorf("retired blocks lack %q:\n%s", want, retired)
		}
	}
	if strings.Contains(holding, "old outage") {
		t.Error("the retired block is listed as holding")
	}
}
