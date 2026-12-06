package rollback

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

type Contents interface {
	Promoted(t core.Target) bool
	Content(ctx context.Context, t core.Target, sha string) (core.Content, error)
	Carried(ctx context.Context, t core.Target) (core.Commit, error)
}

type contentPlan struct {
	bad   core.DeploymentID
	to    core.DeploymentID
	files []core.BlockFile
	known bool
}

func (s *Service) promoted(t core.Target) bool {
	return s.contents != nil && s.contents.Promoted(t)
}

func (s *Service) prepareContent(ctx context.Context, t core.Target, pick func(Repository) (core.Deployment, core.Deployment, bool)) (*contentPlan, error) {
	if !s.promoted(t) {
		return nil, nil
	}
	bad, to, ok := pick(s.repo)
	if !ok {
		return nil, nil
	}
	files, err := s.changedContent(ctx, t, to.Commit, bad.Commit)
	if err != nil {
		return nil, err
	}
	return &contentPlan{bad: bad.ID, to: to.ID, files: files, known: true}, nil
}

func (s *Service) changedContent(ctx context.Context, t core.Target, kept, blocked core.Commit) ([]core.BlockFile, error) {
	keptContent, err := s.contents.Content(ctx, t, kept.SHA)
	if err != nil {
		return nil, fmt.Errorf("read the content of %s@%s: %w", kept.Repository, kept.SHA, err)
	}
	blockedContent, err := s.contents.Content(ctx, t, blocked.SHA)
	if err != nil {
		return nil, fmt.Errorf("read the content of %s@%s: %w", blocked.Repository, blocked.SHA, err)
	}
	return core.ContentChange(keptContent, blockedContent), nil
}

func (s *Service) planFor(p *contentPlan, bad, to core.Deployment) (contentPlan, error) {
	if !bad.Promoted() {
		return contentPlan{}, nil
	}
	if p == nil {
		if s.promoted(bad.Target) {
			return contentPlan{}, fmt.Errorf("%w: deployment %d of %s became current while its content was read", core.ErrStateConflict, bad.ID, bad.Target)
		}
		return contentPlan{}, nil
	}
	if p.bad != bad.ID || p.to != to.ID {
		return contentPlan{}, fmt.Errorf("%w: the rollback of %s changed while its content was read", core.ErrStateConflict, bad.Target)
	}
	return *p, nil
}

func selectPromotedTarget(ctx context.Context, tx Repository, req Request, bad core.Deployment) (core.Deployment, error) {
	if req.ToDigest != "" {
		return core.Deployment{}, fmt.Errorf("%w: %s is a promoted app and has no digests; name a deployment to roll back to", core.ErrInvalidRollback, req.Target)
	}
	if req.ToDeployment == nil {
		to, err := tx.LastSuccessfulPromotion(ctx, req.Target, bad)
		if errors.Is(err, core.ErrNotFound) {
			return core.Deployment{}, fmt.Errorf("%w: no earlier successful deployment of %s with other unblocked content", core.ErrNoRollbackTarget, req.Target)
		}
		return to, err
	}
	to, err := tx.GetDeployment(ctx, *req.ToDeployment)
	if errors.Is(err, core.ErrNotFound) {
		return core.Deployment{}, fmt.Errorf("%w: deployment %d does not exist", core.ErrInvalidRollback, *req.ToDeployment)
	}
	if err != nil {
		return core.Deployment{}, err
	}
	switch {
	case to.Target != req.Target:
		return core.Deployment{}, fmt.Errorf("%w: deployment %d belongs to %s, not %s", core.ErrInvalidRollback, to.ID, to.Target, req.Target)
	case to.State != core.StateSucceeded:
		return core.Deployment{}, fmt.Errorf("%w: deployment %d is %s; only a succeeded deployment can be rolled back to", core.ErrInvalidRollback, to.ID, to.State)
	case !to.Promoted():
		return core.Deployment{}, fmt.Errorf("%w: deployment %d deployed an image, not promoted content", core.ErrInvalidRollback, to.ID)
	case to.ID == bad.ID, to.SameVersion(bad):
		return core.Deployment{}, fmt.Errorf("%w: deployment %d runs the content deployment %d runs; pick an earlier version", core.ErrInvalidRollback, to.ID, bad.ID)
	}
	block, found, err := tx.ActiveBlock(ctx, req.Target, core.BlockRef{CommitSHA: to.Commit.SHA})
	if err != nil {
		return core.Deployment{}, err
	}
	if found {
		return core.Deployment{}, &core.BlockedError{Block: block}
	}
	return to, nil
}

func contentBlockFor(t core.Target, reason string, actor core.Actor, bad, to core.Deployment, plan contentPlan) core.Block {
	b := core.Block{Target: t, Reason: reason, CreatedBy: actor.String(), DeploymentID: &bad.ID}
	switch {
	case len(plan.files) > 0:
		b.Commit, b.Files = bad.Commit, plan.files
	case !plan.known && bad.Commit.SHA != to.Commit.SHA:
		b.Commit = bad.Commit
	}
	return b
}

func (s *Service) Holding(ctx context.Context, t core.Target, content core.Content) (core.Block, bool, error) {
	blocks, err := s.repo.ActiveContentBlocks(ctx, t)
	if err != nil {
		return core.Block{}, false, err
	}
	for _, b := range blocks {
		if b.Holds(content) {
			return b, true, nil
		}
	}
	return core.Block{}, false, nil
}

func (s *Service) lastSuccessful(ctx context.Context, tx Repository, bad core.Deployment) (core.Deployment, error) {
	if bad.Promoted() {
		return tx.LastSuccessfulPromotion(ctx, bad.Target, core.Deployment{})
	}
	return tx.LastSuccessfulDeployment(ctx, bad.Target, s.successFilter(bad.Target, core.Version{}))
}

// sameVersion tells whether two deployments run the same version: the content
// version for a promoted app, the digest (and pinned commit) for an image app.
func (s *Service) sameVersion(bad, to core.Deployment) bool {
	if bad.Promoted() {
		return to.SameVersion(bad)
	}
	return s.version(bad).Matches(to)
}

func (s *Service) contentBlock(ctx context.Context, req BlockRequest) (core.Block, error) {
	if req.Ref.Digest != "" {
		return core.Block{}, fmt.Errorf("%w: %s is a promoted app and has no digests; block a commit", core.ErrInvalidBlock, req.Target)
	}
	carried, err := s.contents.Carried(ctx, req.Target)
	if errors.Is(err, gitops.ErrNoDeployBranch) {
		return core.Block{}, fmt.Errorf("%w: %w; nothing runs from it to compare with", core.ErrInvalidBlock, err)
	}
	if err != nil {
		return core.Block{}, fmt.Errorf("read what %s runs: %w", req.Target, err)
	}
	blocked := core.Commit{Repository: carried.Repository, SHA: req.Ref.CommitSHA}
	files, err := s.changedContent(ctx, req.Target, carried, blocked)
	if errors.Is(err, github.ErrCommitNotFound) {
		return core.Block{}, fmt.Errorf("%w: commit %s is not in %s", core.ErrInvalidBlock, req.Ref.CommitSHA, carried.Repository)
	}
	if err != nil {
		return core.Block{}, err
	}
	if len(files) == 0 {
		return core.Block{}, fmt.Errorf("%w: commit %s has the content %s runs from %s@%s; there is no change to block",
			core.ErrInvalidBlock, req.Ref.CommitSHA, req.Target, carried.Repository, carried.SHA)
	}
	return core.Block{Target: req.Target, Commit: blocked, Files: files, Reason: req.Reason, CreatedBy: req.Actor.String()}, nil
}

var systemActor = core.Actor{Kind: core.ActorSystem, ID: "doorstep"}

func (s *Service) Restorable(ctx context.Context, t core.Target) (bool, error) {
	done, err := s.repo.BlocksRestored(ctx, t)
	return !done, err
}

func (s *Service) RestoreBlocks(ctx context.Context, t core.Target, blocks []core.Block) ([]core.Block, error) {
	var restored []core.Block
	err := s.repo.InTx(ctx, func(tx Repository) error {
		restored = nil
		if err := tx.LockTarget(ctx, t); err != nil {
			return err
		}
		done, err := tx.BlocksRestored(ctx, t)
		if err != nil || done {
			return err
		}
		for _, b := range blocks {
			known, err := tx.CommitEverBlocked(ctx, t, b.Commit.SHA)
			if err != nil {
				return err
			}
			if known {
				continue
			}
			b.Target, b.CreatedBy = t, systemActor.String()
			block, created, err := tx.CreateBlock(ctx, b)
			if err != nil {
				return err
			}
			if !created {
				continue
			}
			entry, err := auditEntry(core.AuditBlockCreate, t, systemActor, "", map[string]any{
				"block_id":      block.ID,
				"ref":           block.Commit.SHA,
				"reason":        block.Reason,
				"files":         core.BlockFilePaths(block.Files),
				"restored_from": block.BlockCommitSHA,
			})
			if err != nil {
				return err
			}
			if err := tx.RecordAudit(ctx, entry); err != nil {
				return err
			}
			restored = append(restored, block)
		}
		return tx.MarkBlocksRestored(ctx, t)
	})
	if err != nil {
		return nil, fmt.Errorf("restore blocks of %s: %w", t, err)
	}
	for _, b := range restored {
		s.logger.InfoContext(ctx, "block restored from the deploy branch",
			slog.String("app", t.String()), slog.String("subject", b.Subject()), slog.String("commit", b.BlockCommitSHA))
	}
	return restored, nil
}
