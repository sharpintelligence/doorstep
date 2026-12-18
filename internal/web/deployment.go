package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/auth"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/promote"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const (
	clockLayout             = "15:04:05"
	gateEvaluationAllowance = 10 * time.Second
	healthHealthy           = "Healthy"
	syncSynced              = "Synced"
)

type stepState string

const (
	stepDone    stepState = "done"
	stepCurrent stepState = "current"
	stepStopped stepState = "stopped"
	stepTodo    stepState = "todo"
	stepUnknown stepState = "unknown"
)

const (
	stepQueued = iota
	stepBefore
	stepPinning
	stepSyncing
	stepAfter
	stepFinished
)

var stepLabels = []string{"Queued", "Before gates", "Pinning", "Syncing", "After gates", "Done"}

type clock struct {
	ISO  string
	Text string
}

type phaseStep struct {
	Label  string
	State  stepState
	Role   role
	Icon   icon
	At     *clock
	Took   string
	Note   string
	Spoken string
}

type gateProgress struct {
	Value int64
	Max   int64
	Text  string
	End   string
}

type gateCard struct {
	core.GateResult
	Detail   string
	Started  clock
	Finished *clock
	Progress *gateProgress
}

type gateGroup struct {
	Phase     core.GatePhase
	Cards     []gateCard
	Summary   string
	Collapsed bool
}

type timelineEvent struct {
	core.Event
	At    clock
	Tone  role
	Retry bool
}

type deploymentView struct {
	store.DeploymentHistory
	App          App
	Configured   bool
	Steps        []phaseStep
	Before       *gateGroup
	Staging      *gateGroup
	After        *gateGroup
	Attempts     []attemptView
	Timeline     []timelineEvent
	CanCancel    bool
	CancelReason string
	WaitingFor   *core.QueueWait
	PullRequest  *promote.PullRequest
	Pending      *pendingView
}

func (v deploymentView) status() string {
	d := v.Deployment
	switch {
	case d.State == core.StateSucceeded || d.State == core.StateFailed:
		return fmt.Sprintf("Deployment %s %s.", d.Number.Ref(), d.State)
	case d.State.Terminal():
		return fmt.Sprintf("Deployment %s was %s.", d.Number.Ref(), d.State)
	}
	group := v.Before
	if d.State == core.StateVerifying {
		group = v.After
	}
	if waiting := pendingNames(group); len(waiting) > 0 && (d.State == core.StateQueued || d.State == core.StateVerifying) {
		return fmt.Sprintf("Deployment %s is %s, waiting on %s.", d.Number.Ref(), d.State, joinNames(waiting))
	}
	return fmt.Sprintf("Deployment %s is %s.", d.Number.Ref(), d.State)
}

func pendingNames(g *gateGroup) []string {
	if g == nil {
		return nil
	}
	var names []string
	for _, c := range g.Cards {
		if c.Status == core.GatePending {
			names = append(names, c.Name)
		}
	}
	return names
}

func joinNames(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

func (h *Handler) deploymentPage(w http.ResponseWriter, r *http.Request) {
	d, ok := h.lookupDeployment(w, r)
	if !ok {
		return
	}
	h.renderDeployment(w, r, d.ID, http.StatusOK, "", "")
}

func (h *Handler) lookupDeployment(w http.ResponseWriter, r *http.Request) (core.Deployment, bool) {
	name := r.PathValue("app")
	number, err := parseNumber(r.PathValue("number"))
	if err != nil {
		h.renderError(w, r, http.StatusNotFound, "Unknown deployment", "Deployment numbers are positive whole numbers.")
		return core.Deployment{}, false
	}
	target := core.AppTarget(name)
	if app, ok := h.byName[name]; ok {
		target = app.Target
	}
	d, err := h.history.GetDeploymentByNumber(r.Context(), target, number)
	if errors.Is(err, core.ErrNotFound) {
		h.renderError(w, r, http.StatusNotFound, "Unknown deployment", name+" has no deployment "+number.Ref()+".")
		return core.Deployment{}, false
	}
	if err != nil {
		h.internalError(w, r, err)
		return core.Deployment{}, false
	}
	return d, true
}

func (h *Handler) deploymentRedirect(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		h.renderError(w, r, http.StatusNotFound, "Unknown deployment", "Deployment ids are positive whole numbers.")
		return
	}
	d, err := h.history.GetDeployment(r.Context(), id)
	if errors.Is(err, core.ErrNotFound) {
		h.renderError(w, r, http.StatusNotFound, "Unknown deployment", fmt.Sprintf("No deployment has id %d.", id))
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	w.Header().Set("Location", auth.SafeReturnPath(d.Path()))
	w.WriteHeader(http.StatusMovedPermanently)
}

func (h *Handler) renderDeployment(w http.ResponseWriter, r *http.Request, id core.DeploymentID, status int, message, reason string) {
	history, err := h.history.GetDeploymentHistory(r.Context(), id)
	if errors.Is(err, core.ErrNotFound) {
		h.renderError(w, r, http.StatusNotFound, "Unknown deployment", "The deployment does not exist.")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	d := history.Deployment
	now := h.now()
	view := deploymentView{DeploymentHistory: history, CancelReason: reason}
	view.App, view.Configured = h.byName[d.Target.App]
	view.Configured = view.Configured && view.App.Target == d.Target
	view.Before = newGateGroup(core.GatePhaseBefore, history.Gates, now)
	view.Staging = newGateGroup(core.GatePhaseStaging, history.Gates, now)
	view.After = newGateGroup(core.GatePhaseAfter, history.Gates, now)
	view.Steps = phaseSteps(history)
	view.Attempts = attemptsFrom(history.Events)
	view.WaitingFor = h.queue.DeploymentWait(r.Context(), d)
	view.Timeline = timelineFrom(history.Events)
	if view.Configured && view.App.Promoted {
		view.PullRequest = h.mergedPullRequest(r.Context(), d)
		view.Pending = h.pendingFor(r.Context(), d)
	}
	p := h.newPage(r, "Deployment "+d.Number.Ref()+" of "+d.Target.App, "apps", nil)
	view.CanCancel = h.deploys != nil && p.CanOperate() && !d.State.Terminal()
	p.Content = view
	p.Error = message
	p.Crumbs = []crumb{{Text: "Apps", URL: "/"}, {Text: d.Target.App}, {Text: d.Target.Environment}}
	if view.Configured {
		p.Crumbs[1].URL = "/apps/" + url.PathEscape(d.Target.App)
	}
	p.Status = view.status()
	if !d.State.Terminal() {
		p.Live = d.Path()
	}
	h.render(w, r, status, "deployment", p)
}

func clockOf(t time.Time) clock {
	return clock{ISO: t.UTC().Format(time.RFC3339), Text: t.UTC().Format(clockLayout)}
}

func clockPtr(t *time.Time) *clock {
	if t == nil || t.IsZero() {
		return nil
	}
	c := clockOf(*t)
	return &c
}

func span(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Second {
		return "0s"
	}
	var parts []string
	for _, unit := range []struct {
		size time.Duration
		name string
	}{{time.Hour, "h"}, {time.Minute, "m"}, {time.Second, "s"}} {
		if n := d / unit.size; n > 0 {
			parts = append(parts, strconv.FormatInt(int64(n), 10)+unit.name)
			d -= n * unit.size
		}
	}
	return strings.Join(parts, " ")
}

func newGateGroup(phase core.GatePhase, results []core.GateResult, now time.Time) *gateGroup {
	g := gateGroup{Phase: phase}
	counts := map[core.GateStatus]int{}
	for _, r := range results {
		if r.Phase != phase {
			continue
		}
		counts[r.Status]++
		g.Cards = append(g.Cards, newGateCard(r, now))
	}
	if len(g.Cards) == 0 {
		return nil
	}
	settled := counts[core.GatePassed] + counts[core.GateSkipped]
	g.Collapsed = phase == core.GatePhaseBefore && settled == len(g.Cards)
	if counts[core.GatePassed] == len(g.Cards) {
		g.Summary = "all " + strconv.Itoa(len(g.Cards)) + " passed"
		if len(g.Cards) == 1 {
			g.Summary = "passed"
		}
		return &g
	}
	var parts []string
	for _, s := range []core.GateStatus{core.GateFailed, core.GatePending, core.GateNotEvaluated, core.GatePassed, core.GateSkipped} {
		if n := counts[s]; n > 0 {
			parts = append(parts, strconv.Itoa(n)+" "+gateWord(s))
		}
	}
	g.Summary = strings.Join(parts, ", ")
	return &g
}

func newGateCard(r core.GateResult, now time.Time) gateCard {
	c := gateCard{GateResult: r, Started: clockOf(r.StartedAt), Finished: clockPtr(r.FinishedAt)}
	switch r.Type {
	case "soak":
		c.Detail, c.Progress = soakProgress(r, now)
	case "prometheus":
		c.Detail, c.Progress = prometheusProgress(r)
	}
	return c
}

func soakProgress(r core.GateResult, now time.Time) (string, *gateProgress) {
	var ev struct {
		Sync         string `json:"sync"`
		Health       string `json:"health"`
		HealthySince string `json:"healthy_since"`
		Soak         string `json:"soak"`
		Until        string `json:"until"`
	}
	_ = json.Unmarshal(r.Evidence, &ev)
	total, err := time.ParseDuration(ev.Soak)
	if err != nil || total <= 0 {
		return "", nil
	}
	since, err := time.Parse(time.RFC3339, ev.HealthySince)
	if r.Status != core.GatePending || err != nil {
		return span(total), nil
	}
	end := since.Add(total)
	if until, err := time.Parse(time.RFC3339, ev.Until); err == nil && until.Before(end) {
		end = until
	}
	healthy := ev.Health == healthHealthy && ev.Sync == syncSynced
	reached := r.UpdatedAt
	if healthy {
		reached = earliest(now, r.UpdatedAt.Add(gateEvaluationAllowance))
	}
	elapsed := min(max(earliest(reached, end).Sub(since), 0), total)
	p := &gateProgress{
		Value: int64(elapsed / time.Second),
		Max:   int64(total / time.Second),
		Text:  span(elapsed) + " of " + span(total) + " healthy",
	}
	if healthy {
		p.End = "passes about " + end.UTC().Format(clockLayout)
	}
	return span(total), p
}

func prometheusProgress(r core.GateResult) (string, *gateProgress) {
	var ev struct {
		Interval             string `json:"interval"`
		SuccessThreshold     int    `json:"success_threshold"`
		FailureThreshold     int    `json:"failure_threshold"`
		ConsecutiveSuccesses int    `json:"consecutive_successes"`
		ConsecutiveFailures  int    `json:"consecutive_failures"`
	}
	_ = json.Unmarshal(r.Evidence, &ev)
	var detail string
	if interval, err := time.ParseDuration(ev.Interval); err == nil && interval > 0 {
		detail = "every " + span(interval)
	}
	if r.Status != core.GatePending || ev.SuccessThreshold <= 0 {
		return detail, nil
	}
	good := min(max(ev.ConsecutiveSuccesses, 0), ev.SuccessThreshold)
	p := &gateProgress{
		Value: int64(good),
		Max:   int64(ev.SuccessThreshold),
		Text:  fmt.Sprintf("%d of %d good samples in a row", good, ev.SuccessThreshold),
	}
	switch {
	case ev.FailureThreshold <= 0:
	case ev.ConsecutiveFailures > 0:
		p.End = fmt.Sprintf("%d of %d bad samples before it fails", ev.ConsecutiveFailures, ev.FailureThreshold)
	default:
		p.End = fmt.Sprintf("fails after %d bad", ev.FailureThreshold)
	}
	return detail, p
}

func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func stepOf(s core.State, hasBefore bool) int {
	switch s {
	case core.StateQueued:
		if hasBefore {
			return stepBefore
		}
		return stepQueued
	case core.StateResolving, core.StateStaging, core.StatePinning:
		return stepPinning
	case core.StateSyncing:
		return stepSyncing
	case core.StateVerifying:
		return stepAfter
	case core.StateSucceeded:
		return stepFinished
	case core.StateFailed, core.StateCancelled, core.StateSuperseded, core.StateSkipped:
	}
	return -1
}

func phaseSteps(h store.DeploymentHistory) []phaseStep {
	d := h.Deployment
	starts, hasGates, stoppedFrom := stepStarts(h)
	current := stepOf(d.State, hasGates[core.GatePhaseBefore])
	stopped := d.State.Terminal() && d.State != core.StateSucceeded
	if stopped {
		current = stepOf(stoppedFrom, hasGates[core.GatePhaseBefore])
		if d.State == core.StateSkipped {
			current = stepQueued
		}
	}
	unknownStop := stopped && current < 0
	if unknownStop {
		starts[stepFinished] = d.FinishedAt
	}

	steps := make([]phaseStep, len(stepLabels))
	for i, label := range stepLabels {
		s := phaseStep{Label: label, State: stepTodo, Spoken: "not reached"}
		switch {
		case unknownStop && i == stepFinished:
			l := stateLook(d.State)
			s.State, s.Role, s.Icon, s.Spoken = stepStopped, l.role, l.icon, string(d.State)+"; the step it stopped in is not shown"
		case unknownStop && starts[i] != nil:
			s.State, s.Role, s.Icon, s.Spoken = stepDone, roleOK, iconCheck, "done"
		case unknownStop:
			s.State, s.Spoken, s.Note = stepUnknown, "not known", "not known"
		case i < current || (i == current && d.State == core.StateSucceeded):
			s.State, s.Role, s.Icon, s.Spoken = stepDone, roleOK, iconCheck, "done"
		case i == current && stopped:
			l := stateLook(d.State)
			s.State, s.Role, s.Icon, s.Spoken = stepStopped, l.role, l.icon, string(d.State)+" here"
		case i == current:
			s.State, s.Role, s.Icon, s.Spoken = stepCurrent, roleRun, iconArc, "current step"
		}
		timeStep(&s, i, starts, d.FinishedAt)
		gateless := (i == stepBefore && !hasGates[core.GatePhaseBefore]) || (i == stepAfter && !hasGates[core.GatePhaseAfter])
		if s.State == stepDone && s.At == nil && gateless {
			s.Note = "no gates"
		}
		steps[i] = s
	}
	return steps
}

func stepStarts(h store.DeploymentHistory) ([]*time.Time, map[core.GatePhase]bool, core.State) {
	d := h.Deployment
	starts := make([]*time.Time, len(stepLabels))
	starts[stepQueued] = &d.CreatedAt
	hasGates := map[core.GatePhase]bool{}
	for i := range h.Gates {
		g := &h.Gates[i]
		hasGates[g.Phase] = true
		if g.Phase == core.GatePhaseBefore && (starts[stepBefore] == nil || g.StartedAt.Before(*starts[stepBefore])) {
			starts[stepBefore] = &g.StartedAt
		}
	}
	stoppedFrom := core.State("")
	for i := range h.Events {
		e := &h.Events[i]
		if e.Type != core.EventTransition || e.From == e.To {
			continue
		}
		if e.To.Terminal() && e.To != core.StateSucceeded {
			stoppedFrom = e.From
			continue
		}
		if step := stepOf(e.To, false); step > stepQueued && starts[step] == nil {
			starts[step] = &e.OccurredAt
		}
	}
	if d.State == core.StateSucceeded {
		starts[stepFinished] = d.FinishedAt
	}
	return starts, hasGates, stoppedFrom
}

func timeStep(s *phaseStep, i int, starts []*time.Time, finished *time.Time) {
	if s.State != stepTodo && s.State != stepUnknown {
		s.At = clockPtr(starts[i])
	}
	switch {
	case s.State == stepDone && i < stepFinished:
		if next := nextStart(starts, i); next != nil && s.At != nil {
			s.Took = span(next.Sub(*starts[i]))
		}
	case s.State == stepStopped && i < stepFinished && s.At != nil && finished != nil:
		s.Took = span(finished.Sub(*starts[i]))
	}
}

func nextStart(starts []*time.Time, i int) *time.Time {
	for _, t := range starts[i+1:] {
		if t != nil {
			return t
		}
	}
	return nil
}

func timelineFrom(events []core.Event) []timelineEvent {
	out := make([]timelineEvent, 0, len(events))
	for _, e := range events {
		out = append(out, timelineEvent{Event: e, At: clockOf(e.OccurredAt), Tone: eventTone(e), Retry: isRetryEvent(e)})
	}
	slices.Reverse(out)
	return out
}

func eventTone(e core.Event) role {
	switch {
	case isRetryEvent(e):
		return roleWait
	case e.Type != core.EventTransition:
		return roleNeutral
	}
	if e.To == core.StateQueued {
		return roleWait
	}
	return stateLook(e.To).role
}
