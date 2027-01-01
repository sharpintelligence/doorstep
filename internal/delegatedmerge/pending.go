package delegatedmerge

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const (
	// PendingInterval is how often SettlePending is meant to run.
	PendingInterval = time.Minute

	pendingGrace      = 3 * time.Minute
	pendingWindow     = 7 * 24 * time.Hour
	pendingBatch      = 50
	pendingAlertAfter = 15 * time.Minute
)

// SettlePending finishes accepted merges whose result was never established, because GitHub could not be read or
// doorstep stopped in between. The audit log holds them, so nothing is lost in a restart. Nobody was told about these, so a
// merge onto a moved base raises an alert here, before its result ends the search, unless it was reviewed against that base
// by now.
func (s *Service) SettlePending(ctx context.Context) {
	ctx = github.FreshReads(ctx)
	pending, err := s.audit.PendingMerges(ctx, core.PendingMergeFilter{
		MinAge: pendingGrace, MaxAge: pendingWindow, Limit: pendingBatch, FinalOutcomes: finalOutcomes(),
	})
	if err != nil {
		if ctx.Err() == nil {
			s.logger.ErrorContext(ctx, "read unfinished delegated merges", slog.Any("error", err))
		}
		return
	}
	for _, entry := range pending {
		if ctx.Err() != nil {
			return
		}
		s.settlePending(ctx, entry)
	}
}

func (s *Service) settlePending(ctx context.Context, entry core.AuditEntry) {
	var detail auditDetail
	if err := json.Unmarshal(entry.Detail, &detail); err != nil {
		s.logger.ErrorContext(ctx, "unfinished delegated merge is unreadable", slog.Int64("audit_id", entry.ID), slog.Any("error", err))
		return
	}
	req := detail.request(entry)
	readCtx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	repo, reach, err := s.open(readCtx, req)
	if err != nil {
		s.stillPending(ctx, req, detail, entry.OccurredAt, err)
		return
	}
	v := verification{service: s, repository: repo, request: req, scope: reach}
	pr, err := v.pullRequest(readCtx)
	if err != nil {
		s.stillPending(ctx, req, detail, entry.OccurredAt, err)
		return
	}
	if !pr.Merged || pr.HeadSHA != req.HeadSHA {
		_ = s.finish(ctx, req, detail, outcomeNotMerged, refuse(CodeMergeRejected, "the pull request was found not merged at the approved commit"))
		return
	}
	l, err := v.readLanding(readCtx, landing{commitSHA: pr.MergeCommitSHA}, detail.BaseBranch)
	if err != nil {
		s.stillPending(ctx, req, detail, entry.OccurredAt, err)
		return
	}
	if l.onOtherBase(detail) && l.parentSHA != l.approvedBase {
		s.alertOnce(ctx, req, alertKey{MergeCommitSHA: l.commitSHA}, core.MisplacedMerge{
			PullRequest:    req.PullRequest,
			Commit:         core.Commit{Repository: repo.repo.FullName(), SHA: l.commitSHA},
			ExpectedBranch: detail.BaseBranch,
			ActualBranch:   l.branch,
			ExpectedBase:   detail.BaseSHA,
			ActualBase:     l.parentSHA,
		})
	}
	_, _ = s.conclude(ctx, v, detail, l)
}

func (s *Service) stillPending(ctx context.Context, req Request, detail auditDetail, since time.Time, err error) {
	if ctx.Err() != nil {
		return
	}
	s.logger.ErrorContext(ctx, "delegated merge is still not verified",
		slog.String("repository", req.Repository), slog.Int("pull_request", req.PullRequest), slog.Time("accepted_at", since), slog.Any("error", err))
	if s.now().Sub(since) < pendingAlertAfter {
		return
	}
	s.alertOnce(ctx, req, alertKey{Attempt: detail.Attempt}, core.MisplacedMerge{
		PullRequest:    req.PullRequest,
		Commit:         core.Commit{Repository: req.Repository},
		ExpectedBranch: detail.BaseBranch,
	})
}

type alertKey struct {
	Attempt        string `json:"attempt,omitempty"`
	MergeCommitSHA string `json:"merge_commit_sha,omitempty"`
}

func (s *Service) alertOnce(ctx context.Context, req Request, key alertKey, merge core.MisplacedMerge) {
	ctx = context.WithoutCancel(ctx)
	first, err := s.recordAlert(ctx, req, key, merge)
	if err != nil {
		s.logger.ErrorContext(ctx, "merge alert was not recorded, so it can repeat", slog.Int("pull_request", req.PullRequest), slog.Any("error", err))
	}
	if first || err != nil {
		s.alerts.MergeMisplaced(ctx, merge, req.Actor)
	}
}

func (s *Service) recordAlert(ctx context.Context, req Request, key alertKey, merge core.MisplacedMerge) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, auditTimeout)
	defer cancel()
	match, err := json.Marshal(key)
	if err != nil {
		return false, err
	}
	data, err := json.Marshal(struct {
		alertKey
		Repository     string `json:"repository"`
		PullRequest    int    `json:"pull_request"`
		ExpectedBranch string `json:"expected_branch"`
		ActualBranch   string `json:"actual_branch,omitempty"`
		ExpectedBase   string `json:"expected_base_sha,omitempty"`
		ActualBase     string `json:"actual_base_sha,omitempty"`
	}{key, merge.Commit.Repository, merge.PullRequest, merge.ExpectedBranch, merge.ActualBranch, merge.ExpectedBase, merge.ActualBase})
	if err != nil {
		return false, err
	}
	return s.audit.RecordAuditOnce(ctx, core.AuditEntry{Actor: req.Actor, Role: req.Role, Action: core.AuditMergeAlert, Detail: data}, match)
}
