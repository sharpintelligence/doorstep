package web

import (
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

func fleetDeployment(app string, id core.DeploymentID, state core.State, age time.Duration) core.Deployment {
	d := deployment(id, state)
	d.Target = core.AppTarget(app)
	d.Commit.Repository = "acme/" + app
	d.CreatedAt = testNow.Add(-age)
	if state != core.StateQueued {
		started := d.CreatedAt.Add(time.Minute)
		d.StartedAt = &started
	}
	if state.Terminal() {
		finished := d.CreatedAt.Add(5 * time.Minute)
		d.FinishedAt = &finished
		d.Digest = digestA
	}
	return d
}

func fleetFakes() (*fakes, []App) {
	f := newFakes()
	var apps []App
	for _, name := range []string{"miniflux", "wiki", "immich", "docs", "blog", "home-assistant", "paperless"} {
		apps = append(apps, App{Name: name, Target: core.AppTarget(name), Repository: "acme/" + name, Branch: "main"})
	}
	failed := fleetDeployment("paperless", 415, core.StateFailed, 20*time.Minute)
	failed.FailureReason = "after gate health: Degraded for 1m (CrashLoopBackOff) " + hostile
	verifying := fleetDeployment("blog", 418, core.StateVerifying, 6*time.Minute)
	retrying := fleetDeployment("home-assistant", 417, core.StateQueued, 40*time.Minute)
	heldByLock := fleetDeployment("immich", 414, core.StateQueued, 2*time.Hour)
	skipped := fleetDeployment("docs", 412, core.StateSkipped, 3*time.Hour)
	skipped.SkipReason = "only docs/ changed"
	f.history.currents = []core.Deployment{
		fleetDeployment("paperless", 409, core.StateSucceeded, 48*time.Hour),
		fleetDeployment("blog", 411, core.StateSucceeded, 3*time.Hour),
		fleetDeployment("home-assistant", 398, core.StateSucceeded, 120*time.Hour),
		fleetDeployment("immich", 371, core.StateSucceeded, 216*time.Hour),
		fleetDeployment("wiki", 406, core.StateSucceeded, 26*time.Hour),
		fleetDeployment("docs", 405, core.StateSucceeded, 30*time.Hour),
		fleetDeployment("miniflux", 410, core.StateSucceeded, 3*time.Hour),
	}
	f.history.latest = []core.Deployment{
		failed, verifying, retrying, heldByLock, skipped,
		fleetDeployment("wiki", 406, core.StateSucceeded, 26*time.Hour),
		fleetDeployment("miniflux", 410, core.StateSucceeded, 3*time.Hour),
	}
	f.history.failed = map[core.Target]int{core.AppTarget("paperless"): 1, core.AppTarget("wiki"): 1, core.AppTarget("removed"): 1}
	soakStarted := testNow.Add(-4 * time.Minute)
	f.history.histories[418] = store.DeploymentHistory{Deployment: verifying, Gates: []core.GateResult{
		{DeploymentID: 418, Name: "ci", Phase: core.GatePhaseBefore, Status: core.GatePassed, StartedAt: soakStarted},
		{DeploymentID: 418, Name: "soak", Phase: core.GatePhaseAfter, Status: core.GatePending, Message: "healthy for 6m40s of 10m " + hostile, StartedAt: soakStarted},
	}}
	nextAttempt := testNow.Add(3 * time.Minute)
	lease := testNow.Add(time.Minute)
	f.queue.entries = []core.QueueEntry{
		{Position: 1, Deployment: verifying, EnqueuedAt: verifying.CreatedAt, AvailableAt: verifying.CreatedAt, LeaseExpiresAt: &lease},
		{Position: 2, Deployment: fleetDeployment("blog", 419, core.StateQueued, time.Minute), EnqueuedAt: testNow, AvailableAt: testNow},
		{Position: 1, Deployment: retrying, EnqueuedAt: retrying.CreatedAt, AvailableAt: nextAttempt, Attempts: 1},
		{Position: 1, Deployment: heldByLock, EnqueuedAt: heldByLock.CreatedAt, AvailableAt: heldByLock.CreatedAt},
	}
	expires := testNow.Add(22 * time.Hour)
	f.locks.locks = []core.Lock{
		{Target: core.AppTarget("immich"), Kind: core.LockFreeze, Owner: "user:oidc:carol", Reason: "read the migration notes first", CreatedAt: testNow.Add(-2 * time.Hour), ExpiresAt: &expires},
		{Target: core.AppTarget("wiki"), Kind: core.LockFreeze, Owner: "user:oidc:bob", Reason: "reindexing", CreatedAt: testNow.Add(-time.Hour)},
	}
	return f, apps
}

func fleetPage(t *testing.T) (string, *fakes) {
	t.Helper()
	f, apps := fleetFakes()
	opts := f.options(io.Discard)
	opts.Apps = apps
	rec := serve(t, newMux(t, opts), call{path: "/", principal: &viewer})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d:\n%s", rec.Code, rec.Body.String())
	}
	return rec.Body.String(), f
}

var rowAppPattern = regexp.MustCompile(`<a class="app-name" href="/apps/([^"]+)">`)

func TestOverviewSortsRowsByUrgency(t *testing.T) {
	t.Parallel()

	html, _ := fleetPage(t)
	var got []string
	for _, m := range rowAppPattern.FindAllStringSubmatch(html, -1) {
		got = append(got, m[1])
	}
	want := []string{"paperless", "blog", "home-assistant", "immich", "wiki", "docs", "miniflux"}
	if !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
}

func TestOverviewTiles(t *testing.T) {
	t.Parallel()

	html, f := fleetPage(t)
	live := liveRegion(html)
	for _, want := range []string{
		`href="/?status=in-flight"><span class="tile-label">In flight</span><span class="tile-count tile-run">1</span>`,
		`href="/?status=queued"><span class="tile-label">Queued</span><span class="tile-count">3</span>`,
		`href="/?status=failed"><span class="tile-label">Failed, last 24 h</span><span class="tile-count tile-fail">2</span>`,
		`href="/?status=locked"><span class="tile-label">Locked apps</span><span class="tile-count tile-lock">2</span>`,
	} {
		if !strings.Contains(live, want) {
			t.Errorf("live region does not contain %s", want)
		}
	}
	if len(f.history.since) != 1 || !f.history.since[0].Equal(testNow.Add(-24*time.Hour)) {
		t.Errorf("failures counted since %v, want one count since %v", f.history.since, testNow.Add(-24*time.Hour))
	}

	quiet, _ := fleetFakes()
	quiet.history.failed = nil
	quiet.queue.entries, quiet.locks.locks = nil, nil
	html = pageAs(t, quiet, "/", viewer)
	for _, tile := range []string{"In flight", "Queued", "Failed, last 24 h", "Locked apps"} {
		if want := `<span class="tile-label">` + tile + `</span><span class="tile-count">0</span>`; !strings.Contains(html, want) {
			t.Errorf("idle page does not contain %s", want)
		}
	}
}

func TestOverviewFilters(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		status string
		live   string
		apps   []string
	}{
		{status: "in-flight", live: "/?status=in-flight", apps: []string{"blog"}},
		{status: "queued", live: "/?status=queued", apps: []string{"blog", "home-assistant", "immich"}},
		{status: "failed", live: "/?status=failed", apps: []string{"paperless", "wiki"}},
		{status: "locked", live: "/?status=locked", apps: []string{"immich", "wiki"}},
		{status: "unknown", live: "/", apps: []string{"paperless", "blog", "home-assistant", "immich", "wiki", "docs", "miniflux"}},
	} {
		t.Run(tt.status, func(t *testing.T) {
			t.Parallel()

			f, apps := fleetFakes()
			opts := f.options(io.Discard)
			opts.Apps = apps
			path := "/?status=" + tt.status
			rec := serve(t, newMux(t, opts), call{path: path, principal: &viewer})
			html := rec.Body.String()
			var got []string
			for _, m := range rowAppPattern.FindAllStringSubmatch(html, -1) {
				got = append(got, m[1])
			}
			if rec.Code != http.StatusOK || !slices.Equal(got, tt.apps) {
				t.Errorf("GET %s = %d, apps %v, want %v", path, rec.Code, got, tt.apps)
			}
			if !strings.Contains(html, `hx-get="`+tt.live+`"`) {
				t.Errorf("refresh URL is missing %s", tt.live)
			}
			selected := strings.Contains(html, `href="`+path+`" aria-current="true"`)
			clear := strings.Contains(html, `href="/">Show all apps</a>`)
			if active := tt.live != "/"; selected != active || clear != active {
				t.Errorf("selected link = %v and clear link = %v, want both %v", selected, clear, active)
			}
			if !strings.Contains(html, "1 deploy in flight, 3 waiting.") {
				t.Error("the global status changed when the app list was filtered")
			}
			if tt.status == "failed" && strings.Count(html, "1 failed in the last 24 h") != len(tt.apps) {
				t.Error("failed app rows are missing their recent failure counts")
			}
		})
	}
}

func TestOverviewFilterWithNoMatches(t *testing.T) {
	t.Parallel()

	f, apps := fleetFakes()
	f.queue.entries = nil
	opts := f.options(io.Discard)
	opts.Apps = apps
	html := serve(t, newMux(t, opts), call{path: "/?status=in-flight", principal: &viewer}).Body.String()
	for _, want := range []string{"No apps match this filter.", `href="/">Show all apps</a>`, `hx-get="/?status=in-flight"`} {
		if !strings.Contains(html, want) {
			t.Errorf("empty filter page lacks %q", want)
		}
	}
}

func TestOverviewRows(t *testing.T) {
	t.Parallel()

	html, _ := fleetPage(t)
	for _, want := range []string{
		`<th scope="row"><a class="app-name" href="/apps/paperless">paperless</a><span class="sub">acme/paperless · main</span></th>`,
		chipHTML(roleFail, iconX, "failed") + ` <a href="/apps/paperless/deployments/415">#415</a> <span class="muted"><time datetime="2026-11-24T11:45:00Z">15 minutes ago`,
		`<span class="sub detail">after gate health: Degraded for 1m (CrashLoopBackOff) &lt;script&gt;`,
		`<span class="sub">since <time datetime="2026-11-22T12:05:00Z">47 hours ago`,
		`(<a href="/apps/paperless/deployments/409">#409</a>)`,
		chipHTML(roleRun, iconArc, "verifying") + ` <a href="/apps/blog/deployments/418">#418</a> <span class="muted">started <time datetime="2026-11-24T11:55:00Z">5 minutes ago`,
		`<span class="sub detail">After gate soak: pending. healthy for 6m40s of 10m &lt;script&gt;`,
		chipHTML(roleWait, iconClock, "queued") + ` <a href="/apps/home-assistant/deployments/417">#417</a> <span class="muted">queued <time datetime="2026-11-24T11:20:00Z">40 minutes ago`,
		`<span class="sub detail">Next attempt <time datetime="2026-11-24T12:03:00Z">in 3 minutes`,
		`<a href="/apps/immich/deployments/414">#414</a>`,
		`<span class="sub detail">Held by app lock</span>`,
		`<span class="sub">user:oidc:carol: read the migration notes first, since`,
		chipHTML(roleSkip, iconSkip, "skipped") + ` <a href="/apps/docs/deployments/412">#412</a>`,
		`<span class="sub detail">only docs/ changed</span>`,
		`<td><span class="muted">open</span></td>`,
		`<td><span class="muted">none</span></td>`,
		`<td>1 waiting</td>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page does not contain %s", want)
		}
	}
	if strings.Contains(html, hostile) {
		t.Error("page renders unescaped markup")
	}
	if strings.Contains(html, `href="/apps/blog/deployments/419"`) {
		t.Error("a deploy waiting behind the in-flight one is shown instead of the in-flight one")
	}
}

func TestOverviewStatusNamesFailures(t *testing.T) {
	t.Parallel()

	html, _ := fleetPage(t)
	want := `<p id="status" class="status" aria-live="polite">1 deploy in flight, 3 waiting. paperless failed 15 minutes ago. 2 apps locked.</p>`
	if !strings.Contains(html, want) {
		t.Errorf("page does not contain %s", want)
	}
}

func TestWaitReasons(t *testing.T) {
	t.Parallel()

	h := &Handler{now: func() time.Time { return testNow }}
	later := testNow.Add(time.Minute)
	queued := deployment(5, core.StateQueued)
	rollback := queued
	rollback.Kind = core.KindRollback
	lock := &core.Lock{Target: blog, Kind: core.LockFreeze}
	freeze := &core.Lock{Global: true, Kind: core.LockFreeze}
	tests := []struct {
		name         string
		entry        core.QueueEntry
		lock, freeze *core.Lock
		want         string
		at           bool
	}{
		{name: "free", entry: core.QueueEntry{Deployment: queued, AvailableAt: testNow}, want: "Waiting for a worker"},
		{name: "freeze", entry: core.QueueEntry{Deployment: queued}, lock: lock, freeze: freeze, want: "Held by the freeze"},
		{name: "app lock", entry: core.QueueEntry{Deployment: queued}, lock: lock, want: "Held by app lock"},
		{name: "backing off", entry: core.QueueEntry{Deployment: queued, AvailableAt: later}, want: "Next attempt", at: true},
		{name: "deployment locks do not hold", entry: core.QueueEntry{Deployment: queued}, lock: &core.Lock{Target: blog, Kind: core.LockDeployment}, want: "Waiting for a worker"},
		{name: "rollbacks ignore locks", entry: core.QueueEntry{Deployment: rollback}, lock: lock, freeze: freeze, want: "Waiting for a worker"},
	}
	for _, tt := range tests {
		got := h.waitReason(tt.entry, tt.lock, tt.freeze)
		if got.Text != tt.want || (got.At != nil) != tt.at {
			t.Errorf("%s: reason = %+v, want %q (time shown: %v)", tt.name, got, tt.want, tt.at)
		}
	}
}

func TestCurrentGate(t *testing.T) {
	t.Parallel()

	gate := func(name string, phase core.GatePhase, status core.GateStatus) core.GateResult {
		return core.GateResult{DeploymentID: 1, Name: name, Phase: phase, Status: status}
	}
	tests := []struct {
		name  string
		gates []core.GateResult
		want  string
	}{
		{name: "no gates yet"},
		{name: "first pending before gate", gates: []core.GateResult{gate("soak", core.GatePhaseAfter, core.GatePending), gate("ci", core.GatePhaseBefore, core.GatePassed), gate("window", core.GatePhaseBefore, core.GatePending)}, want: "window"},
		{name: "pending after gate", gates: []core.GateResult{gate("ci", core.GatePhaseBefore, core.GatePassed), gate("soak", core.GatePhaseAfter, core.GatePending)}, want: "soak"},
		{name: "all settled shows the last", gates: []core.GateResult{gate("ci", core.GatePhaseBefore, core.GatePassed), gate("health", core.GatePhaseAfter, core.GateFailed)}, want: "health"},
	}
	for _, tt := range tests {
		got := currentGate(tt.gates)
		var name string
		if got != nil {
			name = got.Name
		}
		if name != tt.want {
			t.Errorf("%s: gate = %q, want %q", tt.name, name, tt.want)
		}
	}
}

func TestOverviewSortsOldFailuresByTheirCurrentState(t *testing.T) {
	t.Parallel()

	f, apps := fleetFakes()
	for i, d := range f.history.latest {
		if d.Target.App == "paperless" {
			f.history.latest[i] = fleetDeployment("paperless", 415, core.StateFailed, 25*time.Hour)
		}
	}
	opts := f.options(io.Discard)
	opts.Apps = apps
	rec := serve(t, newMux(t, opts), call{path: "/", principal: &viewer})
	html := rec.Body.String()
	var got []string
	for _, m := range rowAppPattern.FindAllStringSubmatch(html, -1) {
		got = append(got, m[1])
	}
	want := []string{"blog", "home-assistant", "immich", "wiki", "docs", "miniflux", "paperless"}
	if !slices.Equal(got, want) {
		t.Errorf("rows = %q, want %q", got, want)
	}
	if strings.Contains(html, "paperless failed") {
		t.Error("status announces a failure older than the tile's window")
	}
	if !strings.Contains(html, chipHTML(roleFail, iconX, "failed")+` <a href="/apps/paperless/deployments/415">#415</a>`) {
		t.Error("the old failure is no longer shown in its row")
	}
	if f.history.gateReads != 1 {
		t.Errorf("gate reads = %d, want one batch", f.history.gateReads)
	}
}
