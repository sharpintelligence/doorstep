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
		Images:       promoteImages{writer: in.writer, GitHub: ghIntake},
		AppURL:       in.appURL,
		Interval:     in.interval,
		Logger:       in.logger,
	})
}

type promoteImages struct {
	writer *gitops.Writer
	intake.GitHub
}

func (i promoteImages) ReadBlob(ctx context.Context, b gitops.DeployBranch, sha string) ([]byte, error) {
	return i.writer.ReadBlob(ctx, b, sha)
}

func (i promoteImages) PinnedAt(ctx context.Context, t gitops.Target, ref string) (gitops.Pinned, error) {
	return i.writer.PinnedAt(ctx, t, ref)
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
	resolver   engine.DigestResolver
	logger     *slog.Logger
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
	pins, err := p.Pins(ctx, d)
	if err != nil {
		return engine.PinResult{}, err
	}
	files, images, err := p.pinnedFiles(ctx, app, d, pins)
	if err != nil {
		return engine.PinResult{}, err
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
		Files:            files,
		Images:           images,
	})
	if err != nil {
		return engine.PinResult{}, classifyPromoteError(err)
	}
	p.mirror(ctx, app, d, pins)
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
		errors.Is(err, gitops.ErrPinNotFound), errors.Is(err, gitops.ErrAmbiguousPin), errors.Is(err, gitops.ErrUnsupportedYAML),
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

func (p promoter) ImageTimeout(t core.Target) time.Duration {
	app, _ := p.promotions.App(t)
	var longest time.Duration
	for _, img := range app.Images {
		longest = max(longest, img.ResolveTimeout)
	}
	return longest
}

func (p promoter) Pins(ctx context.Context, d core.Deployment) ([]engine.ImagePin, error) {
	app, err := p.app(d.Target)
	if err != nil || len(app.Images) == 0 {
		return nil, err
	}
	builds, err := p.promotions.Builds(ctx, d.Target, d.Commit.SHA)
	if err != nil {
		return nil, classifyPromoteError(err)
	}
	pins := make([]engine.ImagePin, 0, len(builds))
	for _, b := range builds {
		pin, err := p.pin(ctx, d, b)
		if err != nil {
			return nil, err
		}
		pins = append(pins, pin)
	}
	return pins, nil
}

func (p promoter) pin(ctx context.Context, d core.Deployment, b promote.Build) (engine.ImagePin, error) {
	pin := engine.ImagePin{Repository: b.Image.Repository, Tag: b.Tag, Digest: b.Carried}
	if pin.Digest != "" {
		return pin, nil
	}
	if d.Kind == core.KindRollback {
		digest, found, err := p.promotions.PromotedDigest(ctx, d.Target, b.Image, d.Commit.SHA)
		if err != nil {
			return pin, classifyPromoteError(err)
		}
		if found {
			pin.Tag, pin.Digest = "", digest
			return pin, nil
		}
	}
	if b.Tag != "" {
		ref := core.ImageRef{Repository: b.Image.Repository, Tag: b.Tag}
		digest, err := p.resolver.Resolve(ctx, ref)
		switch {
		case err == nil:
			pin.Digest = digest
			return pin, nil
		case !errors.Is(err, engine.ErrImageNotReady):
			return pin, err
		case d.Kind != core.KindRollback:
			return pin, &engine.ImageNotReadyError{Image: ref.String(), Timeout: b.Image.ResolveTimeout, Err: err}
		}
	}
	pinned, err := p.writer.PinnedAt(ctx, b.Image.Targets[0], d.Commit.SHA)
	if err != nil {
		return pin, classifyPromoteError(err)
	}
	if pinned.Digest == "" {
		reason := "no commit at or before it changed " + strings.Join(b.Image.Paths, ", ")
		if b.Tag != "" {
			reason = b.Image.Repository + ":" + b.Tag + " is not in the registry"
		}
		return pin, fmt.Errorf("%w: %s pins no digest of %s in %s, and %s", engine.ErrPermanent, commitName(d.Commit), b.Image.Repository, pinned.File, reason)
	}
	pin.Tag, pin.Digest = "", pinned.Digest
	return pin, nil
}

func (p promoter) pinnedFiles(ctx context.Context, app promote.App, d core.Deployment, pins []engine.ImagePin) ([]gitops.File, []string, error) {
	edits := make([]gitops.PinEdit, 0, len(pins))
	names := make([]string, 0, len(pins))
	for i, img := range app.Images {
		for _, t := range img.Targets {
			edits = append(edits, gitops.PinEdit{Target: t, Digest: pins[i].Digest})
		}
		names = append(names, pins[i].Repository+"@"+string(pins[i].Digest))
	}
	files, err := p.writer.PinFilesAt(ctx, d.Commit.SHA, edits)
	if err != nil {
		return nil, nil, classifyPromoteError(err)
	}
	return files, names, nil
}

func (p promoter) mirror(ctx context.Context, app promote.App, d core.Deployment, pins []engine.ImagePin) {
	for i, img := range app.Images {
		if img.Shared && p.newerPinOnSource(ctx, img, d) {
			continue
		}
		if img.Shared && d.Kind == core.KindRollback {
			p.logger.InfoContext(ctx, "rollback leaves the source branch's pin of an image other apps share",
				slog.String("app", d.Target.App), slog.Int64("deployment", int64(d.ID)), slog.String("image", img.Repository))
			continue
		}
		for _, t := range img.Targets {
			_, err := p.writer.Pin(ctx, gitops.Request{
				Target:           t,
				Digest:           pins[i].Digest,
				Deployment:       d.ID,
				Number:           d.Number,
				Kind:             d.Kind,
				AppCommit:        d.Commit,
				RollbackOf:       d.RollbackOfID,
				RollbackOfNumber: d.RollbackOfNumber,
				Repin:            true,
			})
			if err != nil {
				p.logger.WarnContext(ctx, "write the promoted pin to the source branch failed; the next promotion writes it again",
					slog.String("app", d.Target.App), slog.Int64("deployment", int64(d.ID)),
					slog.String("image", img.Repository), slog.String("error", err.Error()))
			}
		}
	}
}

func commitName(c core.Commit) string {
	return c.Repository + "@" + c.SHA
}

func (p promoter) newerPinOnSource(ctx context.Context, img promote.Image, d core.Deployment) bool {
	last, found, err := p.writer.LastPin(ctx, img.Targets[0])
	if err != nil || !found || last.AppCommit.SHA == "" || last.AppCommit.SHA == d.Commit.SHA {
		return false
	}
	newer, err := p.promotions.Contains(ctx, d.Commit.Repository, d.Commit.SHA, last.AppCommit.SHA)
	if err != nil || !newer {
		return false
	}
	p.logger.InfoContext(ctx, "the source branch already pins a shared image from a newer merge; leaving it",
		slog.String("app", d.Target.App), slog.Int64("deployment", int64(d.ID)),
		slog.String("image", img.Repository), slog.String("pinned_from", last.AppCommit.SHA))
	return true
}
