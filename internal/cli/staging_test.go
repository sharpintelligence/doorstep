package cli

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

func stagedCatalogApps(t *testing.T) catalogApps {
	t.Helper()
	return newCatalogApps(loadCatalog(t, `
apps:
  - name: blog
    source:
      repo: example-user/blog
    image:
      repository: ghcr.io/example-user/blog
    gitops:
      repo: example-user/homelab
      path: apps/blog
    argocd:
      namespace: gitops
    staging:
      enabled: true
      path: apps/blog-staging
  - name: api
    source:
      repo: example-org/api
    image:
      repository: ghcr.io/example-org/api
    gitops:
      repo: example-org/platform
      path: apps/api
`))
}

func TestStagerReady(t *testing.T) {
	t.Parallel()

	run := core.StagingRun{App: "blog", Deployment: 42, Nonce: "a1b2c3"}
	tests := []struct {
		name      string
		status    core.SyncStatus
		err       error
		wantReady bool
		wantErr   error
		want      string
	}{
		{name: "synced", status: core.SyncStatus{State: core.SyncSynced, Health: core.Health{Status: core.HealthProgressing}}, wantReady: true, want: "is synced"},
		{name: "missing", err: fmt.Errorf("get: %w", core.ErrSyncTargetNotFound), want: "does not exist yet"},
		{name: "out of sync", status: core.SyncStatus{State: core.SyncOutOfSync}, want: "is out of sync"},
		{name: "operation running", status: core.SyncStatus{State: core.SyncSynced, OperationPhase: core.OperationRunning}, want: "with an operation Running"},
		{name: "forbidden", err: core.ErrSyncForbidden, wantErr: engine.ErrPermanent},
		{name: "unreachable", err: errors.New("connection refused"), wantErr: errors.New("")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reader := &fakeStatusReader{status: tt.status, err: tt.err}
			s := stager{applications: reader, apps: stagedCatalogApps(t)}
			got, err := s.Ready(t.Context(), core.Deployment{Target: core.AppTarget("blog")}, run)
			switch {
			case tt.wantErr != nil && err == nil:
				t.Fatalf("Ready() = %+v, want an error", got)
			case tt.wantErr != nil && tt.wantErr.Error() != "" && !errors.Is(err, tt.wantErr):
				t.Fatalf("Ready() error = %v, want %v", err, tt.wantErr)
			case tt.wantErr == nil && err != nil:
				t.Fatalf("Ready() error = %v", err)
			}
			if got.Ready != tt.wantReady || !strings.Contains(got.Detail, tt.want) {
				t.Errorf("Ready() = %+v, want ready %t and %q", got, tt.wantReady, tt.want)
			}
			if reader.asked[0] != "gitops/blog-stage-42-a1b2c3" {
				t.Errorf("asked for %s", reader.asked[0])
			}
		})
	}

	s := stager{applications: &fakeStatusReader{}, apps: stagedCatalogApps(t)}
	if _, err := s.Ready(t.Context(), core.Deployment{Target: core.AppTarget("api")}, run); !errors.Is(err, engine.ErrPermanent) {
		t.Errorf("Ready() for an app without staging error = %v", err)
	}
}

func TestStagerTargetsAndBranches(t *testing.T) {
	t.Parallel()

	apps := stagedCatalogApps(t)
	if got := apps.Staging(core.AppTarget("blog")); !got.Enabled || got.Timeout != config.DefaultStagingTimeout {
		t.Errorf("Staging(blog) = %+v", got)
	}
	if got := apps.Staging(core.AppTarget("api")); got.Enabled {
		t.Errorf("Staging(api) = %+v", got)
	}
	want := gitops.StagingTarget{
		StagingBranch:   gitops.StagingBranch{Owner: "example-user", Repo: "homelab", Branch: config.DefaultStagingBranch},
		GitOpsBranch:    "main",
		Overlay:         "apps/blog-staging",
		ImageRepository: "ghcr.io/example-user/blog",
	}
	if got := apps["blog"].stagingTarget(); !reflect.DeepEqual(got, want) {
		t.Errorf("stagingTarget() = %+v, want %+v", got, want)
	}
	if got := (stager{apps: apps}).branches(nil); len(got) != 1 || got[0] != want.StagingBranch {
		t.Errorf("branches() = %+v", got)
	}
	removed := core.StagingLocation{Repository: "example-org/platform", Branch: "old-staging"}
	got := (stager{apps: apps}).branches([]core.StagingLocation{locationOf(want.StagingBranch), removed})
	if len(got) != 2 || got[1] != (gitops.StagingBranch{Owner: "example-org", Repo: "platform", Branch: "old-staging"}) {
		t.Errorf("branches(recorded) = %+v, want the configured branch and the recorded one", got)
	}
	if loc, err := (stager{apps: apps}).Location(core.Deployment{Target: core.AppTarget("blog")}); err != nil || loc != locationOf(want.StagingBranch) {
		t.Errorf("Location(blog) = %+v, %v", loc, err)
	}
}

func TestClassifyStagingError(t *testing.T) {
	t.Parallel()

	for _, err := range []error{gitops.ErrInvalidStagingRequest, gitops.ErrBranchProtected, github.ErrFileTooLarge} {
		if got := classifyStagingError(fmt.Errorf("stage: %w", err)); !errors.Is(got, engine.ErrPermanent) {
			t.Errorf("classifyStagingError(%v) = %v, want permanent", err, got)
		}
	}
	if got := classifyStagingError(gitops.ErrConflict); errors.Is(got, engine.ErrPermanent) {
		t.Errorf("classifyStagingError(conflict) = %v, want transient", got)
	}
	if classifyStagingError(nil) != nil {
		t.Error("classifyStagingError(nil) != nil")
	}
}

type recordingStagingWriter struct {
	stagingWriter
	target    gitops.StagingTarget
	candidate gitops.StagingCandidate
}

func (w *recordingStagingWriter) Stage(_ context.Context, t gitops.StagingTarget, _ core.StagingRun, c gitops.StagingCandidate) (gitops.Staged, error) {
	w.target, w.candidate = t, c
	return gitops.Staged{}, nil
}

func TestStagerStagesTheCandidateCommit(t *testing.T) {
	t.Parallel()

	const sha = "0123456789abcdef0123456789abcdef01234567"
	for _, pinSourceRef := range []bool{false, true} {
		t.Run(fmt.Sprintf("pin_source_ref %t", pinSourceRef), func(t *testing.T) {
			t.Parallel()
			apps := newCatalogApps(loadCatalog(t, fmt.Sprintf(`
apps:
  - name: blog
    source:
      repo: example-user/blog
    image:
      repository: ghcr.io/example-user/blog
    gitops:
      repo: example-user/homelab
      path: apps/blog
      pin_source_ref: %t
    staging:
      enabled: true
      path: apps/blog-staging
`, pinSourceRef)))
			writer := &recordingStagingWriter{}
			d := core.Deployment{
				Target: core.AppTarget("blog"),
				Commit: core.Commit{Repository: "example-user/blog", SHA: sha},
				Digest: core.Digest("sha256:" + strings.Repeat("a", 64)),
			}
			if err := (stager{writer: writer, apps: apps}).Stage(t.Context(), d, core.StagingRun{App: "blog", Deployment: 42, Nonce: "a1b2c3"}); err != nil {
				t.Fatalf("Stage() error = %v", err)
			}
			if writer.target.PinSourceRef != pinSourceRef {
				t.Errorf("PinSourceRef = %t, want %t", writer.target.PinSourceRef, pinSourceRef)
			}
			if want := (gitops.StagingCandidate{Digest: d.Digest, Commit: d.Commit}); !reflect.DeepEqual(writer.candidate, want) {
				t.Errorf("candidate = %+v, want %+v", writer.candidate, want)
			}
		})
	}
}

func TestStagerStagesAPromotedAppAtItsMergedCommit(t *testing.T) {
	t.Parallel()

	apps := newCatalogApps(loadCatalog(t, `
apps:
  - name: ntfy
    source:
      repo: example-user/homelab
    promote:
      paths: [kubernetes/apps/ntfy, kubernetes/app-baseline]
    staging:
      enabled: true
      path: kubernetes/staging/ntfy
`))
	want := gitops.StagingTarget{
		StagingBranch: gitops.StagingBranch{Owner: "example-user", Repo: "homelab", Branch: config.PromotedStagingBranch},
		GitOpsBranch:  "main",
		Overlay:       "kubernetes/staging/ntfy",
		Paths:         []string{"kubernetes/apps/ntfy", "kubernetes/app-baseline"},
	}
	if got := apps["ntfy"].stagingTarget(); !reflect.DeepEqual(got, want) {
		t.Errorf("stagingTarget() = %+v, want %+v", got, want)
	}
	writer := &recordingStagingWriter{}
	d := core.Deployment{
		Target: core.AppTarget("ntfy"),
		Commit: core.Commit{Repository: "example-user/homelab", SHA: "0123456789abcdef0123456789abcdef01234567"},
	}
	if err := (stager{writer: writer, apps: apps}).Stage(t.Context(), d, core.StagingRun{App: "ntfy", Deployment: 42, Nonce: "a1b2c3"}); err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	if want := (gitops.StagingCandidate{Commit: d.Commit}); !reflect.DeepEqual(writer.candidate, want) {
		t.Errorf("candidate = %+v, want %+v", writer.candidate, want)
	}
}

type pinsPromoter struct {
	engine.Promoter
	pins []engine.ImagePin
}

func (p pinsPromoter) Pins(context.Context, core.Deployment) ([]engine.ImagePin, error) {
	return p.pins, nil
}

func TestStagerStagesThePinsAPromotionWillWrite(t *testing.T) {
	t.Parallel()

	apps := newCatalogApps(loadCatalog(t, `
apps:
  - name: ntfy
    source:
      repo: example-user/homelab
    promote:
      paths: [kubernetes/apps/ntfy, kubernetes/app-baseline]
      images:
        - repository: registry.example.com/private/worker
          paths: [images/worker]
          pin:
            path: kubernetes/apps/ntfy
    staging:
      enabled: true
      path: kubernetes/staging/ntfy
`))
	digest := core.Digest("sha256:" + strings.Repeat("b", 64))
	writer := &recordingStagingWriter{}
	d := core.Deployment{
		Target: core.AppTarget("ntfy"),
		Commit: core.Commit{Repository: "example-user/homelab", SHA: "0123456789abcdef0123456789abcdef01234567"},
	}
	promoter := pinsPromoter{pins: []engine.ImagePin{{Repository: "registry.example.com/private/worker", Digest: digest}}}
	if err := (stager{writer: writer, apps: apps, promoter: promoter}).Stage(t.Context(), d, core.StagingRun{App: "ntfy", Deployment: 42, Nonce: "a1b2c3"}); err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	want := gitops.StagingCandidate{Commit: d.Commit, Images: []gitops.StagingImage{{
		Repository: "registry.example.com/private/worker", Digest: string(digest), Reference: "registry.example.com/private/worker@" + string(digest),
	}}}
	if !reflect.DeepEqual(writer.candidate, want) {
		t.Errorf("candidate = %+v, want %+v", writer.candidate, want)
	}
}
