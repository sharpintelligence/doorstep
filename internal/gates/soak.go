package gates

import (
	"context"
	"fmt"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
)

type soakGate struct {
	ref      applicationRef
	reader   ApplicationReader
	now      func() time.Time
	grace    time.Duration
	duration time.Duration
}

type soakEvidence struct {
	appEvidence
	HealthySince string `json:"healthy_since,omitempty"`
	Soak         string `json:"soak"`
	Until        string `json:"until,omitempty"`
}

func (b Builtins) newSoak(app config.App, gate config.Gate) (Gate, error) {
	if gate.Duration <= 0 {
		return nil, fmt.Errorf("soak gate %s needs a positive duration", gate.Name)
	}
	return soakGate{ref: applicationOf(app), reader: b.Applications, now: b.Now, grace: b.DegradedGrace, duration: gate.Duration.Std()}, nil
}

func (g soakGate) Evaluate(ctx context.Context, req Request) (Evaluation, error) {
	previous := pendingState[soakEvidence](req.Previous)
	ref := g.ref.forRequest(req)
	o, err := observe(ctx, g.reader, ref)
	if err != nil {
		return Evaluation{}, err
	}
	now := g.now()
	ev := soakEvidence{appEvidence: o.evidence(ref), Soak: g.duration.String()}
	o.carry(&ev.appEvidence, previous.appEvidence, now)
	healthySince, soaking := parseTimestamp(previous.HealthySince)
	if soaking && (healthySince.After(now) || o.condition == appDegraded || o.condition == appUnreachable) {
		soaking = false
	}
	progress := ""
	if !soaking && o.condition == appReady {
		healthySince, soaking = now, true
		progress = "soak started"
	}
	if soaking {
		ev.HealthySince = timestamp(healthySince)
		ev.Until = timestamp(healthySince.Add(g.duration))
	}

	status := core.GatePending
	message := o.message
	switch o.condition {
	case appReady:
		if now.Sub(healthySince) >= g.duration {
			status = core.GatePassed
			message = fmt.Sprintf("healthy for the %s soak", g.duration)
		} else {
			message = "soaking until " + ev.Until
		}
	case appDegraded:
		verdict := judgeDegraded(previous.DegradedSince, now, g.grace)
		ev.DegradedSince = timestamp(verdict.since)
		if verdict.failed {
			status = core.GateFailed
			message = withDetail(fmt.Sprintf("%s for %s while soaking", o.failure, g.grace), o.app.HealthMessage)
		}
	case appUnreachable:
		message = "soak restarts once Argo CD can judge the Application; " + o.message
	case appWaiting:
	}
	evidence, err := marshalEvidence(ev)
	if err != nil {
		return Evaluation{}, err
	}
	result := Evaluation{Status: status, Message: message, Evidence: evidence}
	if progress != "" {
		result.Progress = progress
		result.Deadline = healthySince.Add(g.duration)
	}
	return result, nil
}
