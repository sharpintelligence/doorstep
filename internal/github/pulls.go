package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	PullStateOpen   = "open"
	PullStateClosed = "closed"

	MergeMethodSquash = "squash"

	MergeableBehind = "behind"
	MergeableDirty  = "dirty"

	maxPullsPerPage = 100

	mergeRecheckTimeout  = 30 * time.Second
	mergeRecheckAttempts = 3
	mergeRecheckDelay    = 2 * time.Second
)

type PullRequest struct {
	Number         int
	AuthorID       int64
	State          string
	Draft          bool
	Merged         bool
	Mergeable      *bool
	MergeableState string
	MergeCommitSHA string
	HeadRef        string
	HeadSHA        string
	HeadRepo       string
	BaseRef        string
	Title          string
	Body           string
	HTMLURL        string
	ChangedFiles   int
}

type NewPullRequest struct {
	Title string
	Body  string
	Head  string
	Base  string
}

type PullRequestUpdate struct {
	State string `json:"state,omitempty"`
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
}

type MergeRequest struct {
	SHA     string
	Title   string
	Message string
	Method  string
}

type pullResponse struct {
	Number         int             `json:"number"`
	State          string          `json:"state"`
	Draft          bool            `json:"draft"`
	Merged         bool            `json:"merged"`
	MergedAt       *string         `json:"merged_at"`
	Mergeable      *bool           `json:"mergeable"`
	MergeableState string          `json:"mergeable_state"`
	MergeCommitSHA *string         `json:"merge_commit_sha"`
	Title          string          `json:"title"`
	Body           *string         `json:"body"`
	HTMLURL        string          `json:"html_url"`
	ChangedFiles   int             `json:"changed_files"`
	User           accountResponse `json:"user"`
	Head           struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (p pullResponse) toPullRequest() PullRequest {
	pr := PullRequest{
		Number:         p.Number,
		AuthorID:       p.User.ID,
		State:          p.State,
		Draft:          p.Draft,
		Merged:         p.Merged || p.MergedAt != nil,
		Mergeable:      p.Mergeable,
		MergeableState: p.MergeableState,
		HeadRef:        p.Head.Ref,
		HeadSHA:        p.Head.SHA,
		BaseRef:        p.Base.Ref,
		Title:          p.Title,
		HTMLURL:        p.HTMLURL,
		ChangedFiles:   p.ChangedFiles,
	}
	if p.MergeCommitSHA != nil {
		pr.MergeCommitSHA = *p.MergeCommitSHA
	}
	if p.Body != nil {
		pr.Body = *p.Body
	}
	if p.Head.Repo != nil {
		pr.HeadRepo = p.Head.Repo.FullName
	}
	return pr
}

func (r *Repo) ListPullRequests(ctx context.Context, head, base string) ([]PullRequest, error) {
	if err := validateRef(head); err != nil {
		return nil, err
	}
	if err := validateRef(base); err != nil {
		return nil, err
	}
	return r.listPullRequests(ctx, head, url.Values{"base": {base}})
}

// ListPullRequestsFrom lists the pull requests from a branch into any base, newest first.
func (r *Repo) ListPullRequestsFrom(ctx context.Context, head string) ([]PullRequest, error) {
	if err := validateRef(head); err != nil {
		return nil, err
	}
	return r.listPullRequests(ctx, head, url.Values{})
}

func (r *Repo) listPullRequests(ctx context.Context, head string, query url.Values) ([]PullRequest, error) {
	query.Set("state", "all")
	query.Set("head", r.owner+":"+head)
	query.Set("sort", "created")
	query.Set("direction", "desc")
	query.Set("per_page", strconv.Itoa(maxPullsPerPage))
	var out []pullResponse
	if err := r.do(ctx, http.MethodGet, r.endpoint("pulls"), query, nil, &out); err != nil {
		return nil, fmt.Errorf("list pull requests from %s in %s: %w", head, r.FullName(), err)
	}
	pulls := make([]PullRequest, 0, len(out))
	for _, p := range out {
		pulls = append(pulls, p.toPullRequest())
	}
	return pulls, nil
}

func (r *Repo) CreatePullRequest(ctx context.Context, req NewPullRequest) (PullRequest, error) {
	if err := validateRef(req.Head); err != nil {
		return PullRequest{}, err
	}
	if err := validateRef(req.Base); err != nil {
		return PullRequest{}, err
	}
	if req.Title == "" {
		return PullRequest{}, errors.New("create pull request: title is required")
	}
	body := struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Head  string `json:"head"`
		Base  string `json:"base"`
	}{Title: req.Title, Body: req.Body, Head: req.Head, Base: req.Base}
	var out pullResponse
	if err := r.do(ctx, http.MethodPost, r.endpoint("pulls"), nil, body, &out); err != nil {
		if HasMessage(err, http.StatusUnprocessableEntity, "already exists") {
			return PullRequest{}, fmt.Errorf("%w: from %s to %s in %s: %w", ErrPullRequestExists, req.Head, req.Base, r.FullName(), err)
		}
		return PullRequest{}, fmt.Errorf("create pull request from %s to %s in %s: %w", req.Head, req.Base, r.FullName(), err)
	}
	return out.toPullRequest(), nil
}

func (r *Repo) GetPullRequest(ctx context.Context, number int) (PullRequest, error) {
	var out pullResponse
	if err := r.do(ctx, http.MethodGet, r.pullEndpoint(number), nil, nil, &out); err != nil {
		return PullRequest{}, fmt.Errorf("get pull request #%d in %s: %w", number, r.FullName(), err)
	}
	return out.toPullRequest(), nil
}

func (r *Repo) UpdatePullRequest(ctx context.Context, number int, update PullRequestUpdate) (PullRequest, error) {
	var out pullResponse
	if err := r.do(ctx, http.MethodPatch, r.pullEndpoint(number), nil, update, &out); err != nil {
		return PullRequest{}, fmt.Errorf("update pull request #%d in %s: %w", number, r.FullName(), err)
	}
	return out.toPullRequest(), nil
}

func (r *Repo) ClosePullRequest(ctx context.Context, number int) error {
	_, err := r.UpdatePullRequest(ctx, number, PullRequestUpdate{State: PullStateClosed})
	return err
}

func (r *Repo) MergePullRequest(ctx context.Context, number int, req MergeRequest) (string, error) {
	if req.SHA == "" {
		return "", errors.New("merge pull request: head sha is required")
	}
	body := struct {
		CommitTitle   string `json:"commit_title,omitempty"`
		CommitMessage string `json:"commit_message,omitempty"`
		SHA           string `json:"sha"`
		MergeMethod   string `json:"merge_method,omitempty"`
	}{CommitTitle: req.Title, CommitMessage: req.Message, SHA: req.SHA, MergeMethod: req.Method}
	var out struct {
		SHA    string `json:"sha"`
		Merged bool   `json:"merged"`
	}
	if err := r.do(ctx, http.MethodPut, r.pullEndpoint(number)+"/merge", nil, body, &out); err != nil {
		return "", fmt.Errorf("merge pull request #%d in %s: %w", number, r.FullName(), err)
	}
	if !out.Merged || out.SHA == "" {
		return "", fmt.Errorf("merge pull request #%d in %s: not merged", number, r.FullName())
	}
	return out.SHA, nil
}

// OutcomeUnknown reports whether a failed write may have taken effect at GitHub all the same.
func OutcomeUnknown(err error) bool {
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		return apiErr.StatusCode >= http.StatusInternalServerError
	}
	_, ok := errors.AsType[*url.Error](err)
	return ok
}

// MergedAt reads a pull request until it shows whether it was merged with the given head, and returns the merge commit.
// It outlives the cancellation of ctx, so that a merge request with an unknown outcome is settled.
func (r *Repo) MergedAt(ctx context.Context, number int, headSHA string, wait func(context.Context, time.Duration) error) (string, bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mergeRecheckTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		pr, err := r.GetPullRequest(ctx, number)
		switch {
		case err == nil && pr.Merged && pr.MergeCommitSHA != "" && pr.HeadSHA == headSHA:
			return pr.MergeCommitSHA, true
		case err == nil && pr.State != PullStateOpen, attempt == mergeRecheckAttempts:
			return "", false
		}
		if wait(ctx, mergeRecheckDelay) != nil {
			return "", false
		}
	}
}

func (r *Repo) UpdatePullRequestBranch(ctx context.Context, number int, expectedHeadSHA string) error {
	body := struct {
		ExpectedHeadSHA string `json:"expected_head_sha"`
	}{ExpectedHeadSHA: expectedHeadSHA}
	if err := r.do(ctx, http.MethodPut, r.pullEndpoint(number)+"/update-branch", nil, body, nil); err != nil {
		return fmt.Errorf("update branch of pull request #%d in %s: %w", number, r.FullName(), err)
	}
	return nil
}

func (c *Client) OpenPullRequests(ctx context.Context, owner, repo, base string, limit int) ([]PullRequest, error) {
	if err := validateRef(base); err != nil {
		return nil, err
	}
	p, err := repoPath(owner, repo, "pulls")
	if err != nil {
		return nil, err
	}
	limit = min(max(limit, 1), maxPullsPerPage)
	query := url.Values{
		"state":     {PullStateOpen},
		"base":      {base},
		"sort":      {"updated"},
		"direction": {"desc"},
		"per_page":  {strconv.Itoa(limit)},
	}
	var out []pullResponse
	if err := c.Do(ctx, http.MethodGet, p+"?"+query.Encode(), nil, &out); err != nil {
		return nil, fmt.Errorf("list open pull requests into %s in %s/%s: %w", base, owner, repo, err)
	}
	pulls := make([]PullRequest, 0, min(len(out), limit))
	for _, pr := range out[:min(len(out), limit)] {
		pulls = append(pulls, pr.toPullRequest())
	}
	return pulls, nil
}

func (r *Repo) pullEndpoint(number int) string {
	return r.endpoint("pulls", strconv.Itoa(number))
}
