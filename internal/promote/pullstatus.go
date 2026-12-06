package promote

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const (
	MaxOpenPullRequests = 100
	MaxNewHeadsPerRound = 10
	FailedReadBackoff   = 15 * time.Minute
	shortSHALength      = 12
	markWarnInterval    = time.Hour
)

type PullStatuses interface {
	OpenPullRequests(ctx context.Context, repository, base string, limit int) ([]github.PullRequest, error)
	CreateCommitStatus(ctx context.Context, repository, sha string, req github.CommitStatusRequest) error
}

type ContentBlocks interface {
	ActiveContentBlocks(ctx context.Context, t core.Target) ([]core.Block, error)
}

func BlockedStatusContext(app string) string {
	return core.StatusContextPrefix + app + "/blocked"
}

type pullRead struct {
	touches bool
	full    bool
	changes core.Content
	err     error
	retry   time.Time
}

func (r pullRead) merged(main core.Content) core.Content {
	if r.full {
		return r.changes
	}
	out := maps.Clone(main)
	for path, blob := range r.changes {
		if blob == "" {
			delete(out, path)
		} else {
			out[path] = blob
		}
	}
	return out
}

type appMarks struct {
	mainHead string
	main     core.Content
	reads    map[string]pullRead
	posted   map[string]github.CommitStatusRequest
}

func (m *appMarks) keep(pulls []github.PullRequest) {
	open := make(map[string]bool, len(pulls))
	for _, pr := range pulls {
		open[pr.HeadSHA] = true
	}
	maps.DeleteFunc(m.reads, func(sha string, _ pullRead) bool { return !open[sha] })
	maps.DeleteFunc(m.posted, func(sha string, _ github.CommitStatusRequest) bool { return !open[sha] })
}

type pullMarks struct {
	mu   sync.Mutex
	apps map[core.Target]*appMarks
}

func (p *pullMarks) app(t core.Target) *appMarks {
	m, ok := p.apps[t]
	if !ok {
		m = &appMarks{reads: map[string]pullRead{}, posted: map[string]github.CommitStatusRequest{}}
		p.apps[t] = m
	}
	return m
}

type openPulls struct {
	pulls []github.PullRequest
	err   error
}

func (s *Service) MarkPullRequests(ctx context.Context) error {
	if s.pullStatuses == nil || s.contentBlocks == nil {
		return nil
	}
	s.marks.mu.Lock()
	defer s.marks.mu.Unlock()
	var errs []error
	listed := map[string]openPulls{}
	for _, t := range s.order {
		app := s.apps[t]
		if !app.Statuses {
			continue
		}
		key := app.repository() + "\x00" + app.Branch.Main
		open, ok := listed[key]
		if !ok {
			open.pulls, open.err = s.pullStatuses.OpenPullRequests(ctx, app.Branch.Repository, app.Branch.Main, MaxOpenPullRequests)
			listed[key] = open
		}
		if open.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t, open.err))
			continue
		}
		marks := s.marks.app(t)
		marks.keep(open.pulls)
		if err := s.markApp(ctx, app, marks, open.pulls); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) markApp(ctx context.Context, app App, m *appMarks, pulls []github.PullRequest) error {
	blocks, err := s.contentBlocks.ActiveContentBlocks(ctx, app.Target)
	if err != nil {
		return err
	}
	if err := s.readMain(ctx, app, m); err != nil {
		return err
	}
	var errs []error
	budget := MaxNewHeadsPerRound
	for _, pr := range pulls {
		if core.ValidateCommitSHA(pr.HeadSHA) != nil || core.ValidateCommitSHA(pr.BaseSHA) != nil {
			continue
		}
		read, ok := m.reads[pr.HeadSHA]
		if !ok || (read.err != nil && !s.now().Before(read.retry)) {
			if budget == 0 {
				continue
			}
			budget--
			read = s.readPull(ctx, app, pr)
			m.reads[pr.HeadSHA] = read
			if read.err != nil {
				errs = append(errs, fmt.Errorf("pull request #%d: %w", pr.Number, read.err))
			}
		}
		if read.err != nil || !read.touches {
			continue
		}
		req := s.blockedStatus(app, blocks, read.merged(m.main))
		if m.posted[pr.HeadSHA] == req {
			continue
		}
		if err := s.pullStatuses.CreateCommitStatus(ctx, app.Branch.Repository, pr.HeadSHA, req); err != nil {
			errs = append(errs, fmt.Errorf("pull request #%d: %w", pr.Number, err))
			break
		}
		m.posted[pr.HeadSHA] = req
	}
	return errors.Join(errs...)
}

func (s *Service) readMain(ctx context.Context, app App, m *appMarks) error {
	head, err := s.git.BranchHead(ctx, app.Branch.Repository, app.Branch.Main)
	if err != nil {
		return err
	}
	if head == "" {
		return fmt.Errorf("branch %s of %s does not exist", app.Branch.Main, app.Branch.Repository)
	}
	if head == m.mainHead {
		return nil
	}
	content, err := s.Content(ctx, app.Target, head)
	if err != nil {
		return err
	}
	m.mainHead, m.main = head, content
	return nil
}

func (s *Service) readPull(ctx context.Context, app App, pr github.PullRequest) pullRead {
	read, err := s.pullChanges(ctx, app, pr)
	if err != nil {
		return pullRead{err: err, retry: s.now().Add(FailedReadBackoff)}
	}
	return read
}

func (s *Service) pullChanges(ctx context.Context, app App, pr github.PullRequest) (pullRead, error) {
	comparison, err := s.pullCompare(ctx, app.Branch.Repository, pr.BaseSHA, pr.HeadSHA)
	if err != nil {
		return pullRead{}, err
	}
	if comparison.Truncated {
		content, err := s.Content(ctx, app.Target, pr.HeadSHA)
		return pullRead{touches: true, full: true, changes: content}, err
	}
	changes := core.Content{}
	for _, f := range comparison.Files {
		if f.PreviousPath != "" && app.counts(f.PreviousPath) {
			changes[f.PreviousPath] = ""
		}
		if app.counts(f.Path) {
			changes[f.Path] = ""
		}
	}
	if len(changes) == 0 {
		return pullRead{}, nil
	}
	commit, err := s.trees.ReadCommit(ctx, app.Branch, pr.HeadSHA)
	if err != nil {
		return pullRead{}, err
	}
	for path := range changes {
		entry, found, err := s.lookup(ctx, app, commit.Tree, path)
		if err != nil {
			return pullRead{}, err
		}
		if found && entry.Type == github.TreeTypeBlob {
			changes[path] = entry.SHA
		}
	}
	return pullRead{touches: true, changes: changes}, nil
}

func (s *Service) blockedStatus(app App, blocks []core.Block, content core.Content) github.CommitStatusRequest {
	req := github.CommitStatusRequest{
		State:       github.CommitStatusSuccess,
		Context:     BlockedStatusContext(app.Target.App),
		Description: "No doorstep block holds this change",
	}
	if s.appURL != nil {
		req.TargetURL = s.appURL(app.Target.App)
	}
	for _, b := range blocks {
		if b.Holds(content) {
			req.State = github.CommitStatusFailure
			req.Description = fmt.Sprintf("Block %d holds the change of %s; %s will not promote this until a blocked file changes or the block is cleared",
				b.ID, shortSHA(b.Commit.SHA), app.Target.App)
			break
		}
	}
	return req
}

func shortSHA(sha string) string {
	return sha[:min(len(sha), shortSHALength)]
}
