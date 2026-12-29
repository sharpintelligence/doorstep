package cli

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
)

type fakeSources struct {
	baseline core.Deployment
	found    bool
	pinned   core.ImageSet
	changed  map[string]string
	err      error
	compared []string
	flagged  []core.Deployment
	blocked  core.Digest
}

func (f *fakeSources) MigrationsBetween(_ context.Context, _ core.Target, to, _ core.Deployment) ([]core.Deployment, error) {
	return slices.DeleteFunc(slices.Clone(f.flagged), func(d core.Deployment) bool { return d.Commit.SHA == to.Commit.SHA }), nil
}

func (f *fakeSources) Blocked(_ context.Context, _ core.Target, _ core.Commit, digest core.Digest) (core.Block, bool, error) {
	return core.Block{}, digest == f.blocked, nil
}

func (f *fakeSources) DeployBaseline(context.Context, core.Target) (core.Deployment, bool, error) {
	return f.baseline, f.found, nil
}

func (f *fakeSources) Current(context.Context, core.Deployment) (core.ImageSet, error) {
	return f.pinned, nil
}

func (f *fakeSources) ChangedPath(_ context.Context, _, base, _ string, paths []string) (string, error) {
	f.compared = append(f.compared, base)
	return f.changed[paths[0]], f.err
}

type tagResolver struct {
	missing map[string]bool
	tags    map[string]core.Digest
	asked   []string
}

func (r *tagResolver) Resolve(_ context.Context, ref core.ImageRef) (core.Digest, error) {
	if digest, ok := r.tags[ref.Repository+":"+ref.Tag]; ok {
		if digest == "" {
			return "", engine.ErrImageNotReady
		}
		return digest, nil
	}
	r.asked = append(r.asked, ref.Repository)
	if r.missing[ref.Repository] {
		return "", engine.ErrImageNotReady
	}
	return setDigest("f"), nil
}

func setDigest(c string) core.Digest {
	return core.Digest("sha256:" + strings.Repeat(c, 64))
}

func TestImageSetsKeepWhatDidNotChange(t *testing.T) {
	t.Parallel()

	const api, web = "ghcr.io/example-user/api", "ghcr.io/example-user/web"
	oldest, older, sha := strings.Repeat("0", 40), strings.Repeat("1", 40), strings.Repeat("2", 40)
	set := core.ImageSet{{Repository: api, Tag: oldest, Digest: setDigest("a")}, {Repository: web, Tag: older, Digest: setDigest("b")}}
	repo := core.Commit{Repository: "example-user/shop", SHA: older}
	baseline := core.Deployment{Commit: repo, Image: core.ImageRef{Repository: api, Tag: older}, Digest: set.Digest(), Images: set}
	tests := []struct {
		name         string
		mutate       func(f *fakeSources, images []config.AppImage, d *core.Deployment)
		tags         map[string]core.Digest
		kept         []string
		wantCompared []string
	}{
		{name: "nothing changed", kept: []string{api, web}, wantCompared: []string{oldest, older}},
		{name: "web changed", mutate: func(f *fakeSources, _ []config.AppImage, _ *core.Deployment) {
			f.changed = map[string]string{"web": "web"}
		}, kept: []string{api}, wantCompared: []string{oldest, older}},
		{name: "no paths", mutate: func(_ *fakeSources, images []config.AppImage, _ *core.Deployment) { images[0].Paths = nil }, kept: []string{web}, wantCompared: []string{older}},
		{name: "a migration", mutate: func(_ *fakeSources, _ []config.AppImage, d *core.Deployment) { d.Migration = true }},
		{name: "a migration after the api image was built, since rolled back", mutate: func(f *fakeSources, _ []config.AppImage, _ *core.Deployment) {
			f.flagged = []core.Deployment{{Commit: core.Commit{SHA: older}}}
		}, kept: []string{web}, wantCompared: []string{oldest, older}},
		{name: "the running api image is blocked", mutate: func(f *fakeSources, _ []config.AppImage, _ *core.Deployment) { f.blocked = setDigest("a") }, kept: []string{web}, wantCompared: []string{oldest, older}},
		{name: "the running api image is gone from the registry", tags: map[string]core.Digest{api + ":" + oldest: ""}, kept: []string{web}, wantCompared: []string{oldest, older}},
		{name: "the tag of the running api image moved", tags: map[string]core.Digest{api + ":" + oldest: setDigest("c")}, kept: []string{web}, wantCompared: []string{oldest, older}},
		{name: "first deploy", mutate: func(f *fakeSources, _ []config.AppImage, _ *core.Deployment) { f.found = false }},
		{name: "another source repository", mutate: func(f *fakeSources, _ []config.AppImage, _ *core.Deployment) {
			f.baseline.Commit.Repository = "example-user/old"
		}},
		{name: "a failed deploy left another api image pinned", mutate: func(f *fakeSources, _ []config.AppImage, _ *core.Deployment) {
			f.pinned = slices.Clone(set)
			f.pinned[0].Digest = setDigest("c")
		}, kept: []string{web}, wantCompared: []string{older}},
		{name: "a pin without a digest", mutate: func(f *fakeSources, _ []config.AppImage, _ *core.Deployment) {
			f.pinned = core.ImageSet{{Repository: api}, set[1]}
		}, kept: []string{web}, wantCompared: []string{older}},
		{name: "the same commit again", mutate: func(_ *fakeSources, _ []config.AppImage, d *core.Deployment) { d.Commit.SHA = older }, kept: []string{api}, wantCompared: []string{oldest}},
		{name: "GitHub cannot say", mutate: func(f *fakeSources, _ []config.AppImage, _ *core.Deployment) { f.err = errors.New("bad gateway") }, wantCompared: []string{oldest, older}},
		{name: "one image before the app had several", mutate: func(f *fakeSources, _ []config.AppImage, _ *core.Deployment) {
			f.baseline = core.Deployment{Commit: repo, Image: core.ImageRef{Repository: api, Tag: older}, Digest: setDigest("a")}
			f.pinned = core.ImageSet{set[0], {Repository: web}}
		}, kept: []string{api}, wantCompared: []string{older}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeSources{baseline: baseline, found: true, pinned: set}
			images := []config.AppImage{{Repository: api, Paths: []string{"api"}}, {Repository: web, Paths: []string{"web"}}}
			d := core.Deployment{ID: 7, Target: core.AppTarget("shop"), Kind: core.KindDeploy, Commit: core.Commit{Repository: "example-user/shop", SHA: sha}}
			if tt.mutate != nil {
				tt.mutate(f, images, &d)
			}
			resolver := &tagResolver{tags: map[string]core.Digest{api + ":" + oldest: setDigest("a"), api + ":" + older: setDigest("a"), web + ":" + older: setDigest("b")}}
			if d.Commit.SHA == older {
				delete(resolver.tags, web+":"+older)
			}
			maps.Copy(resolver.tags, tt.tags)
			sets := imageSets{apps: catalogApps{"shop": {app: config.App{Name: "shop", Images: images}}}, resolver: resolver, versions: f, blocks: f, pins: f, sources: f, logger: slog.New(slog.DiscardHandler)}
			got, err := sets.Resolve(t.Context(), d)
			if err != nil || len(got) != 2 {
				t.Fatalf("Resolve() = %+v, %v; want both images", got, err)
			}
			for _, i := range got {
				kept, was := slices.Contains(tt.kept, i.Repository), i.Tag != d.Commit.SHA
				if kept != was || kept == slices.Contains(resolver.asked, i.Repository) {
					t.Errorf("%s resolved to %+v, want kept = %t", i.Repository, i, kept)
				}
				if old, _ := f.baseline.Deployed().Of(i.Repository); kept && (i.Digest != old.Digest || i.Tag != old.Tag) {
					t.Errorf("%s kept as %+v, want the running %+v with the commit it was built from", i.Repository, i, old)
				}
			}
			if !slices.Equal(f.compared, tt.wantCompared) {
				t.Errorf("compared from %v, want %v: the commits the images were built from", f.compared, tt.wantCompared)
			}
		})
	}
}

func TestImageSetsReportTheMissingImageThatRunsOutFirst(t *testing.T) {
	t.Parallel()

	timeout := func(d time.Duration) *config.Duration { return new(config.Duration(d)) }
	images := []config.AppImage{
		{Repository: "ghcr.io/example-user/api", ResolveTimeout: timeout(2 * time.Hour)},
		{Repository: "ghcr.io/example-user/web", ResolveTimeout: timeout(time.Hour)},
		{Repository: "ghcr.io/example-user/worker"},
	}
	resolver := &tagResolver{missing: map[string]bool{images[0].Repository: true, images[1].Repository: true}}
	sets := imageSets{apps: catalogApps{"shop": {app: config.App{Name: "shop", Images: images}}}, resolver: resolver, logger: slog.New(slog.DiscardHandler)}
	d := core.Deployment{Target: core.AppTarget("shop"), Commit: core.Commit{SHA: strings.Repeat("2", 40)}}
	set, err := sets.Resolve(t.Context(), d)
	missing, ok := errors.AsType[*engine.ImageNotReadyError](err)
	if set != nil || !ok || !strings.HasPrefix(missing.Image, images[1].Repository) || missing.Timeout != time.Hour {
		t.Errorf("Resolve() = %+v, %v; want no set and the image whose time runs out first", set, err)
	}
	if got := sets.Timeout(d.Target); got != 2*time.Hour {
		t.Errorf("Timeout() = %s, want the longest", got)
	}
}
