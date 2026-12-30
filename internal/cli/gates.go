package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/gates"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/intake"
	"github.com/sharpintelligence/doorstep/internal/locks"
	"github.com/sharpintelligence/doorstep/internal/metrics"
	"github.com/sharpintelligence/doorstep/internal/notify"
	"github.com/sharpintelligence/doorstep/internal/store"
)

type gateDeps struct {
	store     *store.Store
	githubApp *github.App
	locks     *locks.Service
	watcher   *argocd.Watcher
	catalog   config.Catalog
	config    config.Config
	recorder  *metrics.Recorder
	logger    *slog.Logger
	lookupEnv LookupEnv

	statusMirror *notify.GateStatuses
}

type gateRegistrar func(r *gates.Registry, deps gateDeps) error

func gateRegistrars() []gateRegistrar {
	return []gateRegistrar{registerBuiltinGates, registerPrometheusGateFromDeps, registerJobGateFromDeps, registerExternalGateFromDeps, registerBackupGateFromDeps}
}

func gateObservers(deps gateDeps) []gates.Observer {
	if deps.statusMirror == nil {
		return nil
	}
	return []gates.Observer{deps.statusMirror}
}

func registerBuiltinGates(r *gates.Registry, deps gateDeps) error {
	return gates.RegisterBuiltins(r, gates.Builtins{
		Tracked:      deps.store,
		Live:         intake.LiveChecks{Source: intake.GitHub{Clients: deps.githubApp}},
		Freezes:      deps.locks,
		Applications: newArgoApplications(deps.watcher),
	})
}

func registerPrometheusGateFromDeps(r *gates.Registry, deps gateDeps) error {
	return registerPrometheusGate(r, deps.catalog, secretSource{lookupEnv: deps.lookupEnv, readFile: config.ReadSecretFile})
}

func registerExternalGateFromDeps(r *gates.Registry, deps gateDeps) error {
	return gates.RegisterExternal(r, deps.store)
}

func registerBackupGateFromDeps(r *gates.Registry, deps gateDeps) error {
	var runner gates.BackupRunner
	if catalogRunsBackups(deps.catalog) {
		var err error
		runner, err = newBackupRunner(deps.config.Kubernetes, deps.lookupEnv)
		if err != nil {
			return err
		}
	}
	return registerBackupGate(r, deps.lookupEnv, userAgent(), time.Now, runner, deps.logger)
}

func registerJobGateFromDeps(r *gates.Registry, deps gateDeps) error {
	if !catalogUsesGate(deps.catalog, config.GateJob) {
		return nil
	}
	client, err := newKubeClient(deps.config.Kubernetes, deps.lookupEnv, os.ReadFile)
	if err != nil {
		return err
	}
	return registerJobGate(r, client, newArgoApplications(deps.watcher))
}

func catalogUsesGate(catalog config.Catalog, gateType config.GateType) bool {
	for _, app := range catalog.Apps {
		for _, gate := range app.Gates.All() {
			if gate.Type == gateType {
				return true
			}
		}
	}
	return false
}

func newGateEvaluator(deps gateDeps) (*gates.Evaluator, error) {
	registry := gates.NewRegistry()
	for _, register := range gateRegistrars() {
		if err := register(registry, deps); err != nil {
			return nil, err
		}
	}
	plans, err := registry.Plans(deps.catalog)
	if err != nil {
		return nil, fmt.Errorf("gates: %w", err)
	}
	return gates.NewEvaluator(gates.Options{
		Store:     deps.store,
		Plans:     plans,
		Metrics:   deps.recorder,
		Observers: gateObservers(deps),
		Logger:    deps.logger,
	})
}

type applicationInspector interface {
	Inspect(ctx context.Context, namespace, name string) (core.SyncStatus, error)
}

type deployedInspector interface {
	applicationInspector
	InspectDeployed(ctx context.Context, t core.Target, pin string) (core.SyncStatus, error)
}

type argoApplications struct {
	watcher deployedInspector
}

func newArgoApplications(watcher deployedInspector) argoApplications {
	return argoApplications{watcher: watcher}
}

func (a argoApplications) Application(ctx context.Context, namespace, name string) (gates.Application, error) {
	return gatesApplication(a.watcher.Inspect(ctx, namespace, name))
}

func (a argoApplications) DeployedApplication(ctx context.Context, t core.Target, pin string) (gates.Application, error) {
	return gatesApplication(a.watcher.InspectDeployed(ctx, t, pin))
}

func gatesApplication(status core.SyncStatus, err error) (gates.Application, error) {
	if errors.Is(err, core.ErrSyncTargetNotFound) {
		return gates.Application{}, fmt.Errorf("%w: %w", gates.ErrApplicationNotFound, err)
	}
	if err != nil {
		return gates.Application{}, err
	}
	return gates.Application{
		SyncStatus:            gateSyncStatus(status.State),
		Revision:              status.Revision,
		Revisions:             status.Revisions,
		Health:                gateHealth(status.Health.Status),
		HealthMessage:         status.Health.Message,
		OperationBehind:       status.OperationBehind,
		OperationPhase:        status.OperationPhase,
		OperationStartedAt:    status.OperationStartedAt,
		OperationFinishedAt:   status.OperationFinishedAt,
		LastOperation:         status.LastOperation,
		RepositoryUnreachable: repositoryUnreachable(status.Failure),
	}, nil
}

func repositoryUnreachable(f *core.SyncFailure) string {
	if f == nil || f.Reason != core.SyncReasonRepoUnreachable {
		return ""
	}
	return f.Message
}

func gateSyncStatus(s core.SyncState) string {
	switch s {
	case core.SyncSynced:
		return gates.SyncSynced
	case core.SyncOutOfSync:
		return gates.SyncOutOfSync
	case core.SyncUnknown:
		return gates.SyncUnknown
	default:
		return gates.SyncUnknown
	}
}

func gateHealth(h core.HealthStatus) string {
	switch h {
	case core.HealthHealthy:
		return gates.HealthHealthy
	case core.HealthProgressing:
		return gates.HealthProgressing
	case core.HealthDegraded:
		return gates.HealthDegraded
	case core.HealthSuspended:
		return gates.HealthSuspended
	case core.HealthMissing:
		return gates.HealthMissing
	case core.HealthUnknown:
		return gates.HealthUnknown
	default:
		return gates.HealthUnknown
	}
}
