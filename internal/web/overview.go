package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const failedWindow = 24 * time.Hour

type urgency int

const (
	urgencyFailed urgency = iota
	urgencyInFlight
	urgencyQueued
	urgencyLocked
	urgencyIdle
)

type waitReason struct {
	Text string
	At   *time.Time
}

type appSummary struct {
	App         App
	Current     *core.Deployment
	Activity    *core.Deployment
	Gate        *core.GateResult
	Waiting     *waitReason
	QueueDepth  int
	InFlight    int
	Failures    int
	Lock        *core.Lock
	failedSince time.Time
}

func (a appSummary) urgency() urgency {
	switch {
	case a.Activity != nil && a.Activity.State == core.StateFailed && !settledAt(*a.Activity).Before(a.failedSince):
		return urgencyFailed
	case a.InFlight > 0:
		return urgencyInFlight
	case a.QueueDepth > 0:
		return urgencyQueued
	case a.Lock != nil:
		return urgencyLocked
	}
	return urgencyIdle
}

func (a appSummary) Since() time.Time {
	return settledAt(*a.Current)
}

func (a appSummary) WhenLabel() string {
	switch {
	case a.InFlight > 0:
		return "started"
	case a.Activity.State == core.StateQueued:
		return "queued"
	}
	return ""
}

func (a appSummary) WhenAt() time.Time {
	d := a.Activity
	switch {
	case a.InFlight > 0 && d.StartedAt != nil:
		return *d.StartedAt
	case a.InFlight > 0 || d.State == core.StateQueued:
		return d.CreatedAt
	}
	return settledAt(*d)
}

func settledAt(d core.Deployment) time.Time {
	switch {
	case d.FinishedAt != nil:
		return *d.FinishedAt
	case d.StartedAt != nil:
		return *d.StartedAt
	}
	return d.CreatedAt
}

type overviewTiles struct {
	InFlight int
	Queued   int
	Failed   int
	Locked   int
}

type overviewView struct {
	Apps      []appSummary
	Tiles     overviewTiles
	Filter    string
	freeze    *core.Lock
	lockCount int
}

func (v overviewView) VisibleApps() []appSummary {
	if v.Filter == "" {
		return v.Apps
	}
	var visible []appSummary
	for _, a := range v.Apps {
		if (v.Filter == "in-flight" && a.InFlight > 0) ||
			(v.Filter == "queued" && a.QueueDepth > 0) ||
			(v.Filter == "failed" && a.Failures > 0) ||
			(v.Filter == "locked" && a.Lock != nil) {
			visible = append(visible, a)
		}
	}
	return visible
}

func (v overviewView) status(rel func(any) string) string {
	if len(v.Apps) == 0 {
		return "No apps are configured."
	}
	var parts []string
	if v.Tiles.InFlight == 0 && v.Tiles.Queued == 0 {
		parts = append(parts, "Nothing is deploying.")
	} else {
		parts = append(parts, fmt.Sprintf("%s in flight, %d waiting.", plural(v.Tiles.InFlight, "deploy"), v.Tiles.Queued))
	}
	var failed []string
	for _, a := range v.Apps {
		if a.urgency() == urgencyFailed {
			failed = append(failed, a.App.Name+" failed "+rel(a.WhenAt()))
		}
	}
	if len(failed) > 0 {
		parts = append(parts, strings.Join(failed, ", ")+".")
	}
	if v.Tiles.Locked > 0 {
		parts = append(parts, plural(v.Tiles.Locked, "app")+" locked.")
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
	live := "/"
	switch filter := r.URL.Query().Get("status"); filter {
	case "in-flight", "queued", "failed", "locked":
		view.Filter = filter
		live = "/?status=" + filter
	}
	p := h.newPage(r, "Apps", "apps", view)
	p.Status = view.status(h.relTime)
	p.setLocks(view.freeze, view.lockCount)
	p.Live = live
	h.render(w, r, http.StatusOK, "overview", p)
}

func byTarget(deployments []core.Deployment) map[core.Target]*core.Deployment {
	out := make(map[core.Target]*core.Deployment, len(deployments))
	for i := range deployments {
		out[deployments[i].Target] = &deployments[i]
	}
	return out
}

type targetQueue struct {
	inFlight    *core.QueueEntry
	nextWaiting *core.QueueEntry
	inFlightN   int
	waitingN    int
}

func queuesByTarget(entries []core.QueueEntry) map[core.Target]*targetQueue {
	out := map[core.Target]*targetQueue{}
	for i := range entries {
		e := &entries[i]
		q := out[e.Deployment.Target]
		if q == nil {
			q = &targetQueue{}
			out[e.Deployment.Target] = q
		}
		if e.InFlight() {
			q.inFlightN++
			if q.inFlight == nil {
				q.inFlight = e
			}
			continue
		}
		q.waitingN++
		if q.nextWaiting == nil {
			q.nextWaiting = e
		}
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
	currentByTarget, latestByTarget, queues := byTarget(current), byTarget(latest), queuesByTarget(entries)
	view := overviewView{Apps: make([]appSummary, 0, len(h.apps)), freeze: locks.global, lockCount: locks.count}
	failedSince := h.now().Add(-failedWindow)
	failures, err := h.history.CountFailedByTargetSince(ctx, failedSince)
	if err != nil {
		return overviewView{}, fmt.Errorf("failed deployments: %w", err)
	}
	var moving []core.DeploymentID
	for _, app := range h.apps {
		s := appSummary{App: app, Current: currentByTarget[app.Target], Activity: latestByTarget[app.Target], Lock: locks.apps[app.Name], Failures: failures[app.Target], failedSince: failedSince}
		if q := queues[app.Target]; q != nil {
			s.InFlight, s.QueueDepth = q.inFlightN, q.waitingN
			switch {
			case q.inFlight != nil:
				s.Activity = &q.inFlight.Deployment
				moving = append(moving, s.Activity.ID)
			case q.nextWaiting != nil:
				s.Activity = &q.nextWaiting.Deployment
				s.Waiting = h.waitReason(*q.nextWaiting, s.Lock, locks.global)
			}
		}
		view.Tiles.InFlight += s.InFlight
		view.Tiles.Queued += s.QueueDepth
		view.Tiles.Failed += s.Failures
		if s.Lock != nil {
			view.Tiles.Locked++
		}
		view.Apps = append(view.Apps, s)
	}
	gates, err := h.history.ListGateResultsFor(ctx, moving)
	if err != nil {
		return overviewView{}, fmt.Errorf("gates of in-flight deployments: %w", err)
	}
	for i := range view.Apps {
		if a := &view.Apps[i]; a.InFlight > 0 {
			a.Gate = currentGate(gates[a.Activity.ID])
		}
	}
	slices.SortStableFunc(view.Apps, func(a, b appSummary) int {
		return cmp.Or(cmp.Compare(a.urgency(), b.urgency()), strings.Compare(a.App.Name, b.App.Name))
	})
	return view, nil
}

func currentGate(gates []core.GateResult) *core.GateResult {
	if len(gates) == 0 {
		return nil
	}
	for _, phase := range core.GatePhases() {
		for i := range gates {
			if gates[i].Phase == phase && gates[i].Status == core.GatePending {
				return &gates[i]
			}
		}
	}
	return &gates[len(gates)-1]
}

func (h *Handler) waitReason(e core.QueueEntry, lock, freeze *core.Lock) *waitReason {
	held := e.Deployment.Kind != core.KindRollback
	switch {
	case held && freeze != nil && freeze.Kind == core.LockFreeze:
		return &waitReason{Text: "Held by the freeze"}
	case held && lock != nil && lock.Kind == core.LockFreeze:
		return &waitReason{Text: "Held by app lock"}
	case e.AvailableAt.After(h.now()):
		at := e.AvailableAt
		return &waitReason{Text: "Next attempt", At: &at}
	}
	return &waitReason{Text: "Waiting for a worker"}
}
