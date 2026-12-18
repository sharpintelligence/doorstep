package intake_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

func orderedApp(name string, after ...string) intake.App {
	app := promotedApp()
	app.Target = core.AppTarget(name)
	app.PromotePaths = []string{"apps/" + name}
	app.After = after
	return app
}

func trackedApps(h *harness) []string {
	h.commits.mu.Lock()
	defer h.commits.mu.Unlock()
	var apps []string
	for _, row := range h.commits.rows {
		apps = append(apps, row.Target.App)
	}
	return apps
}

func TestHandlePushTracksNamedAppsBeforeTheirDependents(t *testing.T) {
	t.Parallel()

	candidates := &fakeCandidates{candidates: map[string]bool{shaB: true}}
	h := newPromotedHarness(t, candidates, orderedApp("frontend", "workers"), orderedApp("workers", "controller"), orderedApp("controller"))
	h.checks.set("example-user/blog", shaB, green("lint"))

	h.push(t, push(shaB))
	if got, want := trackedApps(h), []string{"ntfy", "controller", "workers", "frontend"}; !slices.Equal(got, want) {
		t.Errorf("tracked %v, want %v", got, want)
	}
}

func TestHandlePushLeavesDependentsUntrackedWhenANamedAppCannotBeTracked(t *testing.T) {
	t.Parallel()

	candidates := &fakeCandidates{candidates: map[string]bool{shaB: true}}
	h := newPromotedHarness(t, candidates, orderedApp("frontend", "workers"), orderedApp("workers", "controller"), orderedApp("controller"))
	h.checks.set("example-user/blog", shaB, green("lint"))
	h.branches.set("example-user/blog", "main", shaB)
	h.commits.trackErr[core.AppTarget("controller")] = errors.New("database unavailable")

	_, err := h.svc.HandlePush(t.Context(), push(shaB))
	if err == nil || !strings.Contains(err.Error(), "not tracking "+shaB+" before controller has been (promote.after)") ||
		!strings.Contains(err.Error(), "before workers has been") {
		t.Fatalf("HandlePush = %v, want the dependents left untracked", err)
	}
	if got := trackedApps(h); !slices.Equal(got, []string{"ntfy"}) {
		t.Errorf("tracked %v, want only ntfy", got)
	}

	delete(h.commits.trackErr, core.AppTarget("controller"))
	h.deliver(t, push(shaB))
	if got, want := trackedApps(h), []string{"ntfy", "controller", "workers", "frontend"}; !slices.Equal(got, want) {
		t.Errorf("tracked %v after the retry, want %v", got, want)
	}
}
