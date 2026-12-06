package web

import (
	"context"
	"errors"
	"log/slog"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/promote"
)

type pendingView struct {
	promote.Pending
	Unavailable bool
}

func (h *Handler) pending(ctx context.Context, t core.Target) *pendingView {
	if h.promotions == nil {
		return nil
	}
	p, err := h.promotions.Pending(ctx, t)
	switch {
	case errors.Is(err, promote.ErrNotPromoted):
		return nil
	case err != nil:
		h.logger.WarnContext(ctx, "pending change of a promoted app could not be read", slog.String("app", t.App), slog.String("error", err.Error()))
		return &pendingView{Unavailable: true}
	}
	return &pendingView{Pending: p}
}

func (h *Handler) pendingFor(ctx context.Context, d core.Deployment) *pendingView {
	if h.promotions == nil {
		return nil
	}
	if d.State.Terminal() {
		current, err := h.current(ctx, d.Target)
		if err != nil {
			h.logger.WarnContext(ctx, "current deployment could not be read", slog.String("app", d.Target.App), slog.String("error", err.Error()))
			return nil
		}
		if current == nil || current.ID != d.ID {
			return nil
		}
	}
	return h.pending(ctx, d.Target)
}

func (h *Handler) mergedPullRequest(ctx context.Context, d core.Deployment) *promote.PullRequest {
	if h.promotions == nil {
		return nil
	}
	pr, ok, err := h.promotions.MergedPullRequest(ctx, d)
	if err != nil {
		h.logger.WarnContext(ctx, "merged pull request of a promoted deployment could not be read", slog.Int64("deployment", int64(d.ID)), slog.String("error", err.Error()))
	}
	if !ok {
		return nil
	}
	return &pr
}
