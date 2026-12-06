package promote

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const (
	MaxOpenPullRequests = 100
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

type pullKey struct {
	target core.Target
	sha    string
}

type pullRead struct {
	touches bool
	content core.Content
}

type pullMarks struct {
	mu     sync.Mutex
	reads  map[pullKey]pullRead
	posted map[pullKey]github.CommitStatusRequest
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
	seen := map[pullKey]bool{}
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
		err := open.err
		if err == nil {
			err = s.markApp(ctx, app, open.pulls, seen)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t, err))
		}
	}
	if len(errs) == 0 {
		s.marks.forget(seen)
	}
	return errors.Join(errs...)
}

func (s *Service) markApp(ctx context.Context, app App, pulls []github.PullRequest, seen map[pullKey]bool) error {
	blocks, err := s.contentBlocks.ActiveContentBlocks(ctx, app.Target)
	if err != nil {
		return err
	}
	var errs []error
	for _, pr := range pulls {
		if core.ValidateCommitSHA(pr.HeadSHA) != nil || core.ValidateCommitSHA(pr.BaseSHA) != nil {
			continue
		}
		key := pullKey{target: app.Target, sha: pr.HeadSHA}
		seen[key] = true
		read, err := s.readPull(ctx, app, pr, key)
		if err != nil {
			errs = append(errs, fmt.Errorf("pull request #%d: %w", pr.Number, err))
			continue
		}
		if !read.touches {
			continue
		}
		req := s.blockedStatus(app, blocks, read.content)
		if s.marks.posted[key] == req {
			continue
		}
		if err := s.pullStatuses.CreateCommitStatus(ctx, app.Branch.Repository, pr.HeadSHA, req); err != nil {
			errs = append(errs, fmt.Errorf("pull request #%d: %w", pr.Number, err))
			continue
		}
		s.marks.posted[key] = req
	}
	return errors.Join(errs...)
}

func (s *Service) readPull(ctx context.Context, app App, pr github.PullRequest, key pullKey) (pullRead, error) {
	if read, ok := s.marks.reads[key]; ok {
		return read, nil
	}
	files, truncated, err := s.changedFiles(ctx, app, pr.BaseSHA, pr.HeadSHA)
	if err != nil {
		return pullRead{}, err
	}
	read := pullRead{touches: truncated || len(files) > 0}
	if read.touches {
		if read.content, err = s.Content(ctx, app.Target, pr.HeadSHA); err != nil {
			return pullRead{}, err
		}
	}
	s.marks.reads[key] = read
	return read, nil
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

func (m *pullMarks) forget(seen map[pullKey]bool) {
	for key := range m.reads {
		if !seen[key] {
			delete(m.reads, key)
		}
	}
	for key := range m.posted {
		if !seen[key] {
			delete(m.posted, key)
		}
	}
}

func shortSHA(sha string) string {
	return sha[:min(len(sha), shortSHALength)]
}
