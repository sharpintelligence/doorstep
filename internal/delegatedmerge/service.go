// Package delegatedmerge merges a pull request into a promoted app's source branch, or into a repository the configuration
// lists for it, on the word of an allowlisted approver, after verifying at GitHub everything the approver's word does not cover.
package delegatedmerge

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

const (
	MaxCommits = 100

	verifyTimeout = 20 * time.Second
	mergeTimeout  = 30 * time.Second
	readTimeout   = 10 * time.Second
	auditTimeout  = 10 * time.Second

	landingAttempts = 3
	landingDelay    = time.Second
)

type GitHub interface {
	Repo(ctx context.Context, owner, name string, permissions github.Permissions) (*github.Repo, error)
	RepoClient(ctx context.Context, owner, name string, permissions github.Permissions) (*github.Client, error)
}

type Checks interface {
	Checks(ctx context.Context, repository, sha string, required []string) (core.ChecksEvaluation, error)
}

type Audit interface {
	RecordAudit(ctx context.Context, entry core.AuditEntry) error
	RecordAuditOnce(ctx context.Context, entry core.AuditEntry, match json.RawMessage) (bool, error)
	PendingMerges(ctx context.Context, f core.PendingMergeFilter) ([]core.AuditEntry, error)
}

type Tokens interface {
	APITokenRole(ctx context.Context, name string) (core.Role, error)
}

// Alerts tells people about a merge that landed on a branch it was not checked for, or may have.
type Alerts interface {
	MergeMisplaced(ctx context.Context, merge core.MisplacedMerge, actor core.Actor)
}

type Options struct {
	Catalog config.Catalog
	GitHub  GitHub
	Checks  Checks
	Audit   Audit
	Tokens  Tokens
	Alerts  Alerts
	Wait    func(ctx context.Context, d time.Duration) error
	Now     func() time.Time
	Logger  *slog.Logger
}

type Service struct {
	policy policy
	github GitHub
	checks Checks
	audit  Audit
	tokens Tokens
	alerts Alerts
	wait   func(ctx context.Context, d time.Duration) error
	now    func() time.Time
	logger *slog.Logger
}

// Result describes the merge. Migration says whether the merge commit carries the migration trailer.
type Result struct {
	Repository     string
	PullRequest    int
	HeadSHA        string
	MergeCommitSHA string
	MergedOntoSHA  string
	AlreadyMerged  bool
	Migration      bool
}

func New(opts Options) (*Service, error) {
	if opts.Catalog.DelegatedMerge == nil {
		return nil, errors.New("delegated merge: not configured")
	}
	if opts.GitHub == nil || opts.Checks == nil || opts.Audit == nil || opts.Tokens == nil || opts.Alerts == nil {
		return nil, errors.New("delegated merge: GitHub, checks, audit, tokens and alerts are required")
	}
	s := &Service{
		policy: newPolicy(opts.Catalog),
		github: opts.GitHub,
		checks: opts.Checks,
		audit:  opts.Audit,
		tokens: opts.Tokens,
		alerts: opts.Alerts,
		wait:   opts.Wait,
		now:    opts.Now,
		logger: opts.Logger,
	}
	if s.wait == nil {
		s.wait = sleep
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.logger == nil {
		s.logger = slog.New(slog.DiscardHandler)
	}
	return s, nil
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Reject records a request that could not be read as one, and returns the refusal.
func (s *Service) Reject(ctx context.Context, req Request, message string) error {
	if err := s.policy.checkApprover(req.Actor, req.Role); err != nil {
		return s.refused(ctx, req, err)
	}
	return s.refused(ctx, req, refuse(CodeInvalidRequest, "%s", message))
}

// Merge squash-merges the pull request if every check passes. Any other outcome is a *Refusal, or another error when the
// request could not be recorded.
func (s *Service) Merge(ctx context.Context, req Request) (Result, error) {
	ctx = github.FreshReads(ctx)
	if err := s.policy.checkApprover(req.Actor, req.Role); err != nil {
		return Result{}, s.refused(ctx, req, err)
	}
	if err := req.validate(); err != nil {
		return Result{}, s.refused(ctx, req, err)
	}
	verifyCtx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	repo, reach, err := s.open(verifyCtx, req)
	if err != nil {
		return Result{}, s.refused(ctx, req, err)
	}
	v := verification{service: s, repository: repo, request: req, scope: reach}
	approved, err := v.run(verifyCtx)
	if err != nil {
		return Result{}, s.refused(ctx, req, err)
	}
	if approved.pull.Merged {
		return s.alreadyMerged(ctx, v, approved)
	}
	return s.merge(ctx, v, approved)
}

type repository struct {
	owner  string
	name   string
	repo   *github.Repo
	client *github.Client
}

func (s *Service) open(ctx context.Context, req Request) (repository, scope, error) {
	reach := s.policy.scopeOf(req.Repository)
	if reach.empty() {
		return repository{}, scope{}, refuse(CodeNotFound, "%s is neither the source repository of a promoted app nor in delegated_merge.repositories", req.Repository)
	}
	source := reach.repository()
	r := repository{owner: source.Owner(), name: source.Name()}
	var err error
	if r.repo, err = s.github.Repo(ctx, r.owner, r.name, github.ReadRepository); err != nil {
		return repository{}, scope{}, notOpened(source, err)
	}
	if r.client, err = s.github.RepoClient(ctx, r.owner, r.name, github.ReadRepository); err != nil {
		return repository{}, scope{}, notOpened(source, err)
	}
	return r, reach, nil
}

func notOpened(repository config.RepoName, err error) error {
	switch {
	case errors.Is(err, github.ErrNotInstalled):
		return &Refusal{Code: CodeNotInstalled, Message: fmt.Sprintf("doorstep's GitHub App is not installed on %s", repository), Cause: err}
	case errors.Is(err, github.ErrInstallationSuspended):
		return &Refusal{Code: CodeNotInstalled, Message: fmt.Sprintf("the installation of doorstep's GitHub App on %s is suspended", repository), Cause: err}
	}
	return unreadable("the repository", err)
}

func (s *Service) refused(ctx context.Context, req Request, err error) error {
	refusal := asRefusal(err)
	s.logger.WarnContext(ctx, "delegated merge refused",
		slog.String("repository", req.Repository), slog.Int("pull_request", req.PullRequest), slog.String("head", req.HeadSHA),
		slog.String("actor", req.Actor.String()), slog.String("code", string(refusal.Code)), slog.String("error", refusal.Error()))
	cleaned := req.cleaned()
	if auditErr := s.record(ctx, core.AuditMergeRequest, req, cleaned.auditDetail(outcomeRefused).refusedWith(refusal)); auditErr != nil {
		if refusal.Code != CodeMergedWrongBase && refusal.Code != CodeMergedMovedBase {
			return fmt.Errorf("record refused merge: %w", auditErr)
		}
		s.logger.ErrorContext(ctx, "the answer about a merge that happened was not recorded", slog.Int("pull_request", req.PullRequest), slog.Any("error", auditErr))
	}
	return refusal
}

func (s *Service) alreadyMerged(ctx context.Context, v verification, approved approval) (Result, error) {
	req, pr := v.request, approved.pull
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	commit, err := v.repository.repo.GitCommit(readCtx, pr.MergeCommitSHA)
	if err != nil {
		return Result{}, s.refused(ctx, req, unreadable("the merge commit", err))
	}
	base, _, delegated := approvedBase(commit.Message, pr.HeadSHA)
	if delegated && base != pr.BaseRef {
		return Result{}, s.refused(ctx, req, wrongBranch(commit.SHA, pr.BaseRef, base))
	}
	if approved.following.empty() {
		return Result{}, s.refused(ctx, req, wrongBase(pr.BaseRef))
	}
	parentSHA := firstParent(commit)
	if delegated && parentSHA != req.BaseSHA {
		return Result{}, s.refused(ctx, req, movedBase(commit.SHA, parentSHA, req.BaseSHA))
	}
	detail := req.auditDetail(outcomeAlreadyMerged)
	detail.MergeCommitSHA, detail.MergedInto, detail.MergedOntoSHA = commit.SHA, pr.BaseRef, parentSHA
	if err := s.record(ctx, core.AuditMergeRequest, req, detail); err != nil {
		return Result{}, err
	}
	result := req.result(landing{commitSHA: commit.SHA, parentSHA: parentSHA, migration: intake.HasMigrationTrailer(commit.Message)})
	result.AlreadyMerged = true
	return result, nil
}

func (r Request) result(l landing) Result {
	return Result{Repository: r.Repository, PullRequest: r.PullRequest, HeadSHA: r.HeadSHA, MergeCommitSHA: l.commitSHA, MergedOntoSHA: l.parentSHA, Migration: l.migration}
}

func firstParent(commit github.GitCommit) string {
	if len(commit.Parents) == 0 {
		return ""
	}
	return commit.Parents[0]
}

func wrongBranch(mergeCommitSHA, branch, approvedBranch string) error {
	return refuse(CodeMergedWrongBase, "the pull request was merged into %q as %s, not into %q", branch, mergeCommitSHA, approvedBranch)
}

func movedBase(mergeCommitSHA, parentSHA, baseSHA string) error {
	return refuse(CodeMergedMovedBase, "the pull request was merged as %s, but onto %s and not onto %s, which it was reviewed against; look at what the base branch gained in between", mergeCommitSHA, parentSHA, baseSHA)
}

func (s *Service) merge(ctx context.Context, v verification, approved approval) (Result, error) {
	v.request.Migration = approved.migration
	req, baseBranch := v.request, approved.pull.BaseRef
	permissions := github.WriteGitOps
	if approved.workflows {
		permissions = github.WriteWorkflows
	}
	writer, err := s.github.Repo(ctx, v.repository.owner, v.repository.name, permissions)
	if err != nil {
		return Result{}, s.refused(ctx, req, notOpened(config.RepoName(v.repository.repo.FullName()), err))
	}
	accepted := req.auditDetail(outcomeAccepted)
	accepted.Attempt = rand.Text()
	accepted.Apps, accepted.BaseBranch = approved.changed.appNames(), baseBranch
	if err := s.record(ctx, core.AuditMergeRequest, req, accepted); err != nil {
		return Result{}, fmt.Errorf("record accepted merge, so nothing was merged: %w", err)
	}
	if err := s.checkStillApprover(ctx, req.Actor); err != nil {
		return Result{}, s.finish(ctx, req, accepted, outcomeNotMerged, err)
	}
	current, err := v.checkUnchanged(ctx, approved)
	if err != nil {
		return Result{}, s.finish(ctx, req, accepted, outcomeNotMerged, err)
	}
	if current.Merged {
		return s.merged(ctx, v, accepted, landing{commitSHA: current.MergeCommitSHA})
	}

	mergeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mergeTimeout)
	defer cancel()
	sha, err := writer.MergePullRequest(mergeCtx, req.PullRequest, github.MergeRequest{
		SHA:     req.HeadSHA,
		Title:   req.squashTitle(approved.changed.titleNames()),
		Message: req.squashMessage(baseBranch),
		Method:  github.MergeMethodSquash,
	})
	ours := err == nil
	if err != nil {
		result := mergeOutcome(err)
		mergedSHA, merged := writer.MergedAt(ctx, req.PullRequest, req.HeadSHA, s.waitToSettle(result))
		if !merged {
			return Result{}, s.finish(ctx, req, accepted, result, mergeRefusal(err, current.MergeableState))
		}
		sha = mergedSHA
	}
	return s.merged(ctx, v, accepted, landing{commitSHA: sha, ours: ours})
}

var errSettled = errors.New("the outcome is known")

func (s *Service) waitToSettle(result outcome) func(context.Context, time.Duration) error {
	if result == outcomeUnknown {
		return s.wait
	}
	return func(context.Context, time.Duration) error { return errSettled }
}

// landing is a merge as GitHub shows it. ours says that this request made it, and delegated that doorstep made it for any
// request, after checking it for approvedBranch at approvedBase.
type landing struct {
	commitSHA      string
	parentSHA      string
	branch         string
	approvedBranch string
	approvedBase   string
	migration      bool
	ours           bool
	delegated      bool
}

func (s *Service) land(ctx context.Context, v verification, l landing, baseBranch string) (landing, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		read, err := v.readLanding(ctx, l, baseBranch)
		if err == nil {
			return read, nil
		}
		if attempt == landingAttempts || s.wait(ctx, landingDelay) != nil {
			return l, err
		}
	}
}

func (v verification) readLanding(ctx context.Context, l landing, baseBranch string) (landing, error) {
	pr, err := v.pullRequest(ctx)
	if err != nil {
		return l, err
	}
	if !pr.Merged || pr.HeadSHA != v.request.HeadSHA || pr.MergeCommitSHA != l.commitSHA {
		return l, unavailable("GitHub does not show the merge %s yet", l.commitSHA)
	}
	commit, err := v.repository.repo.GitCommit(ctx, l.commitSHA)
	if err != nil {
		return l, unreadable("the merge commit", err)
	}
	l.branch = pr.BaseRef
	l.migration = intake.HasMigrationTrailer(commit.Message)
	l.ours = l.ours || v.request.wrote(commit.Message, baseBranch)
	l.approvedBranch, l.approvedBase, l.delegated = approvedBase(commit.Message, v.request.HeadSHA)
	if l.ours {
		l.approvedBranch, l.delegated = baseBranch, true
	}
	l.parentSHA = firstParent(commit)
	return l, nil
}

func (s *Service) merged(ctx context.Context, v verification, detail auditDetail, l landing) (Result, error) {
	detail.MergeCommitSHA = l.commitSHA
	l, err := s.land(ctx, v, l, detail.BaseBranch)
	if err != nil {
		return Result{}, s.finish(ctx, v.request, detail, outcomeUnverified, &Refusal{
			Code:    CodeUnavailable,
			Message: "the pull request was merged as " + l.commitSHA + ", but which branch received it could not be verified; send the same request again",
			Cause:   err,
		})
	}
	return s.conclude(ctx, v, detail, l)
}

func (s *Service) conclude(ctx context.Context, v verification, detail auditDetail, l landing) (Result, error) {
	req, baseBranch := v.request, detail.BaseBranch
	detail.MergeCommitSHA = l.commitSHA
	detail.MergedOntoSHA, detail.MergedInto = l.parentSHA, l.branch
	switch {
	case l.branch != baseBranch && l.ours:
		return Result{}, s.finish(ctx, req, detail, outcomeWrongBase, s.misplaced(ctx, v, baseBranch, l))
	case l.delegated && l.branch != l.approvedBranch:
		return Result{}, s.finish(ctx, req, detail, outcomeWrongBase, wrongBranch(l.commitSHA, l.branch, l.approvedBranch))
	case l.branch != baseBranch:
		return Result{}, s.finish(ctx, req, detail, outcomeNotMerged, refuse(CodeWrongBase, "someone else merged the pull request into %q", l.branch))
	case l.onOtherBase(detail):
		return Result{}, s.finish(ctx, req, detail, outcomeMovedBase, movedBase(l.commitSHA, l.parentSHA, detail.BaseSHA))
	case l.ours:
		detail.Outcome = outcomeMerged
	default:
		detail.Outcome = outcomeAlreadyMerged
	}
	if err := s.record(ctx, core.AuditMergeResult, req, detail); err != nil {
		s.logger.ErrorContext(ctx, "pull request merged but the result was not recorded",
			slog.Int("pull_request", req.PullRequest), slog.String("merge_commit", l.commitSHA), slog.Any("error", err))
	}
	s.logger.InfoContext(ctx, "delegated merge finished",
		slog.String("repository", req.Repository), slog.Int("pull_request", req.PullRequest), slog.String("head", req.HeadSHA),
		slog.String("merge_commit", l.commitSHA), slog.String("outcome", string(detail.Outcome)), slog.String("actor", req.Actor.String()))
	result := req.result(l)
	result.AlreadyMerged = !l.ours
	return result, nil
}

// onOtherBase reports whether doorstep merged into the checked branch, but onto another commit of it than detail names.
func (l landing) onOtherBase(detail auditDetail) bool {
	return l.delegated && l.branch == detail.BaseBranch && l.parentSHA != detail.BaseSHA
}

func (s *Service) misplaced(ctx context.Context, v verification, expectedBranch string, l landing) error {
	s.logger.ErrorContext(ctx, "delegated merge landed on the wrong branch; undo it there",
		slog.String("repository", v.request.Repository), slog.Int("pull_request", v.request.PullRequest),
		slog.String("merge_commit", l.commitSHA), slog.String("expected_branch", expectedBranch), slog.String("actual_branch", l.branch))
	s.alertOnce(ctx, v.request, alertKey{MergeCommitSHA: l.commitSHA}, core.MisplacedMerge{
		PullRequest:    v.request.PullRequest,
		Commit:         core.Commit{Repository: v.repository.repo.FullName(), SHA: l.commitSHA},
		ExpectedBranch: expectedBranch,
		ActualBranch:   l.branch,
	})
	return refuse(CodeMergedWrongBase, "the pull request was retargeted during the merge, so %s was merged into %q instead of %q; it must be undone there", l.commitSHA, l.branch, expectedBranch)
}

func (s *Service) finish(ctx context.Context, req Request, detail auditDetail, result outcome, err error) error {
	refusal := asRefusal(err)
	s.logger.WarnContext(ctx, "delegated merge did not complete",
		slog.String("repository", req.Repository), slog.Int("pull_request", req.PullRequest), slog.String("outcome", string(result)),
		slog.String("code", string(refusal.Code)), slog.String("error", refusal.Error()))
	detail.Outcome = result
	if auditErr := s.record(ctx, core.AuditMergeResult, req, detail.refusedWith(refusal)); auditErr != nil {
		s.logger.ErrorContext(ctx, "merge result was not recorded; it is settled again later",
			slog.Int("pull_request", req.PullRequest), slog.String("merge_commit", detail.MergeCommitSHA), slog.Any("error", auditErr))
	}
	return refusal
}

func (s *Service) checkStillApprover(ctx context.Context, actor core.Actor) error {
	role, err := s.tokens.APITokenRole(ctx, actor.ID)
	if errors.Is(err, core.ErrNotFound) {
		return refuse(CodeForbidden, "%s was revoked or expired while the pull request was being checked", actor)
	}
	if err != nil {
		return unreadable("the approver's token", err)
	}
	return s.policy.checkApprover(actor, role)
}

func mergeOutcome(err error) outcome {
	if _, answered := errors.AsType[*github.APIError](err); answered && !github.OutcomeUnknown(err) {
		return outcomeNotMerged
	}
	return outcomeUnknown
}

// mergeRefusal says why GitHub did not merge. mergeableState is what GitHub reported before: doorstep tries a branch that is
// behind all the same, because its App may be allowed to bypass that rule.
func mergeRefusal(err error, mergeableState string) error {
	switch {
	case mergeOutcome(err) == outcomeUnknown:
		return &Refusal{Code: CodeUnavailable, Message: "GitHub did not say whether the pull request was merged; send the same request again", Cause: err}
	case github.HasMessage(err, http.StatusConflict, "head branch was modified"):
		return &Refusal{Code: CodeHeadMoved, Message: "the pull request's head changed during the merge", Cause: err}
	case lacksWorkflows(err):
		return &Refusal{Code: CodeWorkflowsNotAllowed, Message: "GitHub refused the merge because it writes a file under .github/workflows and doorstep's GitHub App does not have the Workflows permission", Cause: err}
	case mergeableState == github.MergeableBehind && refusesTheMerge(err):
		return &Refusal{Code: CodeNotMergeable, Message: "GitHub refused the merge while the pull request's branch is behind its base branch, which requires up-to-date branches; update the branch", Cause: err}
	case refusedForGood(err):
		return &Refusal{Code: CodeMergeRejected, Message: "GitHub refused the merge, for example because of branch protection or a disabled squash merge", Cause: err}
	}
	return &Refusal{Code: CodeUnavailable, Message: "GitHub did not merge the pull request, for example because its base branch changed; send the same request again", Cause: err}
}

func refusesTheMerge(err error) bool {
	answer, ok := errors.AsType[*github.APIError](err)
	return ok && (answer.StatusCode == http.StatusMethodNotAllowed || answer.StatusCode == http.StatusUnprocessableEntity)
}

func lacksWorkflows(err error) bool {
	return slices.ContainsFunc([]int{http.StatusForbidden, http.StatusMethodNotAllowed, http.StatusUnprocessableEntity}, func(status int) bool {
		return github.HasMessage(err, status, "without `workflows` permission")
	})
}

// refusedForGood recognises the refusals that repeating the request cannot change. GitHub documents only the status, and
// uses it for passing conditions too, so anything unfamiliar counts as worth another try.
func refusedForGood(err error) bool {
	if github.HasMessage(err, http.StatusForbidden, "not accessible by integration") {
		return true
	}
	for _, status := range []int{http.StatusMethodNotAllowed, http.StatusUnprocessableEntity} {
		if github.HasMessage(err, status, "try the merge again") {
			return false
		}
		for _, phrase := range []string{"not allowed on this repository", "required status check", "approving review", "rule violations", "protected branch"} {
			if github.HasMessage(err, status, phrase) {
				return true
			}
		}
	}
	return false
}

type approval struct {
	pull      github.PullRequest
	following scope
	changed   scope
	workflows bool
	migration bool
}

type verification struct {
	service    *Service
	repository repository
	request    Request
	scope      scope
}

func (v verification) run(ctx context.Context) (approval, error) {
	pr, err := v.pullRequest(ctx)
	if err != nil {
		return approval{}, err
	}
	following := v.scope.following(pr.BaseRef)
	if err := v.checkState(pr, following); err != nil {
		return approval{}, err
	}
	if pr.Merged {
		return approval{pull: pr, following: following}, nil
	}
	if err := v.service.policy.checkAuthorKnown(following, pr.AuthorID); err != nil {
		return approval{}, err
	}
	if err := v.checkBase(ctx, pr.BaseRef); err != nil {
		merged, err := v.mergedMeanwhile(ctx, err)
		if merged {
			return v.run(ctx)
		}
		return approval{}, err
	}
	files, commits, err := v.change(ctx, pr, v.request.BaseSHA)
	if err != nil {
		return approval{}, err
	}
	changed, err := v.service.policy.changed(following, files)
	if err != nil {
		return approval{}, err
	}
	if err := v.service.policy.checkAuthorOfChange(changed, pr.AuthorID); err != nil {
		return approval{}, err
	}
	migration := v.request.Migration || flaggedByAuthor(pr, commits)
	if migration {
		if err := checkMigrationTracked(changed); err != nil {
			return approval{}, err
		}
	}
	if err := v.checkPushes(ctx, pr); err != nil {
		return approval{}, err
	}
	if err := v.checkRequiredChecks(ctx, changed); err != nil {
		return approval{}, err
	}
	return approval{pull: pr, following: following, changed: changed, workflows: changesWorkflows(files), migration: migration}, nil
}

func flaggedByAuthor(pr github.PullRequest, commits []github.CommitInfo) bool {
	return intake.HasMigrationTrailer(pr.Title) || intake.HasMigrationTrailer(pr.Body) ||
		slices.ContainsFunc(commits, func(c github.CommitInfo) bool { return intake.HasMigrationTrailer(c.Message) })
}

func (v verification) pullRequest(ctx context.Context) (github.PullRequest, error) {
	pr, err := v.repository.repo.GetPullRequest(ctx, v.request.PullRequest)
	if github.HasStatus(err, http.StatusNotFound) {
		return github.PullRequest{}, refuse(CodeNotFound, "%s has no pull request #%d", v.request.Repository, v.request.PullRequest)
	}
	if err != nil {
		return github.PullRequest{}, unreadable("the pull request", err)
	}
	if pr.Number != v.request.PullRequest {
		return github.PullRequest{}, unavailable("GitHub answered with pull request #%d", pr.Number)
	}
	return pr, nil
}

func (v verification) checkState(pr github.PullRequest, following scope) error {
	switch {
	case following.empty() && !pr.Merged:
		return wrongBase(pr.BaseRef)
	case pr.HeadSHA != v.request.HeadSHA:
		return refuse(CodeHeadMoved, "the pull request's head is %s, not the approved %s", pr.HeadSHA, v.request.HeadSHA)
	case pr.Merged && pr.MergeCommitSHA == "":
		return unavailable("GitHub does not name the merge commit yet")
	case pr.Merged:
		return nil
	case pr.State != github.PullStateOpen:
		return refuse(CodeClosed, "the pull request is closed")
	case pr.Draft:
		return refuse(CodeDraft, "the pull request is a draft")
	case !strings.EqualFold(pr.HeadRepo, v.repository.repo.FullName()):
		return refuse(CodeFork, "the pull request comes from another repository")
	}
	return nil
}

func wrongBase(branch string) error {
	return refuse(CodeWrongBase, "the pull request merges into %q, which is neither the source.branch of a promoted app nor the branch of a delegated_merge.repositories entry", branch)
}

func (v verification) checkBase(ctx context.Context, branch string) error {
	sha, err := v.repository.client.BranchHead(ctx, v.repository.owner, v.repository.name, branch)
	if err != nil {
		return unreadable("the base branch", err)
	}
	if sha != v.request.BaseSHA {
		return refuse(CodeBaseMoved, "the base branch %s is at %s, not at %s, which the pull request was reviewed against", branch, sha, v.request.BaseSHA)
	}
	return nil
}

func (v verification) change(ctx context.Context, pr github.PullRequest, baseSHA string) ([]github.ChangedFile, []github.CommitInfo, error) {
	own, err := v.repository.client.CommitRange(ctx, v.repository.owner, v.repository.name, baseSHA, pr.HeadSHA, MaxCommits)
	if err != nil {
		return nil, nil, unreadable("the pull request's commits", err)
	}
	if own.Total > MaxCommits || len(own.Commits) != own.Total || own.Total == 0 {
		return nil, nil, refuse(CodeIncompleteChange, "GitHub listed %d of the pull request's %d commits; between 1 and %d can be checked", len(own.Commits), own.Total, MaxCommits)
	}
	if !slices.ContainsFunc(own.Commits, func(c github.CommitInfo) bool { return c.SHA == pr.HeadSHA }) {
		return nil, nil, refuse(CodeIncompleteChange, "the pull request's commits do not include its head")
	}
	if err := checkCommits(own.Commits, pr.AuthorID); err != nil {
		return nil, nil, err
	}
	if err := checkFileList(own.Changes()); err != nil {
		return nil, nil, err
	}
	if len(own.Files) != pr.ChangedFiles {
		return nil, nil, unavailable("GitHub listed %d changed files where the pull request still shows %d", len(own.Files), pr.ChangedFiles)
	}
	effective, err := v.effectOnBase(ctx, pr, baseSHA)
	if err != nil {
		return nil, nil, err
	}
	return slices.Concat(own.Files, effective), own.Commits, nil
}

func (v verification) effectOnBase(ctx context.Context, pr github.PullRequest, baseSHA string) ([]github.ChangedFile, error) {
	switch {
	case pr.Mergeable == nil:
		return nil, unavailable("GitHub is still working out whether the pull request can be merged")
	case !*pr.Mergeable:
		return nil, refuse(CodeNotMergeable, "the pull request conflicts with its base branch")
	case pr.MergeCommitSHA == "":
		return nil, unavailable("GitHub has not prepared the pull request's test merge yet")
	}
	testMerge, err := v.repository.repo.GitCommit(ctx, pr.MergeCommitSHA)
	if err != nil {
		return nil, unreadable("the pull request's test merge", err)
	}
	if !slices.Equal(testMerge.Parents, []string{baseSHA, pr.HeadSHA}) {
		return nil, unavailable("GitHub's test merge of the pull request is out of date")
	}
	effect, err := v.repository.client.CompareFiles(ctx, v.repository.owner, v.repository.name, baseSHA, testMerge.SHA)
	if err != nil {
		return nil, unreadable("what the merge would change", err)
	}
	if effect.Status != github.ComparisonAhead {
		return nil, unavailable("GitHub's test merge is %s of the base branch, not ahead", effect.Status)
	}
	return effect.Files, checkFileList(effect)
}

func checkFileList(change github.FileComparison) error {
	if change.Truncated || len(change.Files) == 0 {
		return refuse(CodeIncompleteChange, "GitHub listed %d changed files; between 1 and %d can be checked", len(change.Files), github.MaxCompareFiles-1)
	}
	return nil
}

func (v verification) checkPushes(ctx context.Context, pr github.PullRequest) error {
	updates, err := v.repository.client.BranchUpdates(ctx, v.repository.owner, v.repository.name, pr.HeadRef)
	if err != nil {
		return unreadable("who pushed the branch", err)
	}
	return checkBranchUpdates(updates, pr.HeadSHA, pr.AuthorID)
}

func (v verification) checkRequiredChecks(ctx context.Context, changed scope) error {
	required, err := requiredChecks(changed)
	if err != nil {
		return err
	}
	evaluation, err := v.service.checks.Checks(ctx, v.repository.repo.FullName(), v.request.HeadSHA, required)
	if err != nil {
		return unreadable("the required checks", err)
	}
	var waiting []string
	for _, check := range evaluation.Checks {
		if check.State != core.ChecksSuccess {
			waiting = append(waiting, check.Name)
		}
	}
	names := strings.Join(waiting, ", ")
	switch evaluation.State {
	case core.ChecksSuccess:
		return nil
	case core.ChecksPending:
		return refuse(CodeChecksPending, "required checks have not all passed on %s: %s", v.request.HeadSHA, names)
	case core.ChecksFailure:
		return refuse(CodeChecksFailed, "required checks failed on %s: %s", v.request.HeadSHA, names)
	}
	return unavailable("the required checks have the unknown state %q", evaluation.State)
}

// mergedMeanwhile reports whether the base branch moved because this very pull request was merged. Otherwise it returns
// what to answer, which is only that the base moved if the pull request is known not to be merged.
func (v verification) mergedMeanwhile(ctx context.Context, baseErr error) (bool, error) {
	if refusal, ok := errors.AsType[*Refusal](baseErr); !ok || refusal.Code != CodeBaseMoved {
		return false, baseErr
	}
	pr, err := v.pullRequest(ctx)
	if err != nil {
		return false, err
	}
	return pr.Merged, baseErr
}

// checkUnchanged is the last thing before the merge. It reads the base branch and the pull request at the same time, so
// that neither answer is older than it has to be. The pull request it returns may have been merged by now.
func (v verification) checkUnchanged(ctx context.Context, approved approval) (github.PullRequest, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	before := approved.pull
	var baseErr error
	var reading sync.WaitGroup
	reading.Go(func() { baseErr = v.checkBase(ctx, before.BaseRef) })
	after, err := v.pullRequest(ctx)
	reading.Wait()
	if err != nil {
		return after, err
	}
	if baseErr != nil && !after.Merged {
		merged, err := v.mergedMeanwhile(ctx, baseErr)
		if !merged {
			return after, err
		}
		if after, err = v.pullRequest(ctx); err != nil {
			return after, err
		}
	}
	switch {
	case after.Merged && after.HeadSHA != v.request.HeadSHA:
		return after, v.checkState(after, approved.following)
	case after.Merged && after.MergeCommitSHA != "":
		return after, nil
	case after.BaseRef != before.BaseRef:
		return after, refuse(CodeWrongBase, "the pull request's base branch changed while it was being checked")
	case after.Merged:
		return after, unavailable("the pull request was merged while it was being checked")
	case after.Title != before.Title || after.Body != before.Body:
		return after, unavailable("the pull request's title or description changed while it was being checked")
	}
	return after, v.checkState(after, approved.following)
}
