package web

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

type appForm struct {
	CommitSHA      string
	Urgent         bool
	DeployReason   string
	RollbackReason string
	LockReason     string
	LockExpiresIn  string
	BlockRef       string
	BlockReason    string
}

type appView struct {
	App         App
	Current     *core.Deployment
	Queue       []core.QueueEntry
	History     []historyRow
	MoreSkipped bool
	Before      core.DeploymentID
	Next        core.DeploymentID
	Blocks      []core.Block
	Lock        *core.Lock
	GlobalLock  *core.Lock
	CanDeploy   bool
	Form        appForm
}

type historyRow struct {
	Deployment *core.Deployment
	Skipped    *core.TrackedCommit
}

func (v appView) NextURL() string {
	return "/apps/" + url.PathEscape(v.App.Name) + "?before=" + strconv.FormatInt(int64(v.Next), 10)
}

func (h *Handler) lookupApp(w http.ResponseWriter, r *http.Request) (App, bool) {
	app, ok := h.byName[r.PathValue("app")]
	if !ok {
		h.renderError(w, r, http.StatusNotFound, "Unknown app", "No app with this name is configured.")
	}
	return app, ok
}

func (h *Handler) appPage(w http.ResponseWriter, r *http.Request) {
	app, ok := h.lookupApp(w, r)
	if !ok {
		return
	}
	var before core.DeploymentID
	if raw := r.URL.Query().Get("before"); raw != "" {
		id, err := parseID(raw)
		if err != nil || id == math.MaxInt64 {
			h.renderError(w, r, http.StatusBadRequest, "Bad page", "The page cursor must be a deployment id.")
			return
		}
		before = id
	}
	h.renderApp(w, r, app, before, http.StatusOK, "", appForm{})
}

func (h *Handler) renderApp(w http.ResponseWriter, r *http.Request, app App, before core.DeploymentID, status int, message string, form appForm) {
	view, err := h.loadApp(r.Context(), app, before)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	view.Form = form
	p := h.newPage(r, app.Name, "apps", view)
	view.CanDeploy = h.deploys != nil && p.CanOperate()
	p.Content = view
	p.Error = message
	p.Live = "/apps/" + url.PathEscape(app.Name)
	if before > 0 {
		p.Live += "?before=" + strconv.FormatInt(int64(before), 10)
	}
	h.render(w, r, status, "app", p)
}

func (h *Handler) loadApp(ctx context.Context, app App, before core.DeploymentID) (appView, error) {
	view := appView{App: app, Before: before}
	var err error
	if view.Current, err = h.current(ctx, app.Target); err != nil {
		return appView{}, err
	}
	entries, err := h.queue.Entries(ctx, app.Name)
	if err != nil {
		return appView{}, fmt.Errorf("queue of %s: %w", app.Name, err)
	}
	for _, e := range entries {
		if e.Deployment.Target == app.Target {
			view.Queue = append(view.Queue, e)
		}
	}
	page, err := h.history.ListDeployments(ctx, store.DeploymentFilter{
		App: app.Target.App, Environment: app.Target.Environment, Before: before, Limit: historyLimit,
	})
	if err != nil {
		return appView{}, fmt.Errorf("history of %s: %w", app.Target, err)
	}
	view.Next = page.Next
	skipped, err := h.skippedCommits(ctx, app, before, page)
	if err != nil {
		return appView{}, err
	}
	view.History = interleave(page.Items, skipped)
	view.MoreSkipped = len(skipped) == store.MaxPageSize
	if view.Blocks, err = h.blocks.ListBlocks(ctx, app.Target); err != nil {
		return appView{}, fmt.Errorf("blocks of %s: %w", app.Target, err)
	}
	locks, err := h.readLocks(ctx)
	if err != nil {
		return appView{}, err
	}
	view.Lock, view.GlobalLock = locks.apps[app.Name], locks.global
	return view, nil
}

func (h *Handler) skippedCommits(ctx context.Context, app App, before core.DeploymentID, page store.DeploymentPage) ([]core.TrackedCommit, error) {
	filter := store.SkippedCommitFilter{
		Branch: core.FollowedBranch{Target: app.Target, Repository: app.Repository, Branch: app.Branch},
		Limit:  store.MaxPageSize,
	}
	if before > 0 {
		until, ok, err := h.cursorTime(ctx, app, before, page)
		if err != nil || !ok {
			return nil, err
		}
		filter.Until = until
	}
	if page.Next > 0 && len(page.Items) > 0 {
		filter.Since = page.Items[len(page.Items)-1].CreatedAt
	}
	if !filter.Since.IsZero() && !filter.Until.IsZero() && !filter.Since.Before(filter.Until) {
		return nil, nil
	}
	commits, err := h.skipped.ListSkippedCommits(ctx, filter)
	if err != nil {
		return nil, fmt.Errorf("skipped commits of %s: %w", app.Target, err)
	}
	return commits, nil
}

func (h *Handler) cursorTime(ctx context.Context, app App, before core.DeploymentID, page store.DeploymentPage) (time.Time, bool, error) {
	cursor, err := h.history.ListDeployments(ctx, store.DeploymentFilter{
		App: app.Target.App, Environment: app.Target.Environment, Before: before + 1, Limit: 1,
	})
	if err != nil {
		return time.Time{}, false, fmt.Errorf("history cursor of %s: %w", app.Target, err)
	}
	if len(cursor.Items) > 0 && cursor.Items[0].ID == before {
		return cursor.Items[0].CreatedAt, true, nil
	}
	if len(page.Items) > 0 {
		return page.Items[0].CreatedAt, true, nil
	}
	return time.Time{}, false, nil
}

func interleave(deployments []core.Deployment, skipped []core.TrackedCommit) []historyRow {
	rows := make([]historyRow, 0, len(deployments)+len(skipped))
	for i, j := 0, 0; i < len(deployments) || j < len(skipped); {
		if j < len(skipped) && (i == len(deployments) || skippedAt(skipped[j]).After(deployments[i].CreatedAt)) {
			rows = append(rows, historyRow{Skipped: &skipped[j]})
			j++
			continue
		}
		rows = append(rows, historyRow{Deployment: &deployments[i]})
		i++
	}
	return rows
}

func skippedAt(c core.TrackedCommit) time.Time {
	if c.SkippedAt == nil {
		return time.Time{}
	}
	return *c.SkippedAt
}

func parseID(raw string) (core.DeploymentID, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != raw {
		return 0, fmt.Errorf("invalid id %q", raw)
	}
	return core.DeploymentID(id), nil
}
