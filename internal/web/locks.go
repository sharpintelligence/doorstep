package web

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type lockForm struct {
	Reason    string
	ExpiresIn string
}

type blockRow struct {
	core.Block
	Configured bool
}

type freezeProgress struct {
	Elapsed int64
	Span    int64
}

type locksView struct {
	Global   *core.Lock
	Held     []core.QueueEntry
	Progress *freezeProgress
	Apps     []core.Lock
	Blocks   []blockRow
	Events   []core.LockEvent
	Form     lockForm
}

func (v locksView) status() string {
	var s string
	switch {
	case v.Global != nil && len(v.Apps) > 0:
		s = fmt.Sprintf("A global freeze and %s are stopping deploys.", plural(len(v.Apps), "app lock"))
	case v.Global != nil:
		s = "A global freeze is stopping deploys."
	case len(v.Apps) == 1:
		s = "1 app lock is stopping deploys."
	case len(v.Apps) > 1:
		s = fmt.Sprintf("%d app locks are stopping deploys.", len(v.Apps))
	default:
		s = "Nothing is stopping deploys."
	}
	switch n := len(v.Blocks); {
	case n == 1:
		s += " 1 version is blocked."
	case n > 1:
		s += fmt.Sprintf(" %d versions are blocked.", n)
	}
	return s
}

func (v locksView) HeldCount() string {
	return plural(len(v.Held), "queued deploy")
}

func newFreezeProgress(l *core.Lock, now time.Time) *freezeProgress {
	if l == nil || l.ExpiresAt == nil {
		return nil
	}
	span := l.ExpiresAt.Sub(l.CreatedAt)
	if span <= 0 {
		return nil
	}
	elapsed := min(max(now.Sub(l.CreatedAt), 0), span)
	return &freezeProgress{Elapsed: int64(elapsed / time.Second), Span: int64(span / time.Second)}
}

func (h *Handler) locksPage(w http.ResponseWriter, r *http.Request) {
	h.renderLocks(w, r, http.StatusOK, "", lockForm{})
}

func (h *Handler) renderLocks(w http.ResponseWriter, r *http.Request, status int, message string, form lockForm) {
	view, err := h.loadLocks(r.Context())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	view.Form = form
	p := h.newPage(r, "Locks and blocks", "locks", view)
	p.Error = message
	p.Status = view.status()
	p.setFreeze(view.Global)
	p.Live = "/locks"
	h.render(w, r, status, "locks", p)
}

func (h *Handler) loadLocks(ctx context.Context) (locksView, error) {
	var view locksView
	locks, err := h.locks.List(ctx)
	if err != nil {
		return locksView{}, fmt.Errorf("list locks: %w", err)
	}
	for _, l := range locks {
		if l.Global {
			view.Global = &l
			continue
		}
		view.Apps = append(view.Apps, l)
	}
	if view.Global != nil {
		view.Progress = newFreezeProgress(view.Global, h.now())
		entries, err := h.queue.Entries(ctx, "")
		if err != nil {
			return locksView{}, fmt.Errorf("queue: %w", err)
		}
		for _, e := range entries {
			if !e.InFlight() {
				view.Held = append(view.Held, e)
			}
		}
	}
	blocks, err := h.blockList.ListActiveBlocks(ctx)
	if err != nil {
		return locksView{}, fmt.Errorf("list blocks: %w", err)
	}
	for _, b := range blocks {
		app, ok := h.byName[b.Target.App]
		view.Blocks = append(view.Blocks, blockRow{Block: b, Configured: ok && app.Target == b.Target})
	}
	if view.Events, err = h.lockEvents.ListLockEvents(ctx, lockEventsMax); err != nil {
		return locksView{}, fmt.Errorf("list lock events: %w", err)
	}
	return view, nil
}
