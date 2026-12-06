package queue

import (
	"context"
	"log/slog"
	"slices"

	"maps"
	"sync"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const (
	DefaultLease = 60 * time.Second
	heldMemory   = 24 * time.Hour
)

type Options struct {
	Store    *store.Store
	Lease    time.Duration
	MaxBatch func(app string) int
	Shared   func(app string) (application string, peers []string)
	Logger   *slog.Logger
}

type Queue struct {
	store    *store.Store
	lease    time.Duration
	maxBatch func(app string) int
	shared   func(app string) (application string, peers []string)
	logger   *slog.Logger

	mu   sync.Mutex
	held map[heldKey]time.Time
}

type heldKey struct {
	worker     string
	deployment core.DeploymentID
}

type EnqueueOptions struct {
	Urgent bool
}

type EnqueueResult struct {
	Deployment core.Deployment
	Created    bool
}

type Claimed struct {
	Deployment     core.Deployment
	Attempt        int
	LeaseExpiresAt time.Time
	Priority       core.Priority
	PreviousHolder string
	Superseded     []core.DeploymentID
}

func New(opts Options) *Queue {
	q := &Queue{
		store:    opts.Store,
		lease:    opts.Lease,
		maxBatch: opts.MaxBatch,
		shared:   opts.Shared,
		logger:   opts.Logger,
		held:     map[heldKey]time.Time{},
	}
	if q.lease <= 0 {
		q.lease = DefaultLease
	}
	if q.maxBatch == nil {
		q.maxBatch = func(string) int { return 1 }
	}
	if q.logger == nil {
		q.logger = slog.New(slog.DiscardHandler)
	}
	return q
}

func PriorityFor(kind core.Kind, urgent bool) core.Priority {
	switch {
	case kind == core.KindRollback:
		return core.PriorityRollback
	case urgent:
		return core.PriorityUrgent
	default:
		return core.PriorityNormal
	}
}

func (q *Queue) Lease() time.Duration {
	return q.lease
}

func (q *Queue) Enqueue(ctx context.Context, d core.Deployment, opts EnqueueOptions) (EnqueueResult, error) {
	got, created, err := q.store.EnqueueDeployment(ctx, d, PriorityFor(d.Kind, opts.Urgent))
	if err != nil {
		return EnqueueResult{}, err
	}
	return EnqueueResult{Deployment: got, Created: created}, nil
}

func (q *Queue) Expedite(ctx context.Context, id core.DeploymentID, actor string) error {
	return q.store.ExpediteDeployment(ctx, id, core.PriorityUrgent, actor)
}

func (q *Queue) Claim(ctx context.Context, workerID string) (Claimed, bool, error) {
	got, ok, err := q.store.ClaimBatch(ctx, workerID, q.lease, func(t core.Target) int {
		return q.maxBatch(t.App)
	}, q.sharedApplication)
	if err != nil || !ok {
		return Claimed{}, false, err
	}
	log := q.logger.With(
		slog.Int64("deployment_id", int64(got.Deployment.ID)),
		slog.String("app", got.Deployment.Target.App),
		slog.String("target", got.Deployment.Target.String()),
	)
	if len(got.Superseded) > 0 {
		log.InfoContext(ctx, "deployments superseded", slog.Any("superseded", got.Superseded))
	}
	q.logClaim(ctx, log, got.Deployment, got.Claim, workerID)
	return Claimed{
		Deployment:     got.Deployment,
		Attempt:        got.Claim.Attempt,
		LeaseExpiresAt: got.Claim.LeaseExpiresAt,
		Priority:       got.Claim.Priority,
		PreviousHolder: got.Claim.PreviousHolder,
		Superseded:     got.Superseded,
	}, true, nil
}

func (q *Queue) sharedApplication(t core.Target) store.SharedApplication {
	if q.shared == nil {
		return store.SharedApplication{}
	}
	application, apps := q.shared(t.App)
	shared := store.SharedApplication{Key: application}
	for _, app := range apps {
		shared.Peers = append(shared.Peers, core.Target{App: app, Environment: t.Environment})
	}
	return shared
}

func (q *Queue) logClaim(ctx context.Context, log *slog.Logger, d core.Deployment, c store.Claim, workerID string) {
	if c.PreviousHolder == workerID {
		return
	}
	attrs := []any{
		slog.String("state", string(d.State)),
		slog.String("holder", workerID),
		slog.Int("attempt", c.Attempt),
	}
	if c.PreviousHolder != "" {
		attrs = append(attrs, slog.String("previous_holder", c.PreviousHolder))
	}
	switch {
	case !q.firstHold(workerID, d.ID):
		log.DebugContext(ctx, "deployment resumed", attrs...)
	case c.PreviousHolder == "" && d.State == core.StateQueued:
		log.InfoContext(ctx, "deployment claimed", attrs...)
	default:
		log.InfoContext(ctx, "deployment resumed", attrs...)
	}
}

func (q *Queue) firstHold(workerID string, id core.DeploymentID) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(q.held, func(_ heldKey, at time.Time) bool {
		return now.Sub(at) > heldMemory
	})
	key := heldKey{worker: workerID, deployment: id}
	_, seen := q.held[key]
	q.held[key] = now
	return !seen
}

func (q *Queue) Heartbeat(ctx context.Context, id core.DeploymentID, workerID string) (time.Time, error) {
	return q.store.HeartbeatQueueEntry(ctx, id, workerID, q.lease)
}

func (q *Queue) Release(ctx context.Context, id core.DeploymentID, workerID string, delay time.Duration) error {
	return q.store.ReleaseQueueEntry(ctx, id, workerID, max(delay, 0))
}

func (q *Queue) Complete(ctx context.Context, id core.DeploymentID, workerID string) error {
	return q.store.CompleteQueueEntry(ctx, id, workerID)
}

func (q *Queue) Entries(ctx context.Context, app string) ([]core.QueueEntry, error) {
	return q.store.QueueEntries(ctx, app)
}

func (q *Queue) AppEntries(ctx context.Context, app string) ([]core.QueueEntry, error) {
	entries, err := q.store.QueueEntries(ctx, app)
	if err != nil {
		return nil, err
	}
	q.fillWaits(ctx, app, entries)
	return entries, nil
}

func (q *Queue) DeploymentWait(ctx context.Context, d core.Deployment) *core.QueueWait {
	if d.State != core.StateQueued {
		return nil
	}
	entries, err := q.store.QueueEntries(ctx, d.Target.App)
	if err != nil {
		q.logger.WarnContext(ctx, "deployment shown without wait reason", slog.Int64("deployment_id", int64(d.ID)), slog.Any("error", err))
		return nil
	}
	i := slices.IndexFunc(entries, func(e core.QueueEntry) bool { return e.Deployment.ID == d.ID })
	if i < 0 || entries[i].Position != 1 || entries[i].InFlight() || entries[i].Deployment.State != core.StateQueued {
		return nil
	}
	head := entries[i : i+1]
	q.fillWaits(ctx, d.Target.App, head)
	return head[0].WaitingFor
}

func (q *Queue) fillWaits(ctx context.Context, app string, entries []core.QueueEntry) {
	var shared store.Shared
	if q.shared != nil {
		shared = q.sharedApplication
	}
	if err := q.store.FillWaits(ctx, entries, shared); err != nil {
		q.logger.WarnContext(ctx, "queue shown without wait reasons", slog.String("app", app), slog.Any("error", err))
		for i := range entries {
			entries[i].WaitingFor = nil
		}
	}
}

func (q *Queue) Depth(ctx context.Context) (int, error) {
	return q.store.QueueDepth(ctx)
}

func (q *Queue) Listen(ctx context.Context, wake func()) error {
	return q.store.ListenQueue(ctx, wake, q.logger)
}
