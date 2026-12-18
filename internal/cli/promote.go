package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deployable"
	"github.com/sharpintelligence/doorstep/internal/engine"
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
	blocks    promote.ContentBlocks
	appURL    func(app string) string
	interval  time.Duration
	logger    *slog.Logger
}

func newPromotions(in promoteInput) (*promote.Service, error) {
	apps := promotedApps(in.catalog)
	if len(apps) == 0 || in.watcher == nil {
		return nil, nil
	}
	ghIntake := intake.GitHub{Clients: in.githubApp}
	return promote.New(promote.Options{
		Apps:         apps,
		Branches:     in.writer,
		Trees:        in.writer,
		Applications: in.watcher,
		Git:          promoteGit{GitHub: ghIntake, githubAncestry: githubAncestry{repos: in.githubApp, logger: in.logger}},
		Compare:      deployable.Memoize(ghIntake.CompareFiles, compareMemoSize),
		PullRequests: ghIntake,
		PullStatuses: ghIntake,
		PullCompare:  ghIntake.CompareFiles,
		Blocks:       in.blocks,
		AppURL:       in.appURL,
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

type promoter struct {
	writer     *gitops.Writer
	promotions *promote.Service
}

func (p promoter) app(t core.Target) (promote.App, error) {
	app, ok := p.promotions.App(t)
	if !ok {
		return promote.App{}, fmt.Errorf("%w: %s is not configured as a promoted app", engine.ErrPermanent, t)
	}
	return app, nil
}

func (p promoter) Content(ctx context.Context, d core.Deployment) (core.Content, error) {
	app, err := p.app(d.Target)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(d.Commit.Repository, app.Branch.Repository) {
		return nil, fmt.Errorf("%w: commit %s is not in %s", engine.ErrPermanent, d.Commit.SHA, app.Branch.Repository)
	}
	content, err := p.promotions.Content(ctx, d.Target, d.Commit.SHA)
	if err != nil {
		return nil, classifyPromoteError(err)
	}
	return content, nil
}

func (p promoter) Promote(ctx context.Context, req engine.PromoteRequest) (engine.PinResult, error) {
	d := req.Deployment
	app, err := p.app(d.Target)
	if err != nil {
		return engine.PinResult{}, err
	}
	if err := p.promotions.CheckApplication(ctx, d.Target); err != nil {
		return engine.PinResult{}, classifyPromoteError(err)
	}
	res, err := p.writer.Promote(ctx, gitops.PromoteRequest{
		Branch:           app.Branch,
		Deployment:       d.ID,
		Number:           d.Number,
		Kind:             d.Kind,
		AppCommit:        d.Commit,
		RollbackOf:       d.RollbackOfID,
		RollbackOfNumber: d.RollbackOfNumber,
		Blocks:           req.Trailers.BlockedCommits,
		Unblocks:         req.Trailers.UnblockedCommits,
		Since:            req.Since,
		BuildOnForeign:   d.Source == core.SourceAPI || d.Source == core.SourceCLI,
		AlwaysCommit:     app.CheckSynced,
	})
	if err != nil {
		return engine.PinResult{}, classifyPromoteError(err)
	}
	return engine.PinResult{Commit: res.Commit, Changed: res.Changed, Carried: res.Carried}, nil
}

func (p promoter) Head(ctx context.Context, d core.Deployment) (string, error) {
	app, err := p.app(d.Target)
	if err != nil {
		return "", err
	}
	head, err := p.writer.Head(ctx, app.Branch)
	if err != nil {
		return "", classifyPromoteError(err)
	}
	return head.SHA, nil
}

func classifyPromoteError(err error) error {
	switch {
	case errors.Is(err, gitops.ErrForeignHead):
		return fmt.Errorf("%w: %w", engine.ErrNeedsAttention, err)
	case errors.Is(err, promote.ErrUnpromotable), errors.Is(err, promote.ErrTooManyFiles), errors.Is(err, gitops.ErrNoDeployBranch), errors.Is(err, gitops.ErrInvalidRequest),
		errors.Is(err, github.ErrCommitNotFound), errors.Is(err, core.ErrSyncTargetNotFound), errors.Is(err, core.ErrSyncForbidden):
		return fmt.Errorf("%w: %w", engine.ErrPermanent, err)
	}
	return err
}

type promotedChanges struct {
	promotions *promote.Service
}

func (c promotedChanges) unchanged(ctx context.Context, d core.Deployment, log *slog.Logger) (engine.Skip, bool) {
	if c.promotions == nil {
		return engine.Skip{}, false
	}
	baseline, err := c.promotions.Baseline(ctx, d.Target)
	if err != nil {
		log.WarnContext(ctx, "read what the promoted app runs; deploying", slog.String("error", err.Error()))
		return engine.Skip{}, false
	}
	if baseline.Head.SHA == "" || !c.promotions.Change(ctx, d.Target, baseline.Carries().SHA, d.Commit.SHA).Empty() {
		return engine.Skip{}, false
	}
	return engine.Skip{Baseline: core.Deployment{Commit: baseline.Carries()}, Reason: deployable.ReasonSince(baseline.Carries())}, true
}
