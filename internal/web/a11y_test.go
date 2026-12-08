package web

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/auth"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deploys"
	"github.com/sharpintelligence/doorstep/internal/rollback"
)

var (
	headingPattern    = regexp.MustCompile(`<h([1-6])\b`)
	tabindexPattern   = regexp.MustCompile(`tabindex="(-?\d+)"`)
	idPattern         = regexp.MustCompile(`\sid="([^"]+)"`)
	controlPattern    = regexp.MustCompile(`<(input|select|textarea)\b[^>]*>`)
	controlID         = regexp.MustCompile(`\sid="([^"]+)"`)
	referencePattern  = regexp.MustCompile(`aria-(?:describedby|labelledby)="([^"]*)"`)
	wholeTable        = regexp.MustCompile(`(?s)<table\b.*?</table>`)
	headerCellPattern = regexp.MustCompile(`<th\b[^>]*>`)
	svgPattern        = regexp.MustCompile(`<svg\b[^>]*>`)
	landmarkPattern   = regexp.MustCompile(`<(nav|aside|section|div)\b([^>]*)>`)
	labelAttr         = regexp.MustCompile(`aria-label="([^"]+)"`)
	labelledByAttr    = regexp.MustCompile(`aria-labelledby="([^"]+)"`)
	disclosure        = regexp.MustCompile(`(?s)(<details\b[^>]*>).*?</details>`)
)

type a11yPage struct {
	name string
	html string
}

func a11yPages(t *testing.T) []a11yPage {
	t.Helper()
	var pages []a11yPage
	add := func(name string, f *fakes, apps []App, c call) {
		opts := f.options(io.Discard)
		if apps != nil {
			opts.Apps = apps
		}
		rec := serve(t, newMux(t, opts), c)
		if rec.Code >= http.StatusInternalServerError {
			t.Fatalf("%s = %d:\n%s", name, rec.Code, rec.Body.String())
		}
		pages = append(pages, a11yPage{name: name, html: rec.Body.String()})
	}
	fleet, apps := fleetFakes()
	add("overview", fleet, apps, call{path: "/", principal: &viewer})
	for _, principal := range []auth.Principal{viewer, deployer, admin} {
		for _, path := range []string{"/apps/blog", "/apps/blog?before=7", "/apps/blog/deployments/9", "/apps/blog/deployments/7", "/apps/blog/deployments/10", "/apps/blog/deployments/11", "/locks", "/audit", "/tokens", "/nowhere"} {
			add(string(principal.Role)+" "+path, richFakes(), nil, call{path: path, principal: &principal})
		}
	}
	add("app with forms", appFakes(), nil, call{path: "/apps/blog", principal: &deployer})
	add("unlocked app", unlockedFakes(), nil, call{path: "/apps/blog", principal: &deployer})
	add("unlocked locks", unlockedFakes(), nil, call{path: "/locks", principal: &deployer})
	for _, failed := range failedForms() {
		f := unlockedFakes()
		if failed.setup != nil {
			failed.setup(f)
		}
		add("failed "+failed.name, f, nil, call{method: http.MethodPost, path: failed.path, form: failed.form, principal: &admin})
	}
	return pages
}

func TestPagesMeetTheAccessibilityBasics(t *testing.T) {
	t.Parallel()

	for _, page := range a11yPages(t) {
		t.Run(page.name, func(t *testing.T) {
			t.Parallel()
			html := page.html
			if !strings.Contains(html, `<a class="skip" href="#main">`) || !strings.Contains(html, `<main id="main" tabindex="-1">`) {
				t.Error("no skip link to the main landmark")
			}
			levels := headingPattern.FindAllStringSubmatch(html, -1)
			if len(levels) == 0 || levels[0][1] != "1" || strings.Count(html, "<h1") != 1 {
				t.Errorf("want exactly one h1, first; headings %v", levels)
			}
			for i := 1; i < len(levels); i++ {
				prev, _ := strconv.Atoi(levels[i-1][1])
				next, _ := strconv.Atoi(levels[i][1])
				if next > prev+1 {
					t.Errorf("heading h%d follows h%d", next, prev)
				}
			}
			for _, m := range tabindexPattern.FindAllStringSubmatch(html, -1) {
				if n, _ := strconv.Atoi(m[1]); n > 0 {
					t.Errorf("positive tabindex %s changes the tab order", m[1])
				}
			}
			ids := map[string]bool{}
			for _, m := range idPattern.FindAllStringSubmatch(html, -1) {
				if ids[m[1]] {
					t.Errorf("duplicate id %q", m[1])
				}
				ids[m[1]] = true
			}
			for _, m := range referencePattern.FindAllStringSubmatch(html, -1) {
				for _, id := range strings.Fields(m[1]) {
					if !ids[id] {
						t.Errorf("aria reference to missing id %q", id)
					}
				}
			}
			names := map[string]bool{}
			for _, m := range landmarkPattern.FindAllStringSubmatch(html, -1) {
				if m[1] == "div" && !strings.Contains(m[2], `role="region"`) {
					continue
				}
				name := ""
				if label := labelAttr.FindStringSubmatch(m[2]); label != nil {
					name = label[1]
				} else if by := labelledByAttr.FindStringSubmatch(m[2]); by != nil {
					name = elementText(html, by[1])
				} else {
					continue
				}
				if names[name] {
					t.Errorf("two landmarks are both named %q", name)
				}
				names[name] = true
			}
			assertLabelled(t, html)
			for _, table := range wholeTable.FindAllString(html, -1) {
				if !strings.Contains(table, "<caption") {
					t.Errorf("table without a caption:\n%s", table)
				}
				for _, th := range headerCellPattern.FindAllString(table, -1) {
					if !strings.Contains(th, `scope="`) {
						t.Errorf("header cell without scope: %s", th)
					}
				}
			}
			for _, svg := range svgPattern.FindAllString(html, -1) {
				if !strings.Contains(svg, `aria-hidden="true"`) || !strings.Contains(svg, `focusable="false"`) {
					t.Errorf("icon is not hidden from assistive technology: %s", svg)
				}
			}
			if strings.Contains(html, "<style") || strings.Contains(html, " style=") || strings.Contains(html, "<script>") {
				t.Error("inline style or script")
			}
		})
	}
}

func elementText(html, id string) string {
	start := strings.Index(html, `id="`+id+`"`)
	if start < 0 {
		return ""
	}
	rest := html[start:]
	rest = rest[strings.Index(rest, ">")+1:]
	return strings.TrimSpace(rest[:strings.IndexByte(rest, '<')])
}

func assertLabelled(t *testing.T, html string) {
	t.Helper()
	for _, loc := range controlPattern.FindAllStringIndex(html, -1) {
		control := html[loc[0]:loc[1]]
		if strings.Contains(control, `type="hidden"`) {
			continue
		}
		if m := controlID.FindStringSubmatch(control); m != nil && strings.Contains(html, `<label for="`+m[1]+`"`) {
			continue
		}
		before := html[:loc[0]]
		if open := strings.LastIndex(before, "<label"); open >= 0 && open > strings.LastIndex(before, "</label>") {
			continue
		}
		t.Errorf("control without a label: %s", control)
	}
}

type failedForm struct {
	name    string
	path    string
	form    url.Values
	setup   func(f *fakes)
	control string
}

func failedForms() []failedForm {
	return []failedForm{
		{name: "deploy", path: "/apps/blog/deployments", form: url.Values{"commit_sha": {shaApp}}, setup: func(f *fakes) { f.deploys.deployErr = deploys.ErrCommitNotFound }, control: "commit_sha"},
		{name: "rollback", path: "/apps/blog/rollback", form: url.Values{}, setup: func(f *fakes) {
			f.rollbacks.rollbackErr = func(rollback.Request) error { return core.ErrNoRollbackTarget }
		}, control: "rollback_to"},
		{name: "lock app", path: "/apps/blog/lock", form: url.Values{"reason": {"x"}, "expires_in": {"tomorrow"}}, control: "lock_reason"},
		{name: "block", path: "/apps/blog/block", form: url.Values{"ref": {"latest"}}, control: "block_ref"},
		{name: "freeze", path: "/locks/global", form: url.Values{"reason": {"x"}, "expires_in": {"tomorrow"}}, control: "global_reason"},
		{name: "lock from locks", path: "/locks/app", form: url.Values{"app": {"blog"}, "reason": {"x"}, "expires_in": {"tomorrow"}}, control: "lock_app"},
		{name: "lock from locks without an app", path: "/locks/app", form: url.Values{"reason": {"x"}}, control: "lock_app"},
		{name: "block from locks", path: "/blocks", form: url.Values{"app": {"blog"}, "ref": {"latest"}}, control: "block_app"},
		{name: "block from locks without an app", path: "/blocks", form: url.Values{"ref": {shaApp}}, control: "block_app"},
		{name: "token", path: "/tokens", form: url.Values{"name": {"ci"}, "role": {"viewer"}, "expires_in": {"-1h"}}, control: "token_name"},
		{name: "cancel", path: "/apps/blog/deployments/9/cancel", form: url.Values{}, setup: func(f *fakes) { f.deploys.cancelErr = deploys.ErrNotCancellable }, control: "cancel_reason"},
	}
}

func TestFailedFormsPointAtTheError(t *testing.T) {
	t.Parallel()

	for _, failed := range failedForms() {
		t.Run(failed.name, func(t *testing.T) {
			t.Parallel()
			f := unlockedFakes()
			if failed.setup != nil {
				failed.setup(f)
			}
			rec := serve(t, newMux(t, f.options(io.Discard)), call{method: http.MethodPost, path: failed.path, form: failed.form, principal: &admin})
			html := rec.Body.String()
			if rec.Code < http.StatusBadRequest || !strings.Contains(html, `<p id="form-error" class="error" role="alert">`) {
				t.Fatalf("status = %d, want an error tied to the form:\n%s", rec.Code, html)
			}
			control := regexp.MustCompile(fmt.Sprintf(`<(?:input|select) id="%s"[^>]*aria-describedby="[^"]*\bform-error\b`, failed.control))
			if !control.MatchString(html) {
				t.Errorf("%s does not point at the error message", failed.control)
			}
			for _, details := range disclosure.FindAllStringSubmatch(html, -1) {
				if strings.Contains(details[0], `id="`+failed.control+`"`) && !strings.Contains(details[1], " open") {
					t.Errorf("the disclosure holding %s is closed after the error", failed.control)
				}
			}
			if strings.Count(html, "form-error") != 2 {
				t.Errorf("form-error referenced %d times, want the message and one field", strings.Count(html, "form-error")-1)
			}
		})
	}
}

func TestOnlyTheFailedFormPointsAtTheError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		path  string
		form  url.Values
		setup func(f *fakes)
	}{
		{name: "unblock", path: "/apps/blog/unblock", form: url.Values{"ref": {shaApp}}, setup: func(f *fakes) { f.rollbacks.unblockErr = core.ErrNotFound }},
		{name: "release", path: "/locks/global/release", form: url.Values{}, setup: func(f *fakes) { f.locks.unlockErr = core.ErrNotFound }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := unlockedFakes()
			tt.setup(f)
			rec := serve(t, newMux(t, f.options(io.Discard)), call{method: http.MethodPost, path: tt.path, form: tt.form, principal: &deployer})
			html := rec.Body.String()
			if rec.Code != http.StatusNotFound || strings.Count(html, "form-error") != 1 {
				t.Fatalf("status = %d; the failed control has no field, so only the message carries form-error:\n%s", rec.Code, html)
			}
			for _, details := range disclosure.FindAllStringSubmatch(html, -1) {
				if strings.Contains(details[1], " open") {
					t.Errorf("an unrelated disclosure opened after the error: %s", details[1])
				}
			}
		})
	}
}

func TestStylesheetKeepsFocusMotionAndTargets(t *testing.T) {
	t.Parallel()

	css := stylesheet(t)
	if !strings.Contains(block(t, css, ":focus-visible {"), "outline: var(--focus-ring)") {
		t.Error(":focus-visible does not draw the focus ring")
	}
	for _, removed := range []string{"outline: none", "outline: 0", "outline-width: 0"} {
		if strings.Contains(css, removed) {
			t.Errorf("app.css removes the focus outline with %q", removed)
		}
	}
	motion := block(t, css, "@media (prefers-reduced-motion: reduce) {\n  *, ::before, ::after {")
	if !strings.Contains(motion, "animation-duration: 0.01ms !important") || !strings.Contains(motion, "transition-duration: 0.01ms !important") {
		t.Error("reduced motion does not stop animations and transitions")
	}
	if !strings.Contains(block(t, css, ".skip:focus {"), "min-height: var(--target-touch)") {
		t.Error("the skip link is under 44px high when shown")
	}
	tokens := properties(block(t, css, ":root {"))
	if tokens["--target-min"] != "32px" || tokens["--target-touch"] != "44px" {
		t.Errorf("target tokens = %q and %q, want 32px and 44px", tokens["--target-min"], tokens["--target-touch"])
	}
	if !strings.Contains(block(t, css, "@media (max-width: 40rem), (pointer: coarse) {\n  :root {"), "--control-height: var(--target-touch)") {
		t.Error("form controls are under 44px high on phones and touch screens")
	}
	if !strings.Contains(block(t, css, ":is(td, tbody th, .facts dd, .lineage dd, ul.related, .app-now-head, .gate-links, .crumbs, .freeze, .app-pager) a:not(.button)::after {"), "inset: calc((100% - var(--target-min)) / 2) 0") {
		t.Error("links in tables are under 32px high")
	}
}
