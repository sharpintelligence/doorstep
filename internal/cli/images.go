package cli

import (
	"context"
	"errors"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
)

type imageSets struct {
	apps     catalogApps
	resolver engine.DigestResolver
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
	for _, img := range s.configured(d.Target) {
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
