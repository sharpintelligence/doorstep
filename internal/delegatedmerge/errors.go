package delegatedmerge

import (
	"errors"
	"fmt"
)

type Code string

const (
	CodeInvalidRequest      Code = "invalid_request"
	CodeForbidden           Code = "forbidden"
	CodeNotFound            Code = "not_found"
	CodeUnavailable         Code = "unavailable"
	CodeClosed              Code = "pull_request_closed"
	CodeDraft               Code = "pull_request_draft"
	CodeFork                Code = "pull_request_from_fork"
	CodeWrongBase           Code = "wrong_base"
	CodeHeadMoved           Code = "head_moved"
	CodeBaseMoved           Code = "base_moved"
	CodeAuthorNotAllowed    Code = "author_not_allowed"
	CodeCommitAuthor        Code = "commit_author_mismatch"
	CodeCommitUnverified    Code = "commit_not_verified"
	CodePushedByOther       Code = "pushed_by_other"
	CodeIncompleteChange    Code = "incomplete_change"
	CodePathNotPromoted     Code = "path_not_promoted"
	CodePathProtected       Code = "path_protected"
	CodeChecksNotConfigured Code = "checks_not_configured"
	CodeChecksPending       Code = "checks_pending"
	CodeChecksFailed        Code = "checks_failed"
	CodeMigrationNotTracked Code = "migration_not_tracked"
	CodeNotMergeable        Code = "not_mergeable"
	CodeMergeRejected       Code = "merge_rejected"
	CodeNotInstalled        Code = "app_not_installed"
	CodeWorkflowsNotAllowed Code = "workflows_not_permitted"
	CodeMergedWrongBase     Code = "merged_into_wrong_base"
	CodeMergedMovedBase     Code = "merged_onto_moved_base"
)

// Refusal says why a pull request was not merged. A CodeUnavailable refusal may succeed when the same request is sent again.
type Refusal struct {
	Code    Code
	Message string
	Cause   error
}

func (r *Refusal) Error() string {
	if r.Cause != nil {
		return r.Message + ": " + r.Cause.Error()
	}
	return r.Message
}

func (r *Refusal) Unwrap() error {
	return r.Cause
}

func refuse(code Code, format string, args ...any) error {
	return &Refusal{Code: code, Message: fmt.Sprintf(format, args...)}
}

func unavailable(format string, args ...any) error {
	return refuse(CodeUnavailable, format, args...)
}

func unreadable(what string, cause error) error {
	return &Refusal{Code: CodeUnavailable, Message: what + " could not be read", Cause: cause}
}

func asRefusal(err error) *Refusal {
	if refusal, ok := errors.AsType[*Refusal](err); ok {
		return refusal
	}
	return &Refusal{Code: CodeUnavailable, Message: "the request could not be checked", Cause: err}
}
