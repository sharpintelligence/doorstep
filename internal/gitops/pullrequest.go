package gitops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const (
	maxRestarts       = 3
	mergeWriteTimeout = 30 * time.Second
	recheckTimeout    = 30 * time.Second
	recheckAttempts   = 3
	recheckDelay      = 2 * time.Second
	supersededMarker  = "Closed by doorstep: the pin conflicted with the base branch, so doorstep opened it again from the current base."
)

var (
	errRestart        = errors.New("pull request must be opened again")
	errNotShownMerged = errors.New("GitHub does not show it as merged")
)

type pullRun struct {
	w       *Writer
	repo    *github.Repo
	req     Request
	head    string
	desired pinState
	path    string
}

func (w *Writer) pinPullRequest(ctx context.Context, repo *github.Repo, req Request) (Result, error) {
	runCtx, cancel := context.WithTimeoutCause(ctx, w.opts.MergeTimeout, ErrMergeTimeout)
	defer cancel()
	run := &pullRun{w: w, repo: repo, req: req, head: req.headBranch(), desired: req.desired()}
	if req.PullRequest != 0 {
		if err := run.settle(ctx, req.PullRequest, false); err != nil {
			return Result{}, err
		}
	}
	for restarts := 0; ; restarts++ {
		result, err := run.once(runCtx)
		switch {
		case err == nil:
			return result, nil
		case errors.Is(err, ErrPullRequestMisplaced), errors.Is(err, ErrMergeUnverified):
			return Result{}, err
		case ctx.Err() == nil && errors.Is(context.Cause(runCtx), ErrMergeTimeout):
			return Result{}, fmt.Errorf("%w: %s not merged within %s: %w", ErrMergeTimeout, run.head, w.opts.MergeTimeout, err)
		case errors.Is(err, errRestart) && restarts < maxRestarts:
			w.logger.InfoContext(ctx, "pin pull request restarted", slog.String("app", req.Target.App), slog.String("branch", run.head))
		case errors.Is(err, errRestart):
			return Result{}, fmt.Errorf("%w: pull request from %s opened %d times", ErrConflict, run.head, restarts+1)
		default:
			return Result{}, err
		}
	}
}

func (r *pullRun) once(ctx context.Context) (Result, error) {
	t := r.req.Target
	base, current, err := r.w.load(ctx, r.repo, t, t.Branch)
	if err != nil {
		return Result{}, err
	}
	r.path = base.Path
	pulls, err := r.repo.ListPullRequestsFrom(ctx, r.head)
	if err != nil {
		return Result{}, err
	}
	pulls, err = r.intoBase(ctx, pulls)
	if err != nil {
		return Result{}, err
	}
	existing, err := pickPull(pulls)
	if err != nil {
		return Result{}, err
	}
	if current == r.desired {
		return r.alreadyPinned(ctx, existing)
	}
	if existing != nil && existing.Merged {
		if !r.req.Repin {
			return Result{}, fmt.Errorf("%w: #%d was merged as %s, but %s no longer holds %s",
				ErrPinOverwritten, existing.Number, existing.MergeCommitSHA, t.Branch, r.req.Digest)
		}
		existing = nil
	}
	previous := t.digestOf(current.value)
	expected, err := writePin(t, base.Content, r.desired)
	if err != nil {
		return Result{}, err
	}
	subject, body, err := r.w.message(r.req, previous)
	if err != nil {
		return Result{}, err
	}
	if existing == nil {
		if err := r.ensureBranch(ctx); err != nil {
			return Result{}, err
		}
	}
	if err := r.syncHead(ctx, expected, subject+"\n\n"+body); err != nil {
		return Result{}, err
	}
	if existing != nil {
		return r.poll(ctx, existing.Number)
	}
	number, err := r.open(ctx, subject, body)
	if err != nil {
		return Result{}, err
	}
	return r.poll(ctx, number)
}

func (r *pullRun) open(ctx context.Context, subject, body string) (int, error) {
	t := r.req.Target
	pr, err := r.repo.CreatePullRequest(ctx, github.NewPullRequest{Title: subject, Body: body, Head: r.head, Base: t.Branch})
	if errors.Is(err, github.ErrPullRequestExists) {
		pulls, listErr := r.repo.ListPullRequests(ctx, r.head, t.Branch)
		if listErr != nil {
			return 0, listErr
		}
		for _, p := range pulls {
			if p.State == github.PullStateOpen {
				r.w.logger.InfoContext(ctx, "pin pull request adopted", slog.String("app", t.App), slog.Int("pull_request", p.Number))
				return p.Number, nil
			}
		}
	}
	if err != nil {
		return 0, err
	}
	r.w.logger.InfoContext(ctx, "pin pull request opened",
		slog.String("app", t.App), slog.Int("pull_request", pr.Number), slog.String("url", pr.HTMLURL))
	return pr.Number, nil
}

func (r *pullRun) alreadyPinned(ctx context.Context, existing *github.PullRequest) (Result, error) {
	result, err := r.w.alreadyPinned(ctx, r.repo, r.req, r.path)
	if err != nil {
		return Result{}, err
	}
	if existing != nil {
		if existing.Merged {
			result.PullRequest = existing.Number
		} else if existing.State == github.PullStateOpen {
			if err := r.repo.ClosePullRequest(ctx, existing.Number); err != nil {
				r.w.logger.WarnContext(ctx, "close redundant pin pull request", slog.Int("pull_request", existing.Number), slog.Any("error", err))
			}
		}
	}
	r.deleteBranch(ctx)
	return result, nil
}

func (r *pullRun) ensureBranch(ctx context.Context) error {
	sha, err := r.repo.BranchSHA(ctx, r.req.Target.Branch)
	if err != nil {
		return err
	}
	err = r.repo.CreateBranch(ctx, r.head, sha)
	if errors.Is(err, github.ErrRefExists) {
		return r.repo.ResetBranch(ctx, r.head, sha)
	}
	return err
}

func (r *pullRun) syncHead(ctx context.Context, expected []byte, message string) error {
	return r.w.retryConflicts(ctx, "commit to "+r.head, func() error {
		file, err := r.repo.GetFile(ctx, r.path, r.head)
		switch {
		case github.HasStatus(err, http.StatusNotFound):
			file = github.File{}
		case err != nil:
			return err
		case bytes.Equal(file.Content, expected):
			return nil
		}
		_, err = r.repo.PutFile(ctx, github.PutFileRequest{
			Path:    r.path,
			Branch:  r.head,
			Message: message,
			Content: expected,
			SHA:     file.SHA,
		})
		if outcomeUnknown(err) && r.headHolds(ctx, expected) {
			return nil
		}
		return err
	})
}

func (r *pullRun) headHolds(ctx context.Context, expected []byte) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recheckTimeout)
	defer cancel()
	file, err := r.repo.GetFile(ctx, r.path, r.head)
	return err == nil && bytes.Equal(file.Content, expected)
}

func (r *pullRun) poll(ctx context.Context, number int) (Result, error) {
	for {
		pr, err := r.repo.GetPullRequest(ctx, number)
		if err != nil {
			return Result{}, err
		}
		if err := r.checkBase(pr); err != nil {
			return Result{}, err
		}
		switch {
		case pr.Merged:
			r.deleteBranch(ctx)
			return Result{}, fmt.Errorf("pull request #%d was merged by someone else: %w", number, errRestart)
		case pr.State != github.PullStateOpen:
			return Result{}, fmt.Errorf("%w: #%d %s", ErrPullRequestClosed, number, pr.HTMLURL)
		case pr.MergeableState == github.MergeableDirty:
			r.supersede(ctx, pr)
			return Result{}, fmt.Errorf("pull request #%d conflicts with %s: %w", number, r.req.Target.Branch, errRestart)
		case pr.MergeableState == github.MergeableBehind:
			if err := r.updateBranch(ctx, pr); err != nil {
				return Result{}, err
			}
		default:
			result, merged, err := r.tryMerge(ctx, pr)
			if err != nil || merged {
				return result, err
			}
		}
		if err := r.w.opts.Wait(ctx, r.w.opts.PollInterval); err != nil {
			return Result{}, err
		}
	}
}

func (r *pullRun) intoBase(ctx context.Context, pulls []github.PullRequest) ([]github.PullRequest, error) {
	var into []github.PullRequest
	for _, pr := range pulls {
		if pr.BaseRef == r.req.Target.Branch {
			into = append(into, pr)
			continue
		}
		if !pr.Merged && pr.State != github.PullStateOpen {
			continue
		}
		changed, err := r.baseChanged(ctx, pr)
		if err != nil {
			return nil, err
		}
		if !changed {
			continue
		}
		state := "merges"
		if pr.Merged {
			state = "was merged"
		}
		return nil, fmt.Errorf("%w: #%d from %s %s into %s, not %s; check in its timeline whether it was this deployment's pin before changing anything there",
			ErrPullRequestRetargeted, pr.Number, r.head, state, pr.BaseRef, r.req.Target.Branch)
	}
	return into, nil
}

func (r *pullRun) baseChanged(ctx context.Context, pr github.PullRequest) (bool, error) {
	changed, err := r.repo.BaseChanged(ctx, pr.Number)
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusGone} {
		if github.HasStatus(err, status) {
			r.w.logger.WarnContext(ctx, "events of a pull request into another branch cannot be read; ignoring it",
				slog.Int("pull_request", pr.Number), slog.String("base", pr.BaseRef), slog.Any("error", err))
			return false, nil
		}
	}
	return changed, err
}

func (r *pullRun) checkOnlyPin(ctx context.Context, pr github.PullRequest) error {
	base, err := r.repo.BranchSHA(ctx, r.req.Target.Branch)
	if err != nil {
		return err
	}
	change, err := r.repo.CompareFiles(ctx, base, pr.HeadSHA)
	if err != nil {
		return err
	}
	if change.Truncated || len(change.Files) != 1 || change.Files[0] != (github.ChangedFile{Path: r.path}) {
		return fmt.Errorf("%w: #%d would bring %d files to %s; doorstep only changes %s", ErrPullRequestTampered, pr.Number, len(change.Files), r.req.Target.Branch, r.path)
	}
	return nil
}

func (r *pullRun) checkBase(pr github.PullRequest) error {
	branch := r.req.Target.Branch
	switch {
	case pr.BaseRef == branch:
		return nil
	case pr.Merged:
		return fmt.Errorf("%w: #%d was merged as %s into %s instead of %s; undo it there", ErrPullRequestMisplaced, pr.Number, pr.MergeCommitSHA, pr.BaseRef, branch)
	}
	return fmt.Errorf("%w: #%d now merges into %s instead of %s", ErrPullRequestTampered, pr.Number, pr.BaseRef, branch)
}

func (r *pullRun) updateBranch(ctx context.Context, pr github.PullRequest) error {
	err := r.repo.UpdatePullRequestBranch(ctx, pr.Number, pr.HeadSHA)
	switch {
	case err == nil:
		return nil
	case github.HasMessage(err, http.StatusUnprocessableEntity, "merge conflict"):
		r.supersede(ctx, pr)
		return fmt.Errorf("pull request #%d conflicts with %s: %w", pr.Number, r.req.Target.Branch, errRestart)
	case github.HasMessage(err, http.StatusUnprocessableEntity, "expected head sha"),
		github.HasMessage(err, http.StatusUnprocessableEntity, "no new commits"),
		github.HasMessage(err, http.StatusUnprocessableEntity, "up to date"):
		r.w.logger.DebugContext(ctx, "pin pull request branch already moved", slog.Int("pull_request", pr.Number), slog.Any("error", err))
		return nil
	default:
		return err
	}
}

func (r *pullRun) tryMerge(ctx context.Context, pr github.PullRequest) (Result, bool, error) {
	t := r.req.Target
	if !strings.EqualFold(pr.HeadRepo, r.repo.FullName()) {
		return Result{}, false, fmt.Errorf("%w: #%d comes from %q, not %s", ErrPullRequestTampered, pr.Number, pr.HeadRepo, r.repo.FullName())
	}
	base, current, err := r.w.loadAt(ctx, r.repo, t, r.path, t.Branch)
	if err != nil {
		return Result{}, false, err
	}
	if current == r.desired {
		return Result{}, false, fmt.Errorf("%s already holds the pin: %w", t.Branch, errRestart)
	}
	if err := r.checkOnlyPin(ctx, pr); err != nil {
		return Result{}, false, err
	}
	expected, err := writePin(t, base.Content, r.desired)
	if err != nil {
		return Result{}, false, err
	}
	previous := t.digestOf(current.value)
	subject, body, err := r.w.message(r.req, previous)
	if err != nil {
		return Result{}, false, err
	}
	head, err := r.repo.GetFile(ctx, r.path, pr.HeadSHA)
	if err != nil {
		return Result{}, false, err
	}
	if !bytes.Equal(head.Content, expected) {
		r.w.logger.InfoContext(ctx, "pin pull request differs from the expected edit, rewriting it",
			slog.String("app", t.App), slog.Int("pull_request", pr.Number))
		return Result{}, false, r.syncHead(ctx, expected, subject+"\n\n"+body)
	}
	if r.req.MergeRequested != nil {
		if err := r.req.MergeRequested(ctx, pr.Number); err != nil {
			return Result{}, false, err
		}
	}
	latest, err := r.repo.GetPullRequest(ctx, pr.Number)
	if err != nil {
		return Result{}, false, err
	}
	if err := r.checkBase(latest); err != nil {
		return Result{}, false, err
	}
	if latest.State != github.PullStateOpen || latest.HeadSHA != pr.HeadSHA {
		return Result{}, false, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mergeWriteTimeout)
	defer cancel()
	sha, err := r.repo.MergePullRequest(ctx, pr.Number, github.MergeRequest{
		SHA:     pr.HeadSHA,
		Title:   subject,
		Message: body,
		Method:  github.MergeMethodSquash,
	})
	if github.HasStatus(err, http.StatusMethodNotAllowed) || github.HasStatus(err, http.StatusConflict) {
		r.w.logger.DebugContext(ctx, "pin pull request not mergeable yet", slog.Int("pull_request", pr.Number), slog.Any("error", err))
		return Result{}, false, nil
	}
	if outcomeUnknown(err) {
		sha, err = r.mergedAs(ctx, pr.Number, pr.HeadSHA, err)
	}
	if err != nil {
		return Result{}, false, err
	}
	if err := r.settle(ctx, pr.Number, true); err != nil {
		return Result{}, false, err
	}
	r.deleteBranch(ctx)
	return Result{
		Commit:      core.Commit{Repository: r.repo.FullName(), SHA: sha},
		Previous:    previous,
		Changed:     true,
		PullRequest: pr.Number,
	}, true, nil
}

func (r *pullRun) mergedAs(ctx context.Context, number int, headSHA string, mergeErr error) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recheckTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		pr, err := r.repo.GetPullRequest(ctx, number)
		switch {
		case err == nil && pr.Merged && pr.MergeCommitSHA != "" && pr.HeadSHA == headSHA:
			r.w.logger.InfoContext(ctx, "pin pull request merged despite the merge request failing",
				slog.Int("pull_request", number), slog.Any("error", mergeErr))
			return pr.MergeCommitSHA, nil
		case err == nil && pr.State != github.PullStateOpen:
			return "", mergeErr
		}
		if attempt == recheckAttempts || r.w.opts.Wait(ctx, recheckDelay) != nil {
			if err != nil {
				return "", unverified(number, errors.Join(mergeErr, err))
			}
			return "", mergeErr
		}
	}
}

// settle reads where a pull request whose merge was requested ended up. It is an error when it is not in gitops.branch, and
// ErrMergeUnverified when GitHub cannot tell.
func (r *pullRun) settle(ctx context.Context, number int, merged bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recheckTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		pr, err := r.repo.GetPullRequest(ctx, number)
		switch {
		case err == nil && (pr.Merged || !merged && pr.State == github.PullStateOpen):
			return r.checkBase(pr)
		case err == nil && !merged:
			return nil
		}
		if attempt == recheckAttempts || r.w.opts.Wait(ctx, recheckDelay) != nil {
			return unverified(number, cmp.Or(err, errNotShownMerged))
		}
	}
}

func (r Request) unsettled(err error) error {
	if r.PullRequest == 0 {
		return err
	}
	return unverified(r.PullRequest, err)
}

func unverified(number int, cause error) error {
	return fmt.Errorf("%w: #%d: %w", ErrMergeUnverified, number, cause)
}

func outcomeUnknown(err error) bool {
	var apiErr *github.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode >= http.StatusInternalServerError
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

func (r *pullRun) supersede(ctx context.Context, pr github.PullRequest) {
	update := github.PullRequestUpdate{State: github.PullStateClosed, Body: strings.TrimSpace(pr.Body + "\n\n" + supersededMarker)}
	if _, err := r.repo.UpdatePullRequest(ctx, pr.Number, update); err != nil {
		r.w.logger.WarnContext(ctx, "close conflicting pin pull request", slog.Int("pull_request", pr.Number), slog.Any("error", err))
	}
	r.deleteBranch(ctx)
}

func (r *pullRun) deleteBranch(ctx context.Context) {
	if err := r.repo.DeleteBranch(ctx, r.head); err != nil && !errors.Is(err, github.ErrRefNotFound) {
		r.w.logger.WarnContext(ctx, "delete pin branch", slog.String("branch", r.head), slog.Any("error", err))
	}
}

func pickPull(pulls []github.PullRequest) (*github.PullRequest, error) {
	for i := range pulls {
		if pulls[i].State == github.PullStateOpen {
			return &pulls[i], nil
		}
	}
	for i := range pulls {
		if pulls[i].Merged {
			return &pulls[i], nil
		}
	}
	for _, p := range pulls {
		if !strings.Contains(p.Body, supersededMarker) {
			return nil, fmt.Errorf("%w: #%d %s", ErrPullRequestClosed, p.Number, p.HTMLURL)
		}
	}
	return nil, nil
}

func (w *Writer) Abandon(ctx context.Context, req Request) error {
	if err := req.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if req.Target.Mode != ModePullRequest {
		return nil
	}
	repo, err := w.repos.Repo(ctx, req.Target.Owner, req.Target.Repo, github.WriteGitOps)
	if err != nil {
		return req.unsettled(err)
	}
	if req.PullRequest != 0 {
		run := &pullRun{w: w, repo: repo, req: req}
		if err := run.settle(ctx, req.PullRequest, false); err != nil && !errors.Is(err, ErrPullRequestTampered) {
			return err
		}
	}
	head := req.headBranch()
	pulls, err := repo.ListPullRequests(ctx, head, req.Target.Branch)
	if err != nil {
		return err
	}
	for _, p := range pulls {
		if p.State == github.PullStateOpen {
			if err := repo.ClosePullRequest(ctx, p.Number); err != nil {
				return err
			}
		}
	}
	if err := repo.DeleteBranch(ctx, head); err != nil && !errors.Is(err, github.ErrRefNotFound) {
		return err
	}
	return nil
}
