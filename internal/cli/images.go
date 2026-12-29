package cli

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deployable"
	"github.com/sharpintelligence/doorstep/internal/engine"
)

type sourceChanges interface {
	ChangedPath(ctx context.Context, repository, base, head string, paths []string) (string, error)
}

type deployedVersions interface {
	deployable.Baselines
	MigrationsBetween(ctx context.Context, t core.Target, to, current core.Deployment) ([]core.Deployment, error)
}

type imageBlocks interface {
	Blocked(ctx context.Context, t core.Target, commit core.Commit, digest core.Digest) (core.Block, bool, error)
}

type pinReader interface {
	Current(ctx context.Context, d core.Deployment) (core.ImageSet, error)
}

type imageSets struct {
	apps     catalogApps
	resolver engine.DigestResolver
	versions deployedVersions
	blocks   imageBlocks
	pins     pinReader
	sources  sourceChanges
	logger   *slog.Logger
}

func (s imageSets) configured(t core.Target) []config.AppImage {
	a, ok := s.apps.byTarget(t)
	if !ok {
		return nil
	}
	return a.app.Images
}

func (s imageSets) Several(t core.Target) bool {
	return len(s.configured(t)) > 0
}

func (s imageSets) Timeout(t core.Target) time.Duration {
	var longest time.Duration
	for _, img := range s.configured(t) {
		longest = max(longest, img.ResolveTimeoutOrDefault())
	}
	return longest
}

func (s imageSets) Resolve(ctx context.Context, d core.Deployment) (core.ImageSet, error) {
	var set core.ImageSet
	var missing *engine.ImageNotReadyError
	images := s.configured(d.Target)
	unchanged := s.unchanged(ctx, d, images)
	for _, img := range images {
		if kept, ok := unchanged.Of(img.Repository); ok {
			set = append(set, kept)
			continue
		}
		ref := core.ImageRef{Repository: img.Repository, Tag: d.Commit.SHA}
		digest, err := s.resolver.Resolve(ctx, ref)
		if errors.Is(err, engine.ErrImageNotReady) {
			if timeout := img.ResolveTimeoutOrDefault(); missing == nil || timeout < missing.Timeout {
				missing = &engine.ImageNotReadyError{Image: ref.String(), Timeout: timeout, Err: err}
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		set = append(set, core.DeployedImage{Repository: img.Repository, Tag: ref.Tag, Digest: digest})
	}
	if missing != nil {
		return nil, missing
	}
	return set, nil
}

func (s imageSets) unchanged(ctx context.Context, d core.Deployment, images []config.AppImage) core.ImageSet {
	if d.Migration || !slices.ContainsFunc(images, func(i config.AppImage) bool { return len(i.Paths) > 0 }) {
		return nil
	}
	log := s.logger.With(slog.Int64("deployment_id", int64(d.ID)), slog.String("app", d.Target.App))
	baseline, found, err := s.versions.DeployBaseline(ctx, d.Target)
	if err != nil {
		log.WarnContext(ctx, "reading what runs failed; taking every new image", slog.String("error", err.Error()))
		return nil
	}
	if !found || !strings.EqualFold(baseline.Commit.Repository, d.Commit.Repository) {
		return nil
	}
	pinned, err := s.pins.Current(ctx, d)
	if err != nil {
		log.WarnContext(ctx, "reading the current pins failed; taking every new image", slog.String("error", err.Error()))
		return nil
	}
	var kept core.ImageSet
	for _, img := range images {
		running, _ := baseline.Deployed().Of(img.Repository)
		now, _ := pinned.Of(img.Repository)
		if len(img.Paths) == 0 || running.Digest == "" || now.Digest != running.Digest || running.Tag == d.Commit.SHA {
			continue
		}
		reason, err := s.replaces(ctx, d, img, running)
		switch {
		case err != nil:
			log.WarnContext(ctx, "checking whether an image can be kept failed; taking the new one", slog.String("image", img.Repository), slog.String("built_from", running.Tag), slog.String("error", err.Error()))
		case reason != "":
			log.InfoContext(ctx, "taking the new image", slog.String("image", img.Repository), slog.String("built_from", running.Tag), slog.String("reason", reason))
		default:
			kept = append(kept, core.DeployedImage{Repository: img.Repository, Tag: running.Tag, Digest: running.Digest})
		}
	}
	return kept
}

func (s imageSets) replaces(ctx context.Context, d core.Deployment, img config.AppImage, running core.DeployedImage) (string, error) {
	changed, err := s.sources.ChangedPath(ctx, d.Commit.Repository, running.Tag, d.Commit.SHA, img.Paths)
	if err != nil || changed != "" {
		return changed + " changed or is missing", err
	}
	builtFrom := core.Deployment{Commit: core.Commit{Repository: d.Commit.Repository, SHA: running.Tag}}
	migrations, err := s.versions.MigrationsBetween(ctx, d.Target, builtFrom, d)
	if err != nil || len(migrations) > 0 {
		return "a release flagged as a migration came after it", err
	}
	_, blocked, err := s.blocks.Blocked(ctx, d.Target, core.Commit{}, running.Digest)
	if err != nil || blocked {
		return "its digest is blocked", err
	}
	digest, err := s.resolver.Resolve(ctx, core.ImageRef{Repository: running.Repository, Tag: running.Tag})
	if err != nil || digest != running.Digest {
		return "its tag has another digest now", err
	}
	return "", nil
}
