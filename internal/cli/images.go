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

type pinReader interface {
	Current(ctx context.Context, d core.Deployment) (core.ImageSet, error)
}

type imageSets struct {
	apps      catalogApps
	resolver  engine.DigestResolver
	baselines deployable.Baselines
	pins      pinReader
	sources   sourceChanges
	logger    *slog.Logger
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
	baseline, found, err := s.baselines.DeployBaseline(ctx, d.Target)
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
		changed, err := s.sources.ChangedPath(ctx, d.Commit.Repository, running.Tag, d.Commit.SHA, img.Paths)
		switch {
		case err != nil:
			log.WarnContext(ctx, "comparing the sources of an image failed; taking the new one", slog.String("image", img.Repository), slog.String("built_from", running.Tag), slog.String("error", err.Error()))
		case changed != "":
			log.DebugContext(ctx, "image sources changed or are missing", slog.String("image", img.Repository), slog.String("built_from", running.Tag), slog.String("path", changed))
		default:
			kept = append(kept, core.DeployedImage{Repository: img.Repository, Tag: running.Tag, Digest: running.Digest})
		}
	}
	return kept
}
