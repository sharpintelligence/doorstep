package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/delegatedmerge"
)

const pullMergePath = Prefix + "repos/{owner}/{repo}/pulls/{number}/merge"

type DelegatedMerges interface {
	Merge(ctx context.Context, req delegatedmerge.Request) (delegatedmerge.Result, error)
	Reject(ctx context.Context, req delegatedmerge.Request, message string) error
}

type pullMergeRequest struct {
	HeadSHA       string `json:"head_sha"`
	BaseSHA       string `json:"base_sha"`
	Reason        string `json:"reason"`
	PolicyVersion string `json:"policy_version"`
	EvidenceURL   string `json:"evidence_url"`
	Migration     bool   `json:"migration"`
}

type pullMergeResponse struct {
	Repository     string `json:"repository"`
	PullRequest    int    `json:"pull_request"`
	HeadSHA        string `json:"head_sha"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	MergedOntoSHA  string `json:"merged_onto_sha"`
	AlreadyMerged  bool   `json:"already_merged"`
	Migration      bool   `json:"migration"`
}

func (a *api) registerDelegatedMerges(mux *http.ServeMux) {
	mux.Handle("POST "+pullMergePath, a.authenticated(core.RoleViewer, a.mergePullRequest))
	mux.HandleFunc(pullMergePath, methodNotAllowed(http.MethodPost))
}

func (a *api) mergePullRequest(w http.ResponseWriter, r *http.Request, caller Caller) {
	req := delegatedmerge.Request{
		Repository: r.PathValue("owner") + "/" + r.PathValue("repo"),
		Actor:      caller.Actor,
		Role:       caller.Role,
	}
	var body pullMergeRequest
	reqErr := decodeJSON(w, r, &body)
	number, err := strconv.Atoi(r.PathValue("number"))
	if reqErr == nil && (err != nil || number <= 0) {
		reqErr = badRequest("the pull request number must be a positive integer")
	}
	req.PullRequest = number
	req.HeadSHA = body.HeadSHA
	req.BaseSHA = body.BaseSHA
	req.Reason = body.Reason
	req.PolicyVersion = body.PolicyVersion
	req.EvidenceURL = body.EvidenceURL
	req.Migration = body.Migration
	if reqErr != nil {
		a.rejectPullMerge(w, r, req, reqErr)
		return
	}
	result, err := a.merges.Merge(r.Context(), req)
	if err != nil {
		a.pullMergeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, pullMergeResponse{
		Repository:     result.Repository,
		PullRequest:    result.PullRequest,
		HeadSHA:        result.HeadSHA,
		MergeCommitSHA: result.MergeCommitSHA,
		MergedOntoSHA:  result.MergedOntoSHA,
		AlreadyMerged:  result.AlreadyMerged,
		Migration:      result.Migration,
	})
}

func (a *api) rejectPullMerge(w http.ResponseWriter, r *http.Request, req delegatedmerge.Request, reqErr *requestError) {
	err := a.merges.Reject(r.Context(), req, reqErr.message)
	if refusal, ok := errors.AsType[*delegatedmerge.Refusal](err); ok && refusal.Code == delegatedmerge.CodeInvalidRequest {
		writeError(w, reqErr.status, reqErr.code, reqErr.message)
		return
	}
	a.pullMergeError(w, r, err)
}

func (a *api) pullMergeError(w http.ResponseWriter, r *http.Request, err error) {
	refusal, ok := errors.AsType[*delegatedmerge.Refusal](err)
	if !ok {
		a.internalError(w, r, err)
		return
	}
	status := pullMergeStatus(refusal.Code)
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", unavailableRetryAfter)
	}
	writeError(w, status, string(refusal.Code), refusal.Message)
}

func pullMergeStatus(code delegatedmerge.Code) int {
	statuses := map[delegatedmerge.Code]int{
		delegatedmerge.CodeInvalidRequest: http.StatusBadRequest,
		delegatedmerge.CodeForbidden:      http.StatusForbidden,
		delegatedmerge.CodeNotFound:       http.StatusNotFound,
		delegatedmerge.CodeUnavailable:    http.StatusServiceUnavailable,
	}
	if status, ok := statuses[code]; ok {
		return status
	}
	return http.StatusConflict
}
