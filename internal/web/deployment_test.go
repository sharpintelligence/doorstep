package web

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

var stepPattern = regexp.MustCompile(`<li class="step step-(\w+)(?: step-\w+)?"`)

func at(offset time.Duration) time.Time {
	return testNow.Add(offset)
}

func transition(id int64, from, to core.State, offset time.Duration, message string) core.Event {
	return core.Event{ID: id, Type: core.EventTransition, From: from, To: to, Actor: "doorstep", Message: message, OccurredAt: at(offset)}
}

func passedGate(name string, phase core.GatePhase, started time.Duration, message string) core.GateResult {
	finished := at(started + time.Second)
	return core.GateResult{DeploymentID: 20, Name: name, Type: name, Phase: phase, Status: core.GatePassed, Message: message, StartedAt: at(started), FinishedAt: &finished}
}

func verifyingHistory() store.DeploymentHistory {
	d := deployment(20, core.StateVerifying)
	d.CreatedAt = at(-12 * time.Minute)
	started := at(-11*time.Minute - 26*time.Second)
	d.StartedAt = &started
	d.Digest, d.PreviousDigest, d.PinCommitSHA, d.GitOpsRepository, d.ArgoCDRevision = digestB, digestA, shaPin, "acme/homelab", shaPin
	healthy := at(-6*time.Minute - 40*time.Second)
	return store.DeploymentHistory{
		Deployment: d,
		Events: []core.Event{
			{ID: 1, Type: core.EventTransition, To: core.StateQueued, Actor: "octocat", Message: "queued from webhook", OccurredAt: d.CreatedAt},
			transition(2, core.StateQueued, core.StateResolving, -11*time.Minute-26*time.Second, "before gates passed"),
			transition(3, core.StateResolving, core.StatePinning, -11*time.Minute-22*time.Second, "resolved image"),
			transition(4, core.StatePinning, core.StateSyncing, -11*time.Minute-19*time.Second, "pinned in acme/homelab@"+shaPin),
			transition(5, core.StateSyncing, core.StateVerifying, -9*time.Minute-29*time.Second, "synced and healthy"),
		},
		Gates: []core.GateResult{
			passedGate("checks", core.GatePhaseBefore, -11*time.Minute-30*time.Second, "all 4 required checks succeeded"),
			passedGate("lock", core.GatePhaseBefore, -11*time.Minute-30*time.Second, "no lock covers blog"),
			passedGate("health", core.GatePhaseAfter, -9*time.Minute-29*time.Second, "synced and healthy"),
			{
				DeploymentID: 20, Name: "soak", Type: "soak", Phase: core.GatePhaseAfter, Status: core.GatePending,
				Message:   "soaking until " + healthy.Add(10*time.Minute).Format(time.RFC3339),
				Evidence:  json.RawMessage(`{"sync":"Synced","health":"Healthy","healthy_since":"` + healthy.Format(time.RFC3339) + `","soak":"10m0s","until":"` + healthy.Add(10*time.Minute).Format(time.RFC3339) + `"}`),
				StartedAt: at(-9*time.Minute - 28*time.Second),
				UpdatedAt: at(-3 * time.Second),
			},
			{
				DeploymentID: 20, Name: "p95 latency", Type: "prometheus", Phase: core.GatePhaseAfter, Status: core.GatePending,
				Message:   "2/4 samples passed; latest 0.182 (want < 0.5)",
				Evidence:  json.RawMessage(`{"server":"main","interval":"1m0s","success_threshold":4,"failure_threshold":3,"consecutive_successes":2,"consecutive_failures":0,"logs_url":"https://grafana.example/d/latency"}`),
				StartedAt: at(-7 * time.Minute),
			},
		},
	}
}

func failedHistory() store.DeploymentHistory {
	d := deployment(21, core.StateFailed)
	d.CreatedAt = at(-20 * time.Minute)
	finished := at(-5 * time.Minute)
	d.FinishedAt = &finished
	d.FailureReason = "argocd application blog degraded: back-off pulling image"
	return store.DeploymentHistory{
		Deployment: d,
		Events: []core.Event{
			{ID: 1, Type: core.EventTransition, To: core.StateQueued, Actor: "octocat", OccurredAt: d.CreatedAt},
			transition(2, core.StateQueued, core.StateResolving, -19*time.Minute, "before gates passed"),
			transition(3, core.StateResolving, core.StatePinning, -19*time.Minute+4*time.Second, "resolved"),
			transition(4, core.StatePinning, core.StateSyncing, -19*time.Minute+7*time.Second, "pinned"),
			transition(5, core.StateSyncing, core.StateFailed, -5*time.Minute, d.FailureReason),
		},
	}
}

func deploymentFakes() *fakes {
	f := newFakes()
	f.history.histories[20] = verifyingHistory()
	f.history.histories[21] = failedHistory()
	return f
}

func steps(t *testing.T, html string) []string {
	t.Helper()
	var out []string
	for _, m := range stepPattern.FindAllStringSubmatch(html, -1) {
		out = append(out, m[1])
	}
	if len(out) != len(stepLabels) {
		t.Fatalf("found %d steps, want %d:\n%s", len(out), len(stepLabels), html)
	}
	return out
}

func TestDeploymentPageShowsAfterGateProgress(t *testing.T) {
	t.Parallel()

	html := pageAs(t, deploymentFakes(), "/apps/blog/deployments/20", deployer)
	if got, want := strings.Join(steps(t, html), " "), "done done done done current todo"; got != want {
		t.Errorf("steps = %s, want %s", got, want)
	}
	for _, want := range []string{
		`<li class="step step-current step-run" aria-current="step">`,
		`<span class="step-time"><time datetime="2026-11-24T11:48:30Z">11:48:30</time> · 4s</span>`,
		`<span class="step-time">since <time datetime="2026-11-24T11:50:31Z">11:50:31</time></span>`,
		`<p id="status" class="status" aria-live="polite">Deployment #20 is verifying, waiting on soak and p95 latency.</p>`,
		`<h2 id="after-heading">After gates <span class="gate-summary">2 pending, 1 passed</span></h2>`,
		`<span class="gate-type">soak · 10m</span>`,
		`<progress max="600" value="400" aria-labelledby="after-progress-1">6m 40s of 10m healthy</progress>`,
		`<span id="after-progress-1">6m 40s of 10m healthy</span><span>passes about 12:03:20</span>`,
		`<span class="gate-type">prometheus · every 1m</span>`,
		`<progress max="4" value="2" aria-labelledby="after-progress-2">2 of 4 good samples in a row</progress>`,
		`<span>fails after 3 bad</span>`,
		`<a href="https://grafana.example/d/latency" rel="noopener noreferrer">logs_url</a>`,
		`<h2 id="before-heading">Before gates <span class="gate-summary">all 2 passed</span></h2>`,
		`<ul class="gate-passed"><li>` + chipHTML(roleOK, iconCheck, "passed") + ` <strong>checks</strong> <span class="gate-type">checks</span></li>`,
		`<aside class="deploy-side" aria-label="Deployment details">`,
		`<div><dt>Replaced digest</dt><dd><code>` + string(digestA) + `</code></dd></div>`,
		`action="/apps/blog/deployments/20/cancel"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Count(html, "<progress") != 2 {
		t.Errorf("found %d progress bars, want one each for soak and prometheus", strings.Count(html, "<progress"))
	}
	newest, oldest := strings.Index(html, "syncing → verifying"), strings.Index(html, "queued from webhook")
	if newest < 0 || oldest < newest {
		t.Errorf("timeline is not newest first: verifying at %d, queued at %d", newest, oldest)
	}
	_, live, found := strings.Cut(html, `<div id="live"`)
	if !found {
		t.Fatal("page has no live region")
	}
	if strings.Contains(live, " open>") || strings.Contains(live, `<details class="gate-rows"`) {
		t.Error("the before gates fold or an open disclosure in #live would stop the refresh")
	}
}

func TestDeploymentPageShowsWhereAFailedDeploymentStopped(t *testing.T) {
	t.Parallel()

	html := pageAs(t, deploymentFakes(), "/apps/blog/deployments/21", viewer)
	if got, want := strings.Join(steps(t, html), " "), "done done done stopped todo todo"; got != want {
		t.Errorf("steps = %s, want %s", got, want)
	}
	for _, want := range []string{
		`<li class="step step-stopped step-fail">`,
		`<use href="#icon-x"/></svg>Syncing<span class="visually-hidden">, failed here</span>`,
		`<span class="step-dot"></span>After gates<span class="visually-hidden">, not reached</span>`,
		`<time datetime="2026-11-24T11:41:07Z">11:41:07</time> · 13m 53s`,
		`<span class="step-time"><time datetime="2026-11-24T11:41:00Z">11:41:00</time> · 7s</span>`,
		`<p class="failure-callout"><strong>Failure:</strong> argocd application blog degraded: back-off pulling image</p>`,
		`<span class="timeline-dot dot-fail"></span>`,
		"No gate has run for this deployment.",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(html, "hx-get") || strings.Contains(html, "/cancel") {
		t.Error("a failed deployment keeps refreshing or offers to cancel")
	}
}

func TestDeploymentPageShowsGatesThatWereNotEvaluated(t *testing.T) {
	t.Parallel()

	f := deploymentFakes()
	h := verifyingHistory()
	finished := at(-time.Second)
	h.Deployment.State, h.Deployment.FinishedAt, h.Deployment.FailureReason = core.StateFailed, &finished, "after gates failed"
	h.Gates[3].Status, h.Gates[3].FinishedAt = core.GateNotEvaluated, &finished
	h.Gates[4].Status, h.Gates[4].FinishedAt = core.GateFailed, &finished
	f.history.histories[20] = h

	html := pageAs(t, f, "/apps/blog/deployments/20", viewer)
	for _, want := range []string{
		`<h2 id="after-heading">After gates <span class="gate-summary">1 failed, 1 not evaluated, 1 passed</span></h2>`,
		chipHTML(roleNeutral, iconBan, "not evaluated"),
		`<p class="gate-message">soaking until`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(html, "<progress") {
		t.Error("an ended deployment shows gate progress")
	}
}

func TestPhaseStepsWithoutGatesOrEvents(t *testing.T) {
	t.Parallel()

	succeeded := deployment(30, core.StateSucceeded)
	finished := at(0)
	succeeded.FinishedAt = &finished
	queued := deployment(31, core.StateQueued)
	waiting := core.GateResult{Name: "checks", Phase: core.GatePhaseBefore, Status: core.GatePending, StartedAt: at(-time.Minute)}
	cancelled := deployment(32, core.StateCancelled)
	cancelled.FinishedAt = &finished
	failed := deployment(33, core.StateFailed)
	failed.FinishedAt = &finished
	for _, tt := range []struct {
		name    string
		history store.DeploymentHistory
		want    []stepState
		notes   []string
		spoken  []string
		took    []string
	}{
		{
			name:    "succeeded with no gates",
			history: store.DeploymentHistory{Deployment: succeeded},
			want:    []stepState{stepDone, stepDone, stepDone, stepDone, stepDone, stepDone},
			notes:   []string{"", "no gates", "", "", "no gates", ""},
			spoken:  []string{"done", "done", "done", "done", "done", "done"},
			took:    []string{"1h", "", "", "", "", ""},
		},
		{
			name:    "queued behind a pending before gate",
			history: store.DeploymentHistory{Deployment: queued, Gates: []core.GateResult{waiting}},
			want:    []stepState{stepDone, stepCurrent, stepTodo, stepTodo, stepTodo, stepTodo},
			notes:   make([]string, 6),
			spoken:  []string{"done", "current step", "not reached", "not reached", "not reached", "not reached"},
			took:    []string{"59m", "", "", "", "", ""},
		},
		{
			name: "cancelled while pinning",
			history: store.DeploymentHistory{Deployment: cancelled, Events: []core.Event{
				transition(1, core.StateQueued, core.StateResolving, -time.Hour, ""),
				transition(2, core.StateResolving, core.StatePinning, -time.Hour, ""),
				transition(3, core.StatePinning, core.StateCancelled, 0, ""),
			}},
			want:   []stepState{stepDone, stepDone, stepStopped, stepTodo, stepTodo, stepTodo},
			notes:  []string{"", "no gates", "", "", "", ""},
			spoken: []string{"done", "done", "cancelled here", "not reached", "not reached", "not reached"},
			took:   []string{"0s", "", "1h", "", "", ""},
		},
		{
			name: "failed with the terminal event truncated",
			history: store.DeploymentHistory{Deployment: failed, EventsTruncated: true, Events: []core.Event{
				transition(1, core.StatePinning, core.StateSyncing, -time.Hour, ""),
				transition(2, core.StateSyncing, core.StateSyncing, -time.Hour, ""),
			}},
			want:   []stepState{stepDone, stepUnknown, stepUnknown, stepDone, stepUnknown, stepStopped},
			notes:  []string{"", "not known", "not known", "", "not known", ""},
			spoken: []string{"done", "not known", "not known", "done", "not known", "failed; the step it stopped in is not shown"},
			took:   []string{"0s", "", "", "1h", "", ""},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := phaseSteps(tt.history)
			for i, s := range got {
				if s.State != tt.want[i] || s.Note != tt.notes[i] || s.Spoken != tt.spoken[i] || s.Took != tt.took[i] {
					t.Errorf("step %s = %s %q %q %q, want %s %q %q %q", s.Label, s.State, s.Note, s.Spoken, s.Took, tt.want[i], tt.notes[i], tt.spoken[i], tt.took[i])
				}
			}
		})
	}
}

func TestGateCardProgress(t *testing.T) {
	t.Parallel()

	soakAt := func(status core.GateStatus, health string, since, evaluated time.Time, until string) core.GateResult {
		evidence := `{"sync":"Synced","health":"` + health + `","healthy_since":"` + since.Format(time.RFC3339) + `","soak":"5m0s","until":"` + until + `"}`
		return core.GateResult{Type: "soak", Status: status, Evidence: json.RawMessage(evidence), UpdatedAt: evaluated}
	}
	soak := func(status core.GateStatus, since time.Time) core.GateResult {
		return soakAt(status, "Healthy", since, testNow, "")
	}
	prometheus := func(status core.GateStatus, evidence string) core.GateResult {
		return core.GateResult{Type: "prometheus", Status: status, Evidence: json.RawMessage(evidence)}
	}
	for _, tt := range []struct {
		name   string
		result core.GateResult
		detail string
		want   *gateProgress
	}{
		{"soak over its time is capped", soak(core.GatePending, at(-time.Hour)), "5m", &gateProgress{Value: 300, Max: 300, Text: "5m of 5m healthy", End: "passes about 11:05:00"}},
		{"soak with a future start shows none elapsed", soak(core.GatePending, at(time.Minute)), "5m", &gateProgress{Value: 0, Max: 300, Text: "0s of 5m healthy", End: "passes about 12:06:00"}},
		{"soak stops one poll after a stale evaluation", soakAt(core.GatePending, "Healthy", at(-4*time.Minute), at(-3*time.Minute), ""), "5m", &gateProgress{Value: 70, Max: 300, Text: "1m 10s of 5m healthy", End: "passes about 12:01:00"}},
		{"soak does not advance after an unhealthy evaluation", soakAt(core.GatePending, "Progressing", at(-4*time.Minute), at(-time.Minute), ""), "5m", &gateProgress{Value: 180, Max: 300, Text: "3m of 5m healthy"}},
		{"soak stops at the recorded end", soakAt(core.GatePending, "Healthy", at(-4*time.Minute), testNow, at(-3*time.Minute).Format(time.RFC3339)), "5m", &gateProgress{Value: 60, Max: 300, Text: "1m of 5m healthy", End: "passes about 11:57:00"}},
		{"passed soak has no bar", soak(core.GatePassed, at(-time.Hour)), "5m", nil},
		{"soak not yet healthy has no bar", core.GateResult{Type: "soak", Status: core.GatePending, Evidence: json.RawMessage(`{"soak":"5m0s"}`)}, "5m", nil},
		{"soak without a duration shows nothing", core.GateResult{Type: "soak", Status: core.GatePending, Evidence: json.RawMessage(`{"soak":"0s"}`)}, "", nil},
		{"prometheus counting successes", prometheus(core.GatePending, `{"interval":"1m0s","success_threshold":4,"failure_threshold":3,"consecutive_successes":2}`), "every 1m", &gateProgress{Value: 2, Max: 4, Text: "2 of 4 good samples in a row", End: "fails after 3 bad"}},
		{"prometheus counting failures", prometheus(core.GatePending, `{"success_threshold":3,"failure_threshold":2,"consecutive_failures":1}`), "", &gateProgress{Value: 0, Max: 3, Text: "0 of 3 good samples in a row", End: "1 of 2 bad samples before it fails"}},
		{"prometheus without a failure threshold", prometheus(core.GatePending, `{"success_threshold":3,"consecutive_successes":5}`), "", &gateProgress{Value: 3, Max: 3, Text: "3 of 3 good samples in a row"}},
		{"passed prometheus has no bar", prometheus(core.GatePassed, `{"interval":"30s","success_threshold":3}`), "every 30s", nil},
		{"prometheus without thresholds has no bar", prometheus(core.GatePending, `not json`), "", nil},
		{"other gates have no bar", core.GateResult{Type: "external", Status: core.GatePending}, "", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			card := newGateCard(tt.result, testNow)
			if card.Detail != tt.detail {
				t.Errorf("detail = %q, want %q", card.Detail, tt.detail)
			}
			got := card.Progress
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Errorf("progress = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSpan(t *testing.T) {
	t.Parallel()

	for d, want := range map[time.Duration]string{
		0:                                  "0s",
		400 * time.Millisecond:             "0s",
		90 * time.Second:                   "1m 30s",
		10 * time.Minute:                   "10m",
		time.Hour + 2*time.Second:          "1h 2s",
		2*time.Hour + 500*time.Millisecond: "2h 1s",
	} {
		if got := span(d); got != want {
			t.Errorf("span(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestDeploymentPageShowsStagingGates(t *testing.T) {
	t.Parallel()

	d := deployment(22, core.StateStaging)
	d.CreatedAt = at(-10 * time.Minute)
	started := at(-5 * time.Minute)
	f := newFakes()
	f.history.histories[22] = store.DeploymentHistory{
		Deployment: d,
		Events: []core.Event{
			{ID: 1, Type: core.EventTransition, To: core.StateQueued, Actor: "octocat", OccurredAt: d.CreatedAt},
			transition(2, core.StateQueued, core.StateResolving, -9*time.Minute, "before gates passed"),
			transition(3, core.StateResolving, core.StateStaging, -8*time.Minute, "resolved"),
		},
		Gates: []core.GateResult{
			{DeploymentID: 22, Name: "staging-health", Type: "health", Phase: core.GatePhaseStaging, Status: core.GatePending, Message: "waiting for the staging Application", StartedAt: started, UpdatedAt: started},
		},
	}

	html := pageAs(t, f, "/apps/blog/deployments/22", deployer)
	for _, want := range []string{`<h2 id="staging-heading">Staging gates`, "staging-health"} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(html, "No gate has run") {
		t.Error("page says no gate ran while a staging gate is pending")
	}
}

func TestDeploymentPageListsEveryImage(t *testing.T) {
	t.Parallel()

	f := deploymentFakes()
	h := f.history.histories[21]
	older := strings.Repeat("9", 40)
	h.Deployment.Images = core.ImageSet{
		{Repository: "ghcr.io/acme/api", Tag: older, Digest: core.Digest("sha256:" + strings.Repeat("a", 64))},
		{Repository: "ghcr.io/acme/web", Tag: h.Deployment.Commit.SHA, Digest: core.Digest("sha256:" + strings.Repeat("b", 64))},
	}
	h.Deployment.Digest = h.Deployment.Images.Digest()
	f.history.histories[21] = h
	html := pageAs(t, f, "/apps/blog/deployments/21", viewer)
	for _, i := range h.Deployment.Images {
		if !strings.Contains(html, i.Reference()) {
			t.Errorf("page lacks %s", i.Reference())
		}
	}
	if !strings.Contains(html, "built from") || !strings.Contains(html, older) || !strings.Contains(html, "Digest of the set") {
		t.Errorf("page does not say which commit an unchanged image was built from")
	}
}
