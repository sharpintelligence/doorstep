package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/promote"
)

const appPendingPath = Prefix + "apps/{app}/pending"

type Promotions interface {
	Pending(ctx context.Context, t core.Target) (promote.Pending, error)
	MergedPullRequest(ctx context.Context, d core.Deployment) (promote.PullRequest, bool, error)
}

type pendingResponse struct {
	App          string   `json:"app"`
	DeployBranch string   `json:"deploy_branch"`
	DeployHead   string   `json:"deploy_head,omitempty"`
	Carries      *commit  `json:"carries,omitempty"`
	MainBranch   string   `json:"main_branch"`
	MainHead     string   `json:"main_head,omitempty"`
	Files        []string `json:"files"`
	Truncated    bool     `json:"truncated"`
}

type pullRequest struct {
	Number int    `json:"number"`
	URL    string `json:"url,omitempty"`
}

func newPendingResponse(app string, p promote.Pending) pendingResponse {
	out := pendingResponse{
		App:          app,
		DeployBranch: p.Branch,
		DeployHead:   p.Head,
		MainBranch:   p.Main,
		MainHead:     p.MainHead,
		Files:        append([]string{}, p.Files...),
		Truncated:    p.Truncated,
	}
	if p.Carries.SHA != "" {
		out.Carries = &commit{Repository: p.Carries.Repository, SHA: p.Carries.SHA}
	}
	return out
}

func (a *api) registerPromotions(mux *http.ServeMux) {
	mux.HandleFunc("GET "+appPendingPath, a.getPending)
	mux.HandleFunc(appPendingPath, methodNotAllowed(http.MethodGet, http.MethodHead))
}

func (a *api) getPending(w http.ResponseWriter, r *http.Request) {
	if len(r.URL.Query()) > 0 {
		writeError(w, http.StatusBadRequest, codeInvalidRequest, "this endpoint takes no query parameters")
		return
	}
	app := r.PathValue("app")
	p, err := a.promotions.Pending(r.Context(), core.AppTarget(app))
	switch {
	case errors.Is(err, promote.ErrNotPromoted):
		writeError(w, http.StatusNotFound, codeNotFound, app+" is not a promoted app")
		return
	case err != nil:
		a.logger.WarnContext(r.Context(), "pending change of a promoted app could not be read", slog.String("app", app), slog.String("error", err.Error()))
		w.Header().Set("Retry-After", unavailableRetryAfter)
		writeError(w, http.StatusServiceUnavailable, codeUnavailable, "GitHub is unavailable; retry later")
		return
	}
	writeJSON(w, http.StatusOK, newPendingResponse(app, p))
}

func (a *api) mergedPullRequest(ctx context.Context, d core.Deployment) *pullRequest {
	if a.promotions == nil {
		return nil
	}
	pr, ok, err := a.promotions.MergedPullRequest(ctx, d)
	if err != nil {
		a.logger.WarnContext(ctx, "merged pull request of a promoted deployment could not be read", slog.Int64("deployment", int64(d.ID)), slog.String("error", err.Error()))
	}
	if !ok {
		return nil
	}
	return &pullRequest{Number: pr.Number, URL: pr.URL}
}
