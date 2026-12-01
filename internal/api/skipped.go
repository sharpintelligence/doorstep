package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const appSkippedPath = Prefix + "apps/{app}/skipped"

type SkippedCommits interface {
	ListSkippedCommits(ctx context.Context, f store.SkippedCommitFilter) ([]core.TrackedCommit, error)
}

type AppSource func(app string) (core.FollowedBranch, bool)

type skippedList struct {
	Items      []skippedCommit `json:"items"`
	NextCursor string          `json:"next_cursor,omitempty"`
}

type skippedCommit struct {
	Commit    commit    `json:"commit"`
	Reason    string    `json:"reason"`
	PushedBy  string    `json:"pushed_by,omitempty"`
	SkippedAt time.Time `json:"skipped_at"`
}

func (a *api) registerSkipped(mux *http.ServeMux) {
	mux.HandleFunc("GET "+appSkippedPath, a.listSkipped)
	mux.HandleFunc(appSkippedPath, methodNotAllowed(http.MethodGet, http.MethodHead))
}

func (a *api) listSkipped(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	for name := range q {
		if name != paramLimit && name != paramCursor {
			writeError(w, http.StatusBadRequest, codeInvalidRequest, fmt.Sprintf("unknown query parameter %q", name))
			return
		}
	}
	limit := store.DefaultPageSize
	if q.Has(paramLimit) {
		n, err := strconv.Atoi(q.Get(paramLimit))
		if err != nil || len(q[paramLimit]) > 1 || n < 1 || n > store.MaxPageSize {
			writeError(w, http.StatusBadRequest, codeInvalidRequest, fmt.Sprintf("limit must be an integer from 1 to %d, given once", store.MaxPageSize))
			return
		}
		limit = n
	}
	branch, ok := a.sources(r.PathValue("app"))
	if !ok {
		writeError(w, http.StatusNotFound, codeNotFound, "app is not configured")
		return
	}
	filter := store.SkippedCommitFilter{Branch: branch, Limit: limit}
	if q.Has(paramCursor) {
		until, err := time.Parse(time.RFC3339Nano, q.Get(paramCursor))
		if err != nil || len(q[paramCursor]) > 1 {
			writeError(w, http.StatusBadRequest, codeInvalidRequest, "cursor must be the next_cursor of the previous page, given once")
			return
		}
		filter.Until = until
	}
	commits, err := a.skipped.ListSkippedCommits(r.Context(), filter)
	if err != nil {
		a.internalError(w, r, err)
		return
	}
	resp := skippedList{Items: make([]skippedCommit, 0, len(commits))}
	for _, c := range commits {
		item := skippedCommit{
			Commit:   commit{Repository: c.Commit.Repository, SHA: c.Commit.SHA},
			Reason:   c.SkipReason,
			PushedBy: c.PushedBy,
		}
		if c.SkippedAt != nil {
			item.SkippedAt = c.SkippedAt.UTC()
		}
		resp.Items = append(resp.Items, item)
	}
	if len(commits) == limit && commits[len(commits)-1].SkippedAt != nil {
		resp.NextCursor = commits[len(commits)-1].SkippedAt.UTC().Format(time.RFC3339Nano)
	}
	writeJSON(w, http.StatusOK, resp)
}
