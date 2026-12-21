package delegatedmerge

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type outcome string

const (
	outcomeAccepted      outcome = "accepted"
	outcomeAlreadyMerged outcome = "already_merged"
	outcomeRefused       outcome = "refused"
	outcomeMerged        outcome = "merged"
	outcomeNotMerged     outcome = "not_merged"
	outcomeUnknown       outcome = "unknown"
	outcomeUnverified    outcome = "merged_unverified"
	outcomeWrongBase     outcome = "merged_into_wrong_base"
	outcomeMovedBase     outcome = "merged_onto_moved_base"
)

func finalOutcomes() []string {
	return []string{string(outcomeMerged), string(outcomeAlreadyMerged), string(outcomeNotMerged), string(outcomeWrongBase), string(outcomeMovedBase)}
}

type auditDetail struct {
	Attempt        string   `json:"attempt,omitempty"`
	Repository     string   `json:"repository"`
	PullRequest    int      `json:"pull_request"`
	HeadSHA        string   `json:"head_sha"`
	Outcome        outcome  `json:"outcome"`
	Code           Code     `json:"code,omitempty"`
	Message        string   `json:"message,omitempty"`
	Reason         string   `json:"reason,omitempty"`
	PolicyVersion  string   `json:"policy_version,omitempty"`
	EvidenceURL    string   `json:"evidence_url,omitempty"`
	Migration      bool     `json:"migration,omitempty"`
	Apps           []string `json:"apps,omitempty"`
	BaseSHA        string   `json:"base_sha,omitempty"`
	BaseBranch     string   `json:"base_branch,omitempty"`
	MergedOntoSHA  string   `json:"merged_onto_sha,omitempty"`
	MergedInto     string   `json:"merged_into,omitempty"`
	MergeCommitSHA string   `json:"merge_commit_sha,omitempty"`
}

func (r Request) auditDetail(result outcome) auditDetail {
	return auditDetail{
		Repository:    r.Repository,
		PullRequest:   r.PullRequest,
		HeadSHA:       r.HeadSHA,
		BaseSHA:       r.BaseSHA,
		Outcome:       result,
		Reason:        r.Reason,
		PolicyVersion: r.PolicyVersion,
		EvidenceURL:   r.EvidenceURL,
		Migration:     r.Migration,
	}
}

func (d auditDetail) request(entry core.AuditEntry) Request {
	return Request{
		Repository:    d.Repository,
		PullRequest:   d.PullRequest,
		HeadSHA:       d.HeadSHA,
		BaseSHA:       d.BaseSHA,
		Reason:        d.Reason,
		PolicyVersion: d.PolicyVersion,
		EvidenceURL:   d.EvidenceURL,
		Migration:     d.Migration,
		Actor:         entry.Actor,
		Role:          entry.Role,
	}
}

func (d auditDetail) refusedWith(refusal *Refusal) auditDetail {
	d.Code = refusal.Code
	d.Message = core.CleanChangeText(refusal.Message)
	return d
}

func (s *Service) record(ctx context.Context, action core.AuditAction, req Request, detail auditDetail) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditTimeout)
	defer cancel()
	data, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("encode %s audit detail: %w", action, err)
	}
	return s.audit.RecordAudit(ctx, core.AuditEntry{Actor: req.Actor, Role: req.Role, Action: action, Detail: data})
}
