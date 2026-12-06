package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type appSummary struct {
	App        App
	Current    *core.Deployment
	Latest     *core.Deployment
	QueueDepth int
	InFlight   int
	Lock       *core.Lock
}

type overviewView struct {
	Apps      []appSummary
	freeze    *core.Lock
	lockCount int
}

func (v overviewView) status() string {
	if len(v.Apps) == 0 {
		return "No apps are configured."
	}
	var inFlight, waiting, locked int
	var failed []string
	for _, a := range v.Apps {
		inFlight += a.InFlight
		waiting += a.QueueDepth
		if a.Lock != nil {
			locked++
		}
		if a.Latest != nil && a.Latest.State == core.StateFailed {
			failed = append(failed, a.App.Name)
		}
	}
	var parts []string
	if inFlight == 0 && waiting == 0 {
		parts = append(parts, "Nothing is deploying.")
	} else {
		parts = append(parts, fmt.Sprintf("%s in flight, %d waiting.", plural(inFlight, "deploy"), waiting))
	}
	if len(failed) > 0 {
		parts = append(parts, "Latest deployment failed: "+strings.Join(failed, ", ")+".")
	}
	if locked > 0 {
		parts = append(parts, plural(locked, "app")+" locked.")
	}
	return strings.Join(parts, " ")
}

type lockSet struct {
	global *core.Lock
	count  int
	apps   map[string]*core.Lock
}

func (h *Handler) readLocks(ctx context.Context) (lockSet, error) {
	locks, err := h.locks.List(ctx)
	if err != nil {
		return lockSet{}, fmt.Errorf("list locks: %w", err)
	}
	set := lockSet{apps: map[string]*core.Lock{}, count: len(locks)}
	for _, l := range locks {
		if l.Global {
			set.global = &l
			continue
		}
		set.apps[l.Target.App] = &l
	}
	return set, nil
}

func (h *Handler) current(ctx context.Context, t core.Target) (*core.Deployment, error) {
	d, err := h.history.CurrentDeployment(ctx, t)
	if errors.Is(err, core.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("current deployment of %s: %w", t, err)
	}
	return &d, nil
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
	view, err := h.loadOverview(r.Context())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	p := h.newPage(r, "Apps", "apps", view)
	p.Status = view.status()
	p.setLocks(view.freeze, view.lockCount)
	p.Live = "/"
	h.render(w, r, http.StatusOK, "overview", p)
}

func byTarget(deployments []core.Deployment) map[core.Target]*core.Deployment {
	out := make(map[core.Target]*core.Deployment, len(deployments))
	for i := range deployments {
		out[deployments[i].Target] = &deployments[i]
	}
	return out
}

func (h *Handler) loadOverview(ctx context.Context) (overviewView, error) {
	locks, err := h.readLocks(ctx)
	if err != nil {
		return overviewView{}, err
	}
	current, err := h.history.CurrentDeployments(ctx)
	if err != nil {
		return overviewView{}, fmt.Errorf("current deployments: %w", err)
	}
	latest, err := h.history.LatestDeployments(ctx)
	if err != nil {
		return overviewView{}, fmt.Errorf("latest deployments: %w", err)
	}
	entries, err := h.queue.Entries(ctx, "")
	if err != nil {
		return overviewView{}, fmt.Errorf("queue: %w", err)
	}
	currentByTarget, latestByTarget := byTarget(current), byTarget(latest)
	waiting, inFlight := map[core.Target]int{}, map[core.Target]int{}
	for _, e := range entries {
		if e.InFlight() {
			inFlight[e.Deployment.Target]++
		} else {
			waiting[e.Deployment.Target]++
		}
	}
	view := overviewView{Apps: make([]appSummary, 0, len(h.apps)), freeze: locks.global, lockCount: locks.count}
	for _, app := range h.apps {
		view.Apps = append(view.Apps, appSummary{
			App:        app,
			Current:    currentByTarget[app.Target],
			Latest:     latestByTarget[app.Target],
			QueueDepth: waiting[app.Target],
			InFlight:   inFlight[app.Target],
			Lock:       locks.apps[app.Name],
		})
	}
	return view, nil
}
