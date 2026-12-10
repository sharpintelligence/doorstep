package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

type appForm struct {
	CommitSHA      string
	Urgent         bool
	DeployReason   string
	RollbackTo     string
	RollbackToID   string
	RollbackReason string
	LockReason     string
	LockExpiresIn  string
	BlockRef       string
	BlockReason    string
	Failed         string
}

type nowStep struct {
	Name  string
	State string
	Class string
}

type inFlightView struct {
	Deployment core.Deployment
	Steps      []nowStep
	Phase      core.GatePhase
	Gates      []core.GateResult
}

func (v inFlightView) current() (int, nowStep) {
	for i, s := range v.Steps {
		if s.Class == "current" {
			return i + 1, s
		}
	}
	return 0, nowStep{}
}

func (v inFlightView) StepNumber() int {
	n, _ := v.current()
	return n
}

func (v inFlightView) StepName() string {
	_, s := v.current()
	return s.Name
}

type waitingEntry struct {
	core.QueueEntry
	Next int
}

type historyRow struct {
	Deployment  core.Deployment
	Skipped     []core.Deployment
	Running     bool
	CanRollBack bool
}

func (r historyRow) Folded() bool {
	return len(r.Skipped) > 1
}

func (r historyRow) FoldChip() chip {
	return newChip(strconv.Itoa(len(r.Skipped))+" skipped", stateLook(core.StateSkipped))
}

func (r historyRow) Oldest() core.Deployment {
	if len(r.Skipped) > 0 {
		return r.Skipped[len(r.Skipped)-1]
	}
	return r.Deployment
}

type rollbackOption struct {
	Deployment core.Deployment
	Selected   bool
	Chosen     bool
}

type appView struct {
	App         App
	Current     *core.Deployment
	replaced    *core.Deployment
	InFlight    *inFlightView
	Waiting     []waitingEntry
	History     []historyRow
	Before      core.DeploymentID
	Next        core.DeploymentID
	Blocks      []core.Block
	Lock        *core.Lock
	Rollback    []rollbackOption
	RollbackTo  core.DeploymentNumber
	CanDeploy   bool
	CanOperate  bool
	BlockedChip chip
	Form        appForm
	Pending     *pendingView
	freeze      *core.Lock
	lockCount   int
}

func (v appView) status() string {
	var parts []string
	if v.Current != nil {
		parts = append(parts, "Running "+v.Current.Number.Ref()+".")
	} else {
		parts = append(parts, "Nothing deployed yet.")
	}
	if v.InFlight != nil {
		parts = append(parts, fmt.Sprintf("%s is %s.", v.InFlight.Deployment.Number.Ref(), v.InFlight.Deployment.State))
	}
	if n := len(v.Waiting); n > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting.", n))
	}
	if v.Lock != nil {
		parts = append(parts, v.App.Name+" is locked.")
	}
	return strings.Join(parts, " ")
}

func (v appView) pageURL(before core.DeploymentID) string {
	u := "/apps/" + url.PathEscape(v.App.Name)
	if before > 0 {
		u += "?before=" + strconv.FormatInt(int64(before), 10)
	}
	return u
}

func (v appView) NextURL() string {
	return v.pageURL(v.Next)
}

func (v appView) RollbackURL(number core.DeploymentNumber) string {
	sep := "?"
	if v.Before > 0 {
		sep = "&"
	}
	return v.pageURL(v.Before) + sep + "rollback_to=" + strconv.FormatInt(int64(number), 10) + "#rollback"
}

func (v appView) Shown() string {
	if len(v.History) == 0 {
		return ""
	}
	return "Showing " + v.History[0].Deployment.Number.Ref() + " to " + v.History[len(v.History)-1].Oldest().Number.Ref()
}

func (v appView) RollbackOpen() bool {
	return v.RollbackTo > 0 || v.Form.RollbackReason != "" || v.Form.Failed == "rollback"
}

// HoldingBlocks are the app's blocks that still hold something back.
func (v appView) HoldingBlocks() []core.Block {
	return slices.DeleteFunc(slices.Clone(v.Blocks), core.Block.Retired)
}

// RetiredBlocks are the app's blocks a newer automatic deploy has moved past.
func (v appView) RetiredBlocks() []core.Block {
	return slices.DeleteFunc(slices.Clone(v.Blocks), func(b core.Block) bool { return !b.Retired() })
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
		if err != nil {
			h.renderError(w, r, http.StatusBadRequest, "Bad page", "The page cursor must be a deployment id.")
			return
		}
		before = id
	}
	q := r.URL.Query()
	h.renderApp(w, r, app, before, http.StatusOK, "", appForm{RollbackTo: q.Get("rollback_to"), RollbackToID: q.Get("rollback")})
}

func (h *Handler) renderApp(w http.ResponseWriter, r *http.Request, app App, before core.DeploymentID, status int, message string, form appForm) {
	view, err := h.loadApp(r.Context(), app, before)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if form.RollbackTo == "" && form.RollbackToID != "" {
		form.RollbackTo = h.numberOf(r.Context(), app, form.RollbackToID)
	}
	view.Form = form
	view.selectRollback(form.RollbackTo, r.Method == http.MethodPost)
	p := h.newPage(r, app.Name, "apps", view)
	view.CanOperate = p.CanOperate()
	view.CanDeploy = h.deploys != nil && view.CanOperate
	p.Content = view
	p.Error = message
	p.Crumbs = []crumb{{Text: "Apps", URL: "/"}, {Text: app.Name, Current: true}}
	p.Status = view.status()
	p.setLocks(view.freeze, view.lockCount)
	p.Live = view.pageURL(before)
	h.render(w, r, status, "app", p)
}

func (h *Handler) numberOf(ctx context.Context, app App, idRaw string) string {
	id, err := parseID(idRaw)
	if err != nil {
		return ""
	}
	d, err := h.history.GetDeployment(ctx, id)
	if err != nil || d.Target != app.Target {
		return ""
	}
	return strconv.FormatInt(int64(d.Number), 10)
}

func (h *Handler) loadApp(ctx context.Context, app App, before core.DeploymentID) (appView, error) {
	view := appView{App: app, Before: before, BlockedChip: newChip("blocked", look{roleLock, iconBan})}
	var err error
	if view.replaced, err = h.current(ctx, app.Target); err != nil {
		return appView{}, err
	}
	if view.Current, err = h.running(ctx, app.Target, view.replaced); err != nil {
		return appView{}, err
	}
	entries, err := h.queue.AppEntries(ctx, app.Name)
	if err != nil {
		return appView{}, fmt.Errorf("queue of %s: %w", app.Name, err)
	}
	for _, e := range entries {
		switch {
		case e.Deployment.Target != app.Target:
		case e.InFlight() && view.InFlight == nil:
			if view.InFlight, err = h.inFlight(ctx, e.Deployment); err != nil {
				return appView{}, err
			}
		default:
			view.Waiting = append(view.Waiting, waitingEntry{QueueEntry: e, Next: len(view.Waiting) + 1})
		}
	}
	page, err := h.history.ListDeployments(ctx, store.DeploymentFilter{
		App: app.Target.App, Environment: app.Target.Environment, Before: before, Limit: historyLimit,
	})
	if err != nil {
		return appView{}, fmt.Errorf("history of %s: %w", app.Target, err)
	}
	view.Next = page.Next
	if view.Blocks, err = h.blocks.ListBlocks(ctx, app.Target); err != nil {
		return appView{}, fmt.Errorf("blocks of %s: %w", app.Target, err)
	}
	view.History, view.Rollback = historyRows(page.Items, view.Current, view.replaced, view.Blocks, h.rollbacks.Eligible)
	locks, err := h.readLocks(ctx)
	if err != nil {
		return appView{}, err
	}
	view.Lock, view.freeze, view.lockCount = locks.apps[app.Name], locks.global, locks.count
	view.Pending = h.pending(ctx, app.Target)
	return view, nil
}

func (h *Handler) inFlight(ctx context.Context, d core.Deployment) (*inFlightView, error) {
	v := &inFlightView{Deployment: d, Steps: nowSteps(d.State)}
	v.Phase = map[core.State]core.GatePhase{core.StateResolving: core.GatePhaseBefore, core.StateStaging: core.GatePhaseStaging, core.StateVerifying: core.GatePhaseAfter}[d.State]
	if v.Phase == "" {
		return v, nil
	}
	history, err := h.history.GetDeploymentHistory(ctx, d.ID)
	if errors.Is(err, core.ErrNotFound) {
		return v, nil
	}
	if err != nil {
		return nil, fmt.Errorf("gates of deployment %d: %w", d.ID, err)
	}
	for _, g := range history.Gates {
		if g.Phase == v.Phase {
			v.Gates = append(v.Gates, g)
		}
	}
	return v, nil
}

var nowStepNames = []string{"queued", "before gates", "pinning", "syncing", "after gates", "done"}

func nowSteps(s core.State) []nowStep {
	current := map[core.State]int{
		core.StateResolving: 1, core.StateStaging: 2, core.StatePinning: 2, core.StateSyncing: 3, core.StateVerifying: 4,
	}[s]
	steps := make([]nowStep, len(nowStepNames))
	for i, name := range nowStepNames {
		step := nowStep{Name: name, State: "not reached", Class: "todo"}
		switch {
		case i < current:
			step.State, step.Class = "done", "done"
		case i == current:
			step.State, step.Class = "in progress", "current"
		}
		steps[i] = step
	}
	return steps
}

func (h *Handler) running(ctx context.Context, t core.Target, current *core.Deployment) (*core.Deployment, error) {
	if current == nil || !current.State.Active() {
		return current, nil
	}
	page, err := h.history.ListDeployments(ctx, store.DeploymentFilter{
		App: t.App, Environment: t.Environment, States: []core.State{core.StateSucceeded}, Limit: 1,
	})
	if err != nil {
		return nil, fmt.Errorf("running deployment of %s: %w", t, err)
	}
	if len(page.Items) == 0 {
		return nil, nil
	}
	return &page.Items[0], nil
}

func historyRows(items []core.Deployment, current, replaced *core.Deployment, blocks []core.Block, eligible func(*core.Deployment, core.Deployment, []core.Block) bool) ([]historyRow, []rollbackOption) {
	var rows []historyRow
	var options []rollbackOption
	for _, d := range items {
		if d.State == core.StateSkipped {
			if n := len(rows); n > 0 && rows[n-1].Skipped != nil {
				rows[n-1].Skipped = append(rows[n-1].Skipped, d)
				continue
			}
			rows = append(rows, historyRow{Deployment: d, Skipped: []core.Deployment{d}})
			continue
		}
		row := historyRow{Deployment: d, Running: current != nil && current.ID == d.ID}
		row.CanRollBack = eligible(replaced, d, blocks)
		if row.CanRollBack {
			options = append(options, rollbackOption{Deployment: d})
		}
		rows = append(rows, row)
	}
	return rows, options
}

func (v *appView) selectRollback(raw string, keep bool) {
	number, err := parseNumber(raw)
	if err != nil {
		return
	}
	for i := range v.Rollback {
		if v.Rollback[i].Deployment.Number == number {
			v.Rollback[i].Selected = true
			v.RollbackTo = number
			return
		}
	}
	if keep {
		v.Rollback = append(v.Rollback, rollbackOption{Deployment: core.Deployment{Target: v.App.Target, Number: number}, Selected: true, Chosen: true})
		v.RollbackTo = number
	}
}

func parseNumber(raw string) (core.DeploymentNumber, error) {
	id, err := parseID(raw)
	return core.DeploymentNumber(id), err
}

func parseID(raw string) (core.DeploymentID, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != raw {
		return 0, fmt.Errorf("invalid id %q", raw)
	}
	return core.DeploymentID(id), nil
}
