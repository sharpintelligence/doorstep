package promote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

const maxLogDepth = 1000

type BlockRestorer interface {
	Restorable(ctx context.Context, t core.Target) (bool, error)
	RestoreBlocks(ctx context.Context, t core.Target, blocks []core.Block) ([]core.Block, error)
}

type logEntry struct {
	commit    github.GitCommit
	trailers  gitops.Trailers
	carries   string
	promotion bool
}

func (s *Service) RestoreBlocksWith(r BlockRestorer) {
	s.restorer = r
}

func (s *Service) restore(ctx context.Context, app App) error {
	if s.restorer == nil {
		return nil
	}
	s.mu.Lock()
	done := s.restored[app.Target]
	s.mu.Unlock()
	if done {
		return nil
	}
	restorable, err := s.restorer.Restorable(ctx, app.Target)
	if err != nil {
		return err
	}
	if restorable {
		if err := s.restoreFromLog(ctx, app); err != nil {
			return fmt.Errorf("restore blocks from %s: %w", app.Branch.Name(), err)
		}
	}
	s.mu.Lock()
	s.restored[app.Target] = true
	s.mu.Unlock()
	return nil
}

func (s *Service) restoreFromLog(ctx context.Context, app App) error {
	head, err := s.branches.Head(ctx, app.Branch)
	if errors.Is(err, gitops.ErrNoDeployBranch) {
		return nil
	}
	if err != nil {
		return err
	}
	entries, truncated, err := s.readLog(ctx, app, head.SHA)
	if err != nil {
		return err
	}
	if truncated {
		s.logger.WarnContext(ctx, "the deploy branch log is longer than doorstep reads; blocks recorded further back are not restored",
			slog.String("app", app.Target.App), slog.Int("commits", len(entries)), slog.String("oldest", entries[len(entries)-1].commit.SHA))
		entries[len(entries)-1].promotion = false
	}
	var blocks []core.Block
	decided := map[string]bool{}
	for i, e := range entries {
		if !e.promotion {
			continue
		}
		for _, blocked := range e.trailers.BlockCommits {
			if decided[blocked.SHA] || !strings.EqualFold(blocked.Repository, app.Branch.Repository) {
				continue
			}
			decided[blocked.SHA] = true
			block, err := s.rebuiltBlock(ctx, app, entries, i, blocked)
			if errors.Is(err, github.ErrCommitNotFound) {
				s.logger.WarnContext(ctx, "a blocked commit named on the deploy branch no longer exists; not restoring its block",
					slog.String("app", app.Target.App), slog.String("commit", blocked.SHA), slog.String("error", err.Error()))
				continue
			}
			if err != nil {
				return err
			}
			if len(block.Files) > 0 {
				blocks = append(blocks, block)
			}
		}
		for _, unblocked := range e.trailers.UnblockCommits {
			if strings.EqualFold(unblocked.Repository, app.Branch.Repository) {
				decided[unblocked.SHA] = true
			}
		}
	}
	restored, err := s.restorer.RestoreBlocks(ctx, app.Target, blocks)
	if err != nil {
		return err
	}
	if len(restored) > 0 {
		s.logger.InfoContext(ctx, "restored blocks from the deploy branch", slog.String("app", app.Target.App), slog.Int("blocks", len(restored)))
	}
	return nil
}

func (s *Service) rebuiltBlock(ctx context.Context, app App, entries []logEntry, i int, blocked core.Commit) (core.Block, error) {
	holder := entries[i]
	kept := holder.commit.Tree
	if i+1 < len(entries) && (holder.trailers.Kind != core.KindRollback || entries[i+1].carries != blocked.SHA) {
		kept = entries[i+1].commit.Tree
	}
	keptContent, err := s.treeContent(ctx, app, kept)
	if err != nil {
		return core.Block{}, err
	}
	blockedContent, err := s.Content(ctx, app.Target, blocked.SHA)
	if err != nil {
		return core.Block{}, err
	}
	return core.Block{
		Target:         app.Target,
		Commit:         core.Commit{Repository: app.Branch.Repository, SHA: blocked.SHA},
		Files:          core.ContentChange(keptContent, blockedContent),
		Reason:         "restored from " + app.Branch.Name() + " commit " + holder.commit.SHA,
		BlockCommitSHA: holder.commit.SHA,
	}, nil
}

func (s *Service) readLog(ctx context.Context, app App, sha string) ([]logEntry, bool, error) {
	main, err := s.git.BranchHead(ctx, app.Branch.Repository, app.Branch.Main)
	if err != nil {
		return nil, false, err
	}
	var entries []logEntry
	for range maxLogDepth {
		commit, err := s.trees.ReadCommit(ctx, app.Branch, sha)
		if err != nil {
			return nil, false, err
		}
		t := gitops.ParseMessage(commit.Message)
		e := logEntry{commit: commit, trailers: t, carries: commit.SHA}
		doorstep := t.App == app.Branch.App && strings.EqualFold(t.AppCommit.Repository, app.Branch.Repository)
		if doorstep {
			e.carries = t.AppCommit.SHA
			e.promotion = t.Deployment != 0
		}
		entries = append(entries, e)
		if doorstep && t.Deployment == 0 {
			return entries, false, nil
		}
		if !doorstep && main != "" {
			onMain, err := s.git.Contains(ctx, app.Branch.Repository, commit.SHA, main)
			if err != nil {
				return nil, false, err
			}
			if onMain {
				return entries, false, nil
			}
		}
		if len(commit.Parents) == 0 {
			return entries, false, nil
		}
		sha = commit.Parents[0]
	}
	return entries, true, nil
}
