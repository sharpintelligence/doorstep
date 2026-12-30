package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
	"github.com/sharpintelligence/doorstep/internal/gates"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
	"github.com/sharpintelligence/doorstep/internal/metrics"
	"github.com/sharpintelligence/doorstep/internal/store"
)

func (w appWiring) staging() engine.StagingSettings {
	return engine.StagingSettings{Enabled: w.app.Staging.Enabled, Timeout: w.app.Staging.TimeoutOrDefault()}
}

func (w appWiring) stagingTarget() gitops.StagingTarget {
	a := w.app
	repo := a.GitOpsRepo()
	branch := gitops.StagingBranch{Owner: repo.Owner(), Repo: repo.Name(), Branch: a.Staging.Branch}
	if a.Promoted() {
		return gitops.StagingTarget{
			StagingBranch: branch,
			GitOpsBranch:  a.Source.Branch,
			Overlay:       a.Staging.Path,
			Paths:         slices.Clone(a.Promote.Paths),
		}
	}
	return gitops.StagingTarget{
		StagingBranch:   branch,
		GitOpsBranch:    a.GitOps.Branch,
		Overlay:         a.Staging.Path,
		ImageRepository: a.Image.Repository,
		Images:          w.images(),
		PinSourceRef:    a.GitOps.PinSourceRef,
	}
}

func (c catalogApps) Staging(t core.Target) engine.StagingSettings {
	a, ok := c.byTarget(t)
	if !ok {
		return engine.StagingSettings{}
	}
	return a.staging()
}

func (c catalogApps) staged() []appWiring {
	var out []appWiring
	for _, name := range slices.Sorted(maps.Keys(c)) {
		if c[name].app.Staging.Enabled {
			out = append(out, c[name])
		}
	}
	return out
}

type stagingWriter interface {
	Stage(ctx context.Context, t gitops.StagingTarget, run core.StagingRun, candidate gitops.StagingCandidate) (gitops.Staged, error)
	Unstage(ctx context.Context, b gitops.StagingBranch, path string) (bool, error)
	StagingFiles(ctx context.Context, b gitops.StagingBranch) ([]gitops.StagedFile, error)
}

type stager struct {
	writer       stagingWriter
	applications applicationInspector
	apps         catalogApps
	promoter     engine.Promoter
}

func (s stager) app(d core.Deployment) (appWiring, error) {
	a, ok := s.apps.byTarget(d.Target)
	if !ok || !a.app.Staging.Enabled {
		return appWiring{}, fmt.Errorf("%w: staging is not configured for %s", engine.ErrPermanent, d.Target)
	}
	return a, nil
}

func (s stager) Location(d core.Deployment) (core.StagingLocation, error) {
	a, err := s.app(d)
	if err != nil {
		return core.StagingLocation{}, err
	}
	return locationOf(a.stagingTarget().StagingBranch), nil
}

func locationOf(b gitops.StagingBranch) core.StagingLocation {
	return core.StagingLocation{Repository: b.Owner + "/" + b.Repo, Branch: b.Branch}
}

func branchOf(l core.StagingLocation) gitops.StagingBranch {
	repo := config.RepoName(l.Repository)
	return gitops.StagingBranch{Owner: repo.Owner(), Repo: repo.Name(), Branch: l.Branch}
}

func (s stager) Stage(ctx context.Context, d core.Deployment, run core.StagingRun) error {
	a, err := s.app(d)
	if err != nil {
		return err
	}
	candidate := gitops.StagingCandidate{Digest: d.Digest, Commit: d.Commit}
	if len(d.Images) > 0 {
		candidate.Digest = ""
		for _, i := range d.Images {
			candidate.Images = append(candidate.Images, stagingImage(i.Repository, i.Digest))
		}
	}
	if a.app.Promoted() && len(a.app.Promote.Images) > 0 {
		if s.promoter == nil {
			return fmt.Errorf("%w: %s pins images but no promoter is configured", engine.ErrPermanent, d.Target)
		}
		pins, err := s.promoter.Pins(ctx, d)
		if err != nil {
			return err
		}
		for _, p := range pins {
			candidate.Images = append(candidate.Images, stagingImage(p.Repository, p.Digest))
		}
	}
	_, err = s.writer.Stage(ctx, a.stagingTarget(), run, candidate)
	return classifyStagingError(err)
}

func stagingImage(repository string, digest core.Digest) gitops.StagingImage {
	return gitops.StagingImage{Repository: repository, Digest: string(digest), Reference: repository + "@" + string(digest)}
}

func (s stager) Unstage(ctx context.Context, d core.Deployment, run core.StagingRun) error {
	branch := branchOf(run.Location)
	if run.Location.IsZero() {
		a, ok := s.apps.byTarget(d.Target)
		if !ok {
			return fmt.Errorf("%w: run %s records no staging branch and %s is not configured", engine.ErrPermanent, run.Environment(), d.Target)
		}
		branch = a.stagingTarget().StagingBranch
	}
	_, err := s.writer.Unstage(ctx, branch, gitops.StagingPath(run))
	return classifyStagingError(err)
}

func (s stager) Ready(ctx context.Context, d core.Deployment, run core.StagingRun) (engine.StagingStatus, error) {
	a, err := s.app(d)
	if err != nil {
		return engine.StagingStatus{}, err
	}
	name := a.app.ArgoCD.Namespace + "/" + run.Environment()
	status, err := s.applications.Inspect(ctx, a.app.ArgoCD.Namespace, run.Environment())
	switch {
	case errors.Is(err, core.ErrSyncTargetNotFound):
		return engine.StagingStatus{Detail: "Argo CD Application " + name + " does not exist yet; waiting for the ApplicationSet to render it"}, nil
	case errors.Is(err, core.ErrSyncForbidden):
		return engine.StagingStatus{}, fmt.Errorf("%w: %w", engine.ErrPermanent, err)
	case err != nil:
		return engine.StagingStatus{}, err
	case status.State != core.SyncSynced || status.OperationInProgress():
		detail := fmt.Sprintf("Argo CD Application %s is %s", name, orUnknownState(string(status.State)))
		if status.OperationInProgress() {
			detail += " with an operation " + status.OperationPhase
		}
		return engine.StagingStatus{Exists: true, Detail: detail}, nil
	}
	return engine.StagingStatus{Exists: true, Ready: true, Detail: "Argo CD Application " + name + " is synced"}, nil
}

func orUnknownState(s string) string {
	if s == "" {
		return "in an unknown sync state"
	}
	return strings.ReplaceAll(s, "_", " ")
}

func (s stager) branches(recorded []core.StagingLocation) []gitops.StagingBranch {
	var out []gitops.StagingBranch
	for _, a := range s.apps.staged() {
		b := a.stagingTarget().StagingBranch
		if !slices.Contains(out, b) {
			out = append(out, b)
		}
	}
	for _, l := range recorded {
		b := branchOf(l)
		if b.Owner != "" && b.Repo != "" && b.Branch != "" && !slices.Contains(out, b) {
			out = append(out, b)
		}
	}
	return out
}

func (s stager) Live(ctx context.Context, recorded []core.StagingLocation) ([]engine.StagedFile, error) {
	var (
		out  []engine.StagedFile
		errs []error
	)
	for _, b := range s.branches(recorded) {
		files, err := s.writer.StagingFiles(ctx, b)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, f := range files {
			out = append(out, engine.StagedFile{Repository: b.Owner + "/" + b.Repo, Branch: b.Branch, Path: f.Path, Run: f.Run, Valid: f.Valid})
		}
	}
	return out, errors.Join(errs...)
}

func (s stager) Remove(ctx context.Context, f engine.StagedFile) error {
	_, err := s.writer.Unstage(ctx, branchOf(core.StagingLocation{Repository: f.Repository, Branch: f.Branch}), f.Path)
	return classifyStagingError(err)
}

func classifyStagingError(err error) error {
	if err == nil {
		return nil
	}
	for _, sentinel := range []error{gitops.ErrInvalidStagingRequest, gitops.ErrStagingFileMismatch, gitops.ErrBranchProtected, github.ErrFileTooLarge, github.ErrNotAFile} {
		if errors.Is(err, sentinel) {
			return fmt.Errorf("%w: %w", engine.ErrPermanent, err)
		}
	}
	return err
}

type stagingRecorder interface {
	Recorded(ctx context.Context, d core.Deployment, kind metrics.GateKind, r core.GateResult)
}

type stagingLockStore interface {
	ListGateResults(ctx context.Context, id core.DeploymentID) ([]core.GateResult, error)
	ReleaseStaging(ctx context.Context, r store.StagingRelease) (store.StagingReleased, error)
}

type stagingLock struct {
	store    stagingLockStore
	recorder stagingRecorder
	shared   func(app string) (string, []string)
}

func (l stagingLock) sharedApplication(t core.Target) store.SharedApplication {
	if l.shared == nil {
		return store.SharedApplication{}
	}
	application, apps := l.shared(t.App)
	return store.NewSharedApplication(t, application, apps)
}

func (l stagingLock) Held(ctx context.Context, id core.DeploymentID) (bool, error) {
	results, err := l.store.ListGateResults(ctx, id)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(results, func(r core.GateResult) bool {
		return r.Name == config.StagingLockGate && r.Phase == core.GatePhaseStaging
	}), nil
}

func (l stagingLock) Release(ctx context.Context, d core.Deployment, t engine.Transition) (core.Deployment, bool, error) {
	released, err := l.store.ReleaseStaging(ctx, store.StagingRelease{
		Transition: storeTransition(t),
		Gate:       core.GateResult{DeploymentID: d.ID, Name: config.StagingLockGate, Type: string(config.GateLock), Phase: core.GatePhaseStaging},
		Judge: func(locks []core.Lock) (core.GateStatus, string, json.RawMessage, error) {
			ev, err := gates.LockVerdict(locks)
			return ev.Status, ev.Message, ev.Evidence, err
		},
		Shared: l.sharedApplication,
	})
	if err != nil {
		return d, false, err
	}
	if released.Changed {
		l.recorder.Recorded(ctx, released.Deployment, metrics.GateKindLock, released.Gate)
	}
	return released.Deployment, released.Released, nil
}
