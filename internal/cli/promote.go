package cli

import (
	"context"
	"log/slog"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deployable"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
	"github.com/sharpintelligence/doorstep/internal/intake"
	"github.com/sharpintelligence/doorstep/internal/promote"
)

type promoteInput struct {
	catalog   config.Catalog
	githubApp *github.App
	watcher   *argocd.Watcher
	writer    *gitops.Writer
	interval  time.Duration
	logger    *slog.Logger
}

func newPromotions(in promoteInput) (*promote.Service, error) {
	apps := promotedApps(in.catalog)
	if len(apps) == 0 || in.watcher == nil {
		return nil, nil
	}
	return promote.New(promote.Options{
		Apps:         apps,
		Branches:     in.writer,
		Applications: in.watcher,
		Git:          promoteGit{GitHub: intake.GitHub{Clients: in.githubApp}, githubAncestry: githubAncestry{repos: in.githubApp, logger: in.logger}},
		Compare:      deployable.Memoize(intake.GitHub{Clients: in.githubApp}.CompareFiles, compareMemoSize),
		Interval:     in.interval,
		Logger:       in.logger,
	})
}

type promoteGit struct {
	intake.GitHub
	githubAncestry
}

type headIntake interface {
	TracksHead(ctx context.Context, repository, branch, sha string) (bool, error)
	HandlePush(ctx context.Context, p intake.Push) ([]intake.Result, error)
}

func handHeadsTo(svc headIntake) promote.Handoff {
	return func(ctx context.Context, repository, branch, sha string) error {
		tracked, err := svc.TracksHead(ctx, repository, branch, sha)
		if err != nil || tracked {
			return err
		}
		_, err = svc.HandlePush(ctx, intake.Push{Repository: repository, Branch: branch, SHA: sha, Source: core.SourcePoll, PushedBy: intake.PollerActor})
		return err
	}
}
