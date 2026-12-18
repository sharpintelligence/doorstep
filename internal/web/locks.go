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

const locksPath = "/locks"

type locksForm struct {
	Failed      string
	Global      lockForm
	LockApp     string
	AppLock     lockForm
	BlockApp    string
	BlockRef    string
	BlockReason string
}

func (f locksForm) AppOpen() bool {
	return f.Failed == "lock" || f.Failed == "block" || f.LockApp != "" || f.AppLock != (lockForm{}) || f.BlockApp != "" || f.BlockRef != "" || f.BlockReason != ""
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
	Global       *core.Lock
	Held         []core.QueueEntry
	HeldTotal    int
	Progress     *freezeProgress
	Apps         []core.Lock
	Blocks       []blockRow
	BlocksTotal  int
	Retired      []blockRow
	RetiredTotal int
	lockCount    int
	Events       []core.LockEvent
	Form         locksForm
	Choices      []App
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
	switch n := v.BlocksTotal; {
	case n == 1:
		s += " 1 version is blocked."
	case n > 1:
		s += fmt.Sprintf(" %d versions are blocked.", n)
	}
	return s
}

func (v locksView) HeldCount() string {
	return plural(v.HeldTotal, "queued deploy")
}

func (v locksView) MoreHeld() int {
	return v.HeldTotal - len(v.Held)
}

func heldByFreeze(e core.QueueEntry, now time.Time) bool {
	return !e.InFlight() && e.Deployment.State == core.StateQueued && e.Deployment.Kind != core.KindRollback && !e.AvailableAt.After(now)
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
	h.renderLocks(w, r, http.StatusOK, "", locksForm{})
}

func (h *Handler) renderLocks(w http.ResponseWriter, r *http.Request, status int, message string, form locksForm) {
	view, err := h.loadLocks(r.Context())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	view.Form = form
	view.Choices = h.apps
	p := h.newPage(r, "Locks and blocks", "locks", view)
	p.Error = message
	p.Status = view.status()
	p.setLocks(view.Global, view.lockCount)
	p.setBlocks(view.BlocksTotal)
	p.Live = "/locks"
	h.render(w, r, status, "locks", p)
}

func (h *Handler) loadLocks(ctx context.Context) (locksView, error) {
	var view locksView
	locks, err := h.locks.List(ctx)
	if err != nil {
		return locksView{}, fmt.Errorf("list locks: %w", err)
	}
	view.lockCount = len(locks)
	for _, l := range locks {
		if l.Global {
			view.Global = &l
			continue
		}
		view.Apps = append(view.Apps, l)
	}
	if view.Global != nil {
		now := h.now()
		view.Progress = newFreezeProgress(view.Global, now)
		entries, err := h.queue.Entries(ctx, "")
		if err != nil {
			return locksView{}, fmt.Errorf("queue: %w", err)
		}
		for _, e := range entries {
			if !heldByFreeze(e, now) {
				continue
			}
			view.HeldTotal++
			if len(view.Held) < heldMax {
				view.Held = append(view.Held, e)
			}
		}
	}
	blocks, err := h.blockList.ListActiveBlocks(ctx, blocksMax)
	if err != nil {
		return locksView{}, fmt.Errorf("list blocks: %w", err)
	}
	view.BlocksTotal = blocks.Total - blocks.Retired
	view.RetiredTotal = blocks.Retired
	for _, b := range blocks.Items {
		app, ok := h.byName[b.Target.App]
		row := blockRow{Block: b, Configured: ok && app.Target == b.Target}
		if b.Retired() {
			view.Retired = append(view.Retired, row)
		} else {
			view.Blocks = append(view.Blocks, row)
		}
	}
	if view.Events, err = h.lockEvents.ListLockEvents(ctx, lockEventsMax); err != nil {
		return locksView{}, fmt.Errorf("list lock events: %w", err)
	}
	return view, nil
}
