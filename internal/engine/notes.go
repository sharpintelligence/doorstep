package engine

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const MaxArgoCDNotes = 20

type argoCDNote struct {
	Step                core.NoteStep          `json:"step"`
	Pin                 string                 `json:"pin"`
	Sync                core.SyncState         `json:"sync"`
	Revision            string                 `json:"revision,omitempty"`
	Reached             bool                   `json:"reached"`
	Health              core.HealthStatus      `json:"health"`
	HealthStale         bool                   `json:"health_stale,omitempty"`
	OperationPhase      string                 `json:"operation_phase,omitempty"`
	OperationStartedAt  *time.Time             `json:"operation_started_at,omitempty"`
	OperationFinishedAt *time.Time             `json:"operation_finished_at,omitempty"`
	ReconciledAt        *time.Time             `json:"reconciled_at,omitempty"`
	Waiting             core.SyncFailureReason `json:"waiting,omitempty"`
	Detail              string                 `json:"detail,omitempty"`
	Truncated           bool                   `json:"truncated,omitempty"`
}

type argoCDKey struct {
	sync      core.SyncState
	revision  string
	reached   bool
	health    core.HealthStatus
	stale     bool
	operation string
	waiting   core.SyncFailureReason
}

type argoCDNotes struct {
	engine   *Engine
	ctx      context.Context
	d        core.Deployment
	pin      string
	last     argoCDKey
	recorded int
}

func (e *Engine) argoCDNotes(ctx context.Context, d core.Deployment, pin string) *argoCDNotes {
	return &argoCDNotes{engine: e, ctx: ctx, d: d, pin: pin}
}

func (n *argoCDNotes) observe(s core.SyncStatus) {
	key := argoCDKey{
		sync:      s.State,
		revision:  s.Revision,
		reached:   s.Reached,
		health:    s.Health.Status,
		stale:     s.HealthStale,
		operation: s.OperationPhase,
	}
	if s.Failure != nil {
		key.waiting = s.Failure.Reason
	}
	if n.recorded > 0 && key == n.last {
		return
	}
	n.last = key
	switch {
	case n.recorded > MaxArgoCDNotes:
		return
	case n.recorded == MaxArgoCDNotes:
		n.recorded++
		n.engine.note(n.ctx, n.d, "Argo CD changed again; later changes in this wait are not recorded", argoCDNote{Step: core.NoteArgoCD, Pin: n.pin, Truncated: true})
		return
	}
	n.recorded++
	note := argoCDNote{
		Step:                core.NoteArgoCD,
		Pin:                 n.pin,
		Sync:                s.State,
		Revision:            s.Revision,
		Reached:             s.Reached,
		Health:              s.Health.Status,
		HealthStale:         s.HealthStale,
		OperationPhase:      s.OperationPhase,
		OperationStartedAt:  optionalTime(s.OperationStartedAt),
		OperationFinishedAt: optionalTime(s.OperationFinishedAt),
		ReconciledAt:        optionalTime(s.ReconciledAt),
	}
	if s.Failure != nil {
		note.Waiting, note.Detail = s.Failure.Reason, core.Truncate(s.Failure.Message, core.MaxNoteText)
	}
	n.engine.note(n.ctx, n.d, core.Truncate(argoCDMessage(s), core.MaxNoteText), note)
}

func argoCDMessage(s core.SyncStatus) string {
	var b strings.Builder
	b.WriteString("Argo CD: ")
	b.WriteString(orUnknown(string(s.State)))
	if s.Revision != "" {
		b.WriteString(" at " + shortRevisions(s.Revisions, s.Revision))
	}
	if s.Reached {
		b.WriteString(" (pin reached)")
	} else {
		b.WriteString(" (pin not reached)")
	}
	b.WriteString(", " + orUnknown(string(s.Health.Status)))
	if s.HealthStale {
		b.WriteString(" (not reassessed since the last sync)")
	}
	if s.OperationPhase != "" {
		b.WriteString("; sync " + s.OperationPhase)
		if !s.OperationFinishedAt.IsZero() {
			b.WriteString(" at " + clock(s.OperationFinishedAt))
		} else if !s.OperationStartedAt.IsZero() {
			b.WriteString(" since " + clock(s.OperationStartedAt))
		}
	}
	if !s.ReconciledAt.IsZero() {
		b.WriteString("; reconciled at " + clock(s.ReconciledAt))
	}
	if s.Failure != nil && !s.Ready() {
		b.WriteString("; waiting: " + string(s.Failure.Reason))
		if s.Failure.Message != "" {
			b.WriteString(": " + s.Failure.Message)
		}
	}
	return b.String()
}

func shortRevisions(revisions []string, joined string) string {
	if len(revisions) == 0 {
		return joined
	}
	short := make([]string, len(revisions))
	for i, r := range revisions {
		if core.ValidateCommitSHA(r) == nil {
			r = r[:7]
		}
		short[i] = r
	}
	return strings.Join(short, ", ")
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

func clock(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (e *Engine) note(ctx context.Context, d core.Deployment, message string, data any) {
	raw, err := json.Marshal(data)
	if err == nil {
		err = e.store.RecordNote(ctx, d.ID, e.leaseHolder, message, raw)
	}
	switch {
	case err == nil, ctx.Err() != nil:
	case errors.Is(err, core.ErrLeaseLost):
		e.logFor(d).DebugContext(ctx, "deployment note not recorded", slog.String("error", err.Error()))
	default:
		e.logFor(d).WarnContext(ctx, "record deployment note", slog.String("error", err.Error()))
	}
}
