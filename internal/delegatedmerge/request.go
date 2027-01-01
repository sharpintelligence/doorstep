package delegatedmerge

import (
	"net/url"
	"regexp"
	"slices"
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
	maxTitleApps           = 3

	ApprovedByTrailer       = "Doorstep-Approved-By"
	ApprovedHeadTrailer     = "Doorstep-Approved-Head"
	ApprovedBaseTrailer     = "Doorstep-Approved-Base"
	ApprovedBaseSHATrailer  = "Doorstep-Approved-Base-Commit"
	ApprovalReasonTrailer   = "Doorstep-Approval-Reason"
	ApprovalPolicyTrailer   = "Doorstep-Approval-Policy"
	ApprovalEvidenceTrailer = "Doorstep-Approval-Evidence"
)

var (
	policyVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/+-]*$`)
	closingWordPattern   = regexp.MustCompile(`(?i)close|fix|resolve`)
	issueNumberPattern   = regexp.MustCompile(`(?i)#[0-9]|gh-[0-9]`)
	issueLinkPattern     = regexp.MustCompile(`(?i)://|/issues/|/pull/`)
)

// Request asks for one pull request to be merged at exactly HeadSHA onto exactly BaseSHA, the commit of the base branch it
// was reviewed against.
type Request struct {
	Repository    string
	PullRequest   int
	HeadSHA       string
	BaseSHA       string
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
	if core.ValidateCommitSHA(r.BaseSHA) != nil {
		return refuse(CodeInvalidRequest, "base_sha must be 40 lowercase hex characters")
	}
	if err := validateLine("reason", r.Reason, MaxReasonLength); err != nil {
		return err
	}
	if strings.ContainsAny(r.Reason, "[]") {
		return refuse(CodeInvalidRequest, "reason must not contain square brackets, which GitHub reads as directives such as skipping CI")
	}
	if closesIssue(r.Reason) || closingWordPattern.MatchString(r.Reason) && issueLinkPattern.MatchString(r.Reason) {
		return refuse(CodeInvalidRequest, "reason must not name an issue or a link together with close, fix or resolve, which GitHub may read as closing it")
	}
	if len(r.PolicyVersion) > MaxPolicyVersionLength || !policyVersionPattern.MatchString(r.PolicyVersion) {
		return refuse(CodeInvalidRequest, "policy_version must be 1 to %d letters, digits or ._:@/+- and start with a letter or digit", MaxPolicyVersionLength)
	}
	if closesIssue(r.PolicyVersion) {
		return refuse(CodeInvalidRequest, "policy_version must not name an issue together with close, fix or resolve")
	}
	return validateEvidenceURL(r.EvidenceURL)
}

func closesIssue(text string) bool {
	return closingWordPattern.MatchString(text) && issueNumberPattern.MatchString(text)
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
	if strings.ContainsAny(raw, "[]") || closesIssue(raw) {
		return refuse(CodeInvalidRequest, "evidence_url must not contain square brackets, or an issue number together with close, fix or resolve")
	}
	return nil
}

func (r Request) cleaned() Request {
	r.Repository = core.CleanChangeText(r.Repository)
	r.HeadSHA = core.CleanChangeText(r.HeadSHA)
	r.BaseSHA = core.CleanChangeText(r.BaseSHA)
	r.Reason = core.CleanChangeText(r.Reason)
	r.PolicyVersion = core.CleanChangeText(r.PolicyVersion)
	r.EvidenceURL = core.CleanChangeText(r.EvidenceURL)
	return r
}

func (r Request) squashTitle(names []string) string {
	named := names
	if len(names) > maxTitleApps {
		named = append(slices.Clone(names[:maxTitleApps]), strconv.Itoa(len(names)-maxTitleApps)+" more")
	}
	return "Update " + strings.Join(named, ", ") + " (#" + strconv.Itoa(r.PullRequest) + ")"
}

func (r Request) squashMessage(baseBranch string) string {
	trailers := []string{
		ApprovedByTrailer + ": " + r.Actor.String(),
		ApprovedHeadTrailer + ": " + r.HeadSHA,
		ApprovedBaseTrailer + ": " + baseBranch,
		ApprovedBaseSHATrailer + ": " + r.BaseSHA,
		ApprovalReasonTrailer + ": " + r.Reason,
		ApprovalPolicyTrailer + ": " + r.PolicyVersion,
		ApprovalEvidenceTrailer + ": " + r.EvidenceURL,
	}
	if r.Migration {
		trailers = append(trailers, config.MigrationTrailer+": true")
	}
	return strings.Join(trailers, "\n")
}

func (r Request) wrote(message, baseBranch string) bool {
	lines := strings.Split(message, "\n")
	for trailer := range strings.SplitSeq(r.squashMessage(baseBranch), "\n") {
		if !slices.Contains(lines, trailer) {
			return false
		}
	}
	return true
}

// approvedBase reads from a merge commit which branch, and which commit of it, doorstep checked headSHA for.
func approvedBase(message, headSHA string) (branch, sha string, ok bool) {
	lines := strings.Split(message, "\n")
	if !slices.Contains(lines, ApprovedHeadTrailer+": "+headSHA) {
		return "", "", false
	}
	branch, ok = trailer(lines, ApprovedBaseTrailer)
	sha, _ = trailer(lines, ApprovedBaseSHATrailer)
	return branch, sha, ok
}

func trailer(lines []string, name string) (string, bool) {
	for _, line := range lines {
		if value, ok := strings.CutPrefix(line, name+": "); ok {
			return value, true
		}
	}
	return "", false
}
