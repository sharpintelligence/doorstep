package promote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

func (s *Service) Run(ctx context.Context) error {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	var lastMarkErr string
	var lastMarkWarn time.Time
	for {
		onboardErr, markErr := s.round(ctx)
		if onboardErr != nil && ctx.Err() == nil {
			s.logger.WarnContext(ctx, "onboarding promoted apps failed", slog.String("error", onboardErr.Error()))
		}
		if markErr != nil && ctx.Err() == nil {
			if msg := markErr.Error(); msg != lastMarkErr || s.now().Sub(lastMarkWarn) >= markWarnInterval {
				s.logger.WarnContext(ctx, "marking pull requests that carry a blocked change failed", slog.String("error", msg))
				lastMarkErr, lastMarkWarn = msg, s.now()
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (s *Service) round(ctx context.Context) (onboard, mark error) {
	shared := github.ShareReads(ctx)
	return s.Onboard(shared), s.MarkPullRequests(shared)
}

func (s *Service) Onboard(ctx context.Context) error {
	var errs []error
	for _, t := range s.order {
		if err := s.onboard(ctx, s.apps[t]); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) onboard(ctx context.Context, app App) error {
	log := s.logger.With(slog.String("app", app.Target.App), slog.String("branch", app.Branch.Name()))
	sources, err := s.sources(ctx, app)
	if err != nil {
		return err
	}
	head, err := s.branches.Head(ctx, app.Branch)
	if errors.Is(err, gitops.ErrNoDeployBranch) {
		start, err := s.startingPoint(ctx, app, sources)
		if err != nil {
			return err
		}
		log.InfoContext(ctx, "creating deploy branch", slog.String("commit", start))
		return s.branches.CreateDeployBranch(ctx, app.Branch, start)
	}
	if err != nil {
		return err
	}
	if err := s.restore(ctx, app); err != nil {
		return err
	}
	if ready(app, sources) {
		return s.handOff(ctx, app)
	}
	synced := syncedRevision(app, sources)
	if synced == "" || synced == head.Carries.SHA {
		return nil
	}
	newer, err := s.git.Contains(ctx, app.Branch.Repository, head.Carries.SHA, synced)
	if err != nil || !newer {
		return err
	}
	_, err = s.branches.Track(ctx, app.Branch, core.Commit{Repository: app.Branch.Repository, SHA: synced})
	if errors.Is(err, gitops.ErrPromoted) {
		log.InfoContext(ctx, "deploy branch already carries a promotion; not tracking", slog.String("error", err.Error()))
		return nil
	}
	return err
}

func (s *Service) handOff(ctx context.Context, app App) error {
	if s.handoff == nil {
		return nil
	}
	head, err := s.git.BranchHead(ctx, app.Branch.Repository, app.Branch.Main)
	if err != nil || head == "" {
		return err
	}
	return s.handoff(ctx, app.Branch.Repository, app.Branch.Main, head)
}

func (s *Service) startingPoint(ctx context.Context, app App, sources []argocd.Source) (string, error) {
	main, err := s.git.BranchHead(ctx, app.Branch.Repository, app.Branch.Main)
	if err != nil {
		return "", err
	}
	if main == "" {
		return "", fmt.Errorf("branch %s of %s does not exist", app.Branch.Main, app.Branch.Repository)
	}
	synced := syncedRevision(app, sources)
	if synced == "" || synced == main {
		return main, nil
	}
	onMain, err := s.git.Contains(ctx, app.Branch.Repository, synced, main)
	if err != nil {
		return "", err
	}
	if !onMain {
		return main, nil
	}
	return synced, nil
}

func syncedRevision(app App, sources []argocd.Source) string {
	for _, source := range sources {
		if source.Repository == app.repository() && source.TargetRevision == app.Branch.Main && core.ValidateCommitSHA(source.Revision) == nil {
			return source.Revision
		}
	}
	return ""
}
