package delegatedmerge

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	MaxReasonLength        = 500
	MaxPolicyVersionLength = 100
	MaxEvidenceURLLength   = 500

	ApprovedByTrailer       = "Doorstep-Approved-By"
	ApprovedHeadTrailer     = "Doorstep-Approved-Head"
	ApprovalReasonTrailer   = "Doorstep-Approval-Reason"
	ApprovalPolicyTrailer   = "Doorstep-Approval-Policy"
	ApprovalEvidenceTrailer = "Doorstep-Approval-Evidence"
)

var (
	policyVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/+-]*$`)
	skipCIPattern        = regexp.MustCompile(`(?i)\[(skip ci|ci skip|no ci|skip actions|actions skip)\]`)
)

// Request asks for one pull request to be merged at exactly HeadSHA.
type Request struct {
	Repository    string
	PullRequest   int
	HeadSHA       string
	Reason        string
	PolicyVersion string
	EvidenceURL   string
	Migration     bool
	Actor         core.Actor
	Role          core.Role
}

func (r Request) validate() error {
	if r.PullRequest <= 0 {
		return refuse(CodeInvalidRequest, "the pull request number must be a positive integer")
	}
	if core.ValidateCommitSHA(r.HeadSHA) != nil {
		return refuse(CodeInvalidRequest, "head_sha must be 40 lowercase hex characters")
	}
	if err := validateLine("reason", r.Reason, MaxReasonLength); err != nil {
		return err
	}
	if skipCIPattern.MatchString(r.Reason) {
		return refuse(CodeInvalidRequest, "reason must not contain a directive that skips CI")
	}
	if len(r.PolicyVersion) > MaxPolicyVersionLength || !policyVersionPattern.MatchString(r.PolicyVersion) {
		return refuse(CodeInvalidRequest, "policy_version must be 1 to %d letters, digits or ._:@/+- and start with a letter or digit", MaxPolicyVersionLength)
	}
	return validateEvidenceURL(r.EvidenceURL)
}

func validateLine(field, value string, limit int) error {
	switch {
	case value == "":
		return refuse(CodeInvalidRequest, "%s is required", field)
	case !utf8.ValidString(value), strings.TrimSpace(value) != value, strings.ContainsFunc(value, breaksLine):
		return refuse(CodeInvalidRequest, "%s must be one line of printable text without surrounding whitespace", field)
	case utf8.RuneCountInString(value) > limit:
		return refuse(CodeInvalidRequest, "%s must be at most %d characters", field, limit)
	}
	return nil
}

func breaksLine(r rune) bool {
	return !unicode.IsPrint(r)
}

func validateEvidenceURL(raw string) error {
	if err := validateLine("evidence_url", raw, MaxEvidenceURLLength); err != nil {
		return err
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.ContainsFunc(raw, unicode.IsSpace) {
		return refuse(CodeInvalidRequest, "evidence_url must be an absolute https URL without user information or spaces")
	}
	return nil
}

func (r Request) cleaned() Request {
	r.Repository = core.CleanChangeText(r.Repository)
	r.HeadSHA = core.CleanChangeText(r.HeadSHA)
	r.Reason = core.CleanChangeText(r.Reason)
	r.PolicyVersion = core.CleanChangeText(r.PolicyVersion)
	r.EvidenceURL = core.CleanChangeText(r.EvidenceURL)
	return r
}

func (r Request) squashTitle(pullRequestTitle string) string {
	suffix := "(#" + strconv.Itoa(r.PullRequest) + ")"
	title := core.CleanChangeText(skipCIPattern.ReplaceAllString(pullRequestTitle, ""))
	if title == "" {
		title = "Merge pull request"
	}
	return title + " " + suffix
}

func (r Request) squashMessage() string {
	trailers := []string{
		ApprovedByTrailer + ": " + r.Actor.String(),
		ApprovedHeadTrailer + ": " + r.HeadSHA,
		ApprovalReasonTrailer + ": " + r.Reason,
		ApprovalPolicyTrailer + ": " + r.PolicyVersion,
		ApprovalEvidenceTrailer + ": " + r.EvidenceURL,
	}
	if r.Migration {
		trailers = append(trailers, config.MigrationTrailer+": true")
	}
	return strings.Join(trailers, "\n")
}
