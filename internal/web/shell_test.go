package web

import (
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/auth"
	"github.com/sharpintelligence/doorstep/internal/core"
)

func pageAnyStatus(t *testing.T, f *fakes, path string, principal auth.Principal) string {
	t.Helper()
	return serve(t, newMux(t, f.options(io.Discard)), call{path: path, principal: &principal}).Body.String()
}

func TestNavigationByRole(t *testing.T) {
	t.Parallel()

	tests := []struct {
		principal auth.Principal
		tokens    bool
	}{
		{principal: viewer},
		{principal: reporter},
		{principal: deployer},
		{principal: admin, tokens: true},
	}
	for _, tt := range tests {
		t.Run(string(tt.principal.Role), func(t *testing.T) {
			t.Parallel()
			html := pageAs(t, richFakes(), "/audit", tt.principal)
			for _, want := range []string{
				`<nav class="primary" aria-label="Main">`,
				`<a href="/">Apps</a>`,
				`<a href="/locks">Locks and blocks<span id="nav-active"><span class="badge"`,
				`<a href="/audit" aria-current="page">Audit</a>`,
			} {
				if !strings.Contains(html, want) {
					t.Errorf("navigation does not contain %s", want)
				}
			}
			if got := strings.Contains(html, `href="/tokens"`); got != tt.tokens {
				t.Errorf("tokens link shown = %t, want %t", got, tt.tokens)
			}
		})
	}
}

func TestSignedOutPagesHaveNoNavigationOrFreeze(t *testing.T) {
	t.Parallel()

	opts := richFakes().options(io.Discard)
	opts.SignIn = false
	rec := serve(t, newMux(t, opts), call{path: "/"})
	html := rec.Body.String()
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d:\n%s", rec.Code, html)
	}
	for _, reject := range []string{`aria-label="Main"`, `id="freeze"`, "frozen", "user:oidc:bob"} {
		if strings.Contains(html, reject) {
			t.Errorf("signed-out page contains %q", reject)
		}
	}
}

var freezePattern = regexp.MustCompile(`(?s)<div id="freeze"><section class="freeze" aria-label="Freeze notice"><p>` + regexp.QuoteMeta(chipHTML(roleLock, iconLock, "frozen")) + ` <strong>All deploys are frozen</strong> by user:oidc:bob: release &lt;script&gt;alert\(1\)&lt;/script&gt;\. Since <time datetime="2026-11-24T11:50:00Z">10 minutes ago <span class="abs">2026-11-24 11:50 UTC</span></time>\. Rollbacks still run\.</p>(<a href="/locks#global">Details</a>)?</section></div>`)

func TestFreezeStripOnEveryPage(t *testing.T) {
	t.Parallel()

	paths := []string{"/", "/apps/blog", "/apps/blog?before=7", "/apps/blog/deployments/9", "/apps/blog/deployments/7", "/locks", "/audit", "/tokens", "/nowhere"}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			html := pageAnyStatus(t, richFakes(), path, admin)
			strip := freezePattern.FindStringSubmatch(html)
			if strip == nil {
				t.Fatalf("no freeze strip:\n%s", html)
			}
			if details := strip[1] != ""; details == (path == "/locks") {
				t.Errorf("details link shown = %t on %s", details, path)
			}
			if strings.Contains(liveRegion(html), "All deploys are frozen") {
				t.Error("freeze strip is inside the refreshed region")
			}

			unlocked := pageAnyStatus(t, unlockedFakes(), path, admin)
			if !strings.Contains(unlocked, `<div id="freeze"></div>`) || strings.Contains(unlocked, "frozen") {
				t.Errorf("freeze strip without a global lock:\n%s", unlocked)
			}
		})
	}
}

func TestFreezeStripSurvivesALockReadFailure(t *testing.T) {
	t.Parallel()

	f := richFakes()
	f.locks.listErr = errBoom
	rec := serve(t, newMux(t, f.options(io.Discard)), call{path: "/audit", principal: &viewer})
	if html := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(html, `<div id="freeze"></div>`) {
		t.Fatalf("status = %d:\n%s", rec.Code, html)
	}
}

var (
	livePolite = regexp.MustCompile(`aria-live=|role="(status|log|marquee|timer)"`)
	statusLine = regexp.MustCompile(`<p id="status" class="status" aria-live="polite">[^<]+</p>`)
)

func TestOnlyTheStatusSentenceIsALiveRegion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		path   string
		status string
	}{
		{path: "/", status: "Deploys are frozen. 1 deploy in flight, 1 waiting. 1 app locked."},
		{path: "/apps/blog", status: "Deploys are frozen. Running #7. #9 is syncing. 1 waiting. blog is locked."},
		{path: "/apps/blog/deployments/9", status: "Deploys are frozen. Deployment #9 is syncing."},
		{path: "/apps/blog/deployments/7", status: "Deploys are frozen. Deployment #7 succeeded."},
		{path: "/locks", status: "A global freeze and 1 app lock are stopping deploys. 1 version is blocked."},
		{path: "/locks?notice=locked", status: "A global freeze and 1 app lock are stopping deploys. 1 version is blocked."},
		{path: "/audit"},
		{path: "/tokens"},
		{path: "/nowhere"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			t.Parallel()
			html := pageAnyStatus(t, richFakes(), tt.path, admin)
			regions := livePolite.FindAllString(html, -1)
			if tt.status == "" {
				if len(regions) > 0 || strings.Contains(html, `id="status"`) {
					t.Errorf("live regions %q on a page without a status sentence", regions)
				}
				return
			}
			if len(regions) != 1 {
				t.Errorf("live regions = %q, want only the status sentence", regions)
			}
			line := statusLine.FindString(html)
			if !strings.Contains(line, ">"+tt.status+"<") {
				t.Errorf("status sentence = %q, want %q", line, tt.status)
			}
			if strings.Contains(liveRegion(html), `id="status"`) {
				t.Error("status sentence is inside the refreshed region; a swap would replace the live region instead of announcing it")
			}
		})
	}
}

func TestStatusSentences(t *testing.T) {
	t.Parallel()

	failed := deployment(3, core.StateFailed)
	cancelled := deployment(4, core.StateCancelled)
	rel := (&Handler{now: func() time.Time { return testNow }}).relTime
	tests := []struct {
		name string
		got  string
		want string
	}{
		{name: "no apps", got: overviewView{}.status(rel), want: "No apps are configured."},
		{name: "idle apps", got: overviewView{Apps: []appSummary{{App: blogApp}}}.status(rel), want: "Nothing is deploying."},
		{
			name: "busy apps",
			got: overviewView{
				Apps:  []appSummary{{App: blogApp, Activity: &failed}, {App: App{Name: "shop"}, Activity: &failed}, {App: App{Name: "wiki"}, Activity: &cancelled}},
				Tiles: overviewTiles{InFlight: 2, Queued: 3, Locked: 1},
			}.status(rel),
			want: "2 deploys in flight, 3 waiting. blog failed 1 hour ago, shop failed 1 hour ago. 1 app locked.",
		},
		{name: "new app", got: appView{App: blogApp}.status(), want: "Nothing deployed yet."},
		{name: "cancelled deployment", got: deploymentView{}.withDeployment(cancelled).status(), want: "Deployment #4 was cancelled."},
		{name: "no locks", got: locksView{}.status(), want: "Nothing is stopping deploys."},
		{name: "global lock", got: locksView{Global: &core.Lock{}}.status(), want: "A global freeze is stopping deploys."},
		{name: "one app lock", got: locksView{Apps: make([]core.Lock, 1)}.status(), want: "1 app lock is stopping deploys."},
		{name: "app locks", got: locksView{Apps: make([]core.Lock, 2)}.status(), want: "2 app locks are stopping deploys."},
		{name: "one block", got: locksView{BlocksTotal: 1}.status(), want: "Nothing is stopping deploys. 1 version is blocked."},
		{name: "blocks and a freeze", got: locksView{Global: &core.Lock{}, BlocksTotal: 3}.status(), want: "A global freeze is stopping deploys. 3 versions are blocked."},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s: status = %q, want %q", tt.name, tt.got, tt.want)
		}
	}
}

func (v deploymentView) withDeployment(d core.Deployment) deploymentView {
	v.Deployment = d
	return v
}

var breadcrumbPattern = regexp.MustCompile(`<nav class="crumbs" aria-label="Breadcrumb"><ol>(.*?)</ol></nav>\s*<h1>([^<]*)</h1>`)

func TestBreadcrumbsAndHeadings(t *testing.T) {
	t.Parallel()

	tests := []struct {
		path    string
		crumbs  string
		heading string
	}{
		{path: "/apps/blog", crumbs: `<li><a href="/">Apps</a></li><li><span aria-current="page">blog</span></li>`, heading: "blog"},
		{path: "/apps/blog/deployments/9", crumbs: `<li><a href="/">Apps</a></li><li><a href="/apps/blog">blog</a></li><li>default</li>`, heading: "Deployment #9 of blog"},
		{path: "/", heading: "Apps"},
		{path: "/locks", heading: "Locks and blocks"},
		{path: "/audit", heading: "Audit log"},
		{path: "/tokens", heading: "API tokens"},
	}
	for _, tt := range tests {
		html := pageAs(t, richFakes(), tt.path, admin)
		if tt.crumbs == "" {
			if strings.Contains(html, `aria-label="Breadcrumb"`) || strings.Count(html, "<h1>"+tt.heading+"</h1>") != 1 {
				t.Errorf("%s: want no breadcrumb and one heading %q:\n%s", tt.path, tt.heading, html)
			}
			continue
		}
		m := breadcrumbPattern.FindStringSubmatch(html)
		if m == nil || m[1] != tt.crumbs || m[2] != tt.heading || strings.Count(html, "<h1>") != 1 {
			t.Errorf("%s: breadcrumb and heading = %q, want %q then <h1>%s</h1>", tt.path, m, tt.crumbs, tt.heading)
		}
	}
}

var (
	tablePattern  = regexp.MustCompile(`(?s)<table>\s*<caption[^>]*>`)
	scrollPattern = regexp.MustCompile(`<div class="table-scroll" role="region" aria-labelledby="([^"]+)" tabindex="0">\s*<table>\s*<caption id="([^"]+)">`)
)

func TestTablesScrollInsideLabelledRegions(t *testing.T) {
	t.Parallel()

	paths := []string{"/", "/apps/blog", "/apps/blog/deployments/9", "/apps/blog/deployments/10", "/locks", "/audit", "/tokens"}
	tables := 0
	for _, path := range paths {
		html := pageAs(t, richFakes(), path, admin)
		all := tablePattern.FindAllString(html, -1)
		wrapped := scrollPattern.FindAllStringSubmatch(html, -1)
		if len(all) != len(wrapped) || strings.Count(html, "<table") != len(all) {
			t.Errorf("%s: %d tables, %d with a caption, %d in a labelled scroll region", path, strings.Count(html, "<table"), len(all), len(wrapped))
		}
		ids := map[string]bool{}
		for _, m := range wrapped {
			tables++
			if m[1] != m[2] || ids[m[1]] {
				t.Errorf("%s: region labelled by %q, caption id %q, ids so far %v", path, m[1], m[2], ids)
			}
			ids[m[1]] = true
		}
	}
	if tables < 9 {
		t.Fatalf("found only %d tables; the test is not looking at the pages", tables)
	}
}

func TestTimesShowAbsoluteTimeWithoutJavaScript(t *testing.T) {
	t.Parallel()

	expires := time.Date(2026, 11, 24, 23, 5, 59, 0, time.FixedZone("CET", 3600))
	if got := absTime(&expires); got != "2026-11-24 22:05 UTC" {
		t.Errorf("absTime = %q", got)
	}
	for _, empty := range []any{(*time.Time)(nil), time.Time{}, "now"} {
		if got := absTime(empty); got != "" {
			t.Errorf("absTime(%v) = %q, want empty", empty, got)
		}
	}

	html := pageAs(t, richFakes(), "/locks", viewer)
	want := `<td><time datetime="2026-11-24T14:00:00Z">in 2 hours <span class="abs">2026-11-24 14:00 UTC</span></time></td>`
	if !strings.Contains(html, want) {
		t.Errorf("locks page does not show the expiry as %s:\n%s", want, html)
	}
	if n, abs := strings.Count(html, "<time "), strings.Count(html, `<span class="abs">`); n == 0 || n != abs {
		t.Errorf("%d times, %d with an absolute time", n, abs)
	}
}

func TestStatusSentenceWithoutAFreeze(t *testing.T) {
	t.Parallel()

	html := pageAs(t, unlockedFakes(), "/apps/blog", viewer)
	if line := statusLine.FindString(html); !strings.Contains(line, ">Running #7. #9 is syncing. 1 waiting.<") {
		t.Errorf("status sentence = %q", line)
	}
}

func TestEachPageReadsLocksOnce(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"/", "/apps/blog", "/locks", "/apps/blog/deployments/9", "/audit"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			f := richFakes()
			pageAs(t, f, path, viewer)
			if f.locks.lists != 1 {
				t.Errorf("lock list read %d times, want once", f.locks.lists)
			}
			wantCount := 1
			if path == "/locks" {
				wantCount = 0
			}
			if f.rollbacks.blockCounts != wantCount || f.rollbacks.blockLists != 1-wantCount {
				t.Errorf("blocks counted %d times and listed %d times", f.rollbacks.blockCounts, f.rollbacks.blockLists)
			}
		})
	}
}

const lockBadge = `Locks and blocks<span id="nav-active"><span class="badge" aria-hidden="true">3</span><span class="visually-hidden">, 3 active</span></span></a>`

const lockLink = `<a href="/locks">Locks and blocks<span id="nav-active"></span></a>`

func TestNavigationBadgeIsInThePollResponse(t *testing.T) {
	t.Parallel()

	html := pageAs(t, richFakes(), "/", viewer)
	if !strings.Contains(html, `<span id="nav-active"><span class="badge"`) {
		t.Error("poll response does not contain the badge in #nav-active")
	}
	if !strings.Contains(html, `#nav-active:innerHTML`) {
		t.Error("live region does not pull the badge out of the poll response")
	}
}

func TestNavigationBadgeCountsLocksAndBlocks(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"/", "/apps/blog", "/locks", "/apps/blog/deployments/9", "/audit"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			if html := pageAs(t, richFakes(), path, viewer); !strings.Contains(html, lockBadge) {
				t.Errorf("navigation does not contain %s", lockBadge)
			}
		})
	}
}

func TestNavigationBadgeIsAbsentWhenNothingIsActive(t *testing.T) {
	t.Parallel()

	f := unlockedFakes()
	f.rollbacks.blocks, f.rollbacks.otherBlocks = nil, nil
	html := pageAs(t, f, "/audit", viewer)
	if !strings.Contains(html, lockLink) || strings.Contains(html, `class="badge"`) {
		t.Errorf("navigation shows a badge with nothing active:\n%s", html)
	}
}

func TestNavigationBadgeDegradesOnReadFailure(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*fakes){
		"locks":  func(f *fakes) { f.locks.listErr = errBoom },
		"blocks": func(f *fakes) { f.rollbacks.listErr = errBoom },
	}
	for name, fail := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := richFakes()
			fail(f)
			html := pageAnyStatus(t, f, "/audit", viewer)
			if !strings.Contains(html, lockLink) || strings.Contains(html, `class="badge"`) {
				t.Errorf("navigation shows a badge after a failed read:\n%s", html)
			}
		})
	}
}
