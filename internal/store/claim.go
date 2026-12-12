package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type Claim struct {
	Attempt        int
	LeaseExpiresAt time.Time
	Priority       core.Priority
	PreviousHolder string
	ExpiredLease   *time.Time
	Skipped        []SkippedTarget
}

type SkipReason string

const (
	SkipLeased SkipReason = "leased"
	SkipFrozen SkipReason = "frozen"
	SkipShared SkipReason = "shared"
	SkipAfter  SkipReason = "promote_after"
)

type SharedApplication struct {
	Key   string
	Peers []core.Target
}

type Shared func(core.Target) SharedApplication

func NewSharedApplication(t core.Target, key string, apps []string) SharedApplication {
	shared := SharedApplication{Key: key}
	for _, app := range apps {
		shared.Peers = append(shared.Peers, core.Target{App: app, Environment: t.Environment})
	}
	return shared
}

type SkippedTarget struct {
	AppID  AppID
	Reason SkipReason
}

const claimSQL = `
WITH head AS (
    SELECT q.deployment_id, coalesce(q.lease_owner, q.last_lease_owner, '') AS previous_holder,
        CASE WHEN q.lease_owner IS NOT NULL THEN q.lease_expires_at END AS expired_lease
    FROM queue_entries q
    JOIN deployments d ON d.id = q.deployment_id
    JOIN apps a ON a.id = q.app_id
    WHERE d.state = ANY($3::text[])
      AND NOT q.app_id = ANY($4::bigint[])
      AND q.available_at <= now()
      AND (q.lease_expires_at IS NULL OR q.lease_expires_at <= now())
      AND (d.state <> $5 OR d.kind = $6 OR NOT EXISTS (
          SELECT 1
          FROM locks l
          WHERE l.kind = $7
            AND (l.app_id = q.app_id OR l.app_id IS NULL)
            AND (l.expires_at IS NULL OR l.expires_at > now())
      ))
      AND NOT EXISTS (
          SELECT 1
          FROM queue_entries o
          JOIN deployments od ON od.id = o.deployment_id
          WHERE o.app_id = q.app_id
            AND o.deployment_id <> q.deployment_id
            AND (
                o.lease_expires_at > now()
                OR (
                    od.state = ANY($3::text[])
                    AND (od.state <> 'queued', o.priority, -o.deployment_id)
                        > (d.state <> 'queued', q.priority, -q.deployment_id)
                )
            )
      )
    ORDER BY (d.state <> 'queued') DESC, q.priority DESC, q.deployment_id
    LIMIT 1
    FOR NO KEY UPDATE OF q, a SKIP LOCKED
)
UPDATE queue_entries q
SET lease_owner = $1,
    lease_expires_at = now() + $2::interval,
    attempts = q.attempts + 1
FROM head
WHERE q.deployment_id = head.deployment_id
RETURNING q.deployment_id, q.app_id, q.attempts, q.lease_expires_at, q.priority, head.previous_holder, head.expired_lease`

const recheckClaimSQL = `
SELECT
    EXISTS (
        SELECT 1
        FROM queue_entries
        WHERE app_id = $1
          AND deployment_id <> $2
          AND lease_expires_at > now()
    ),
    EXISTS (
        SELECT 1
        FROM deployments d
        WHERE d.id = $2
          AND d.state = $3
          AND d.kind <> $4
          AND EXISTS (
              SELECT 1
              FROM locks l
              WHERE l.kind = $5
                AND (l.app_id = $1 OR l.app_id IS NULL)
                AND (l.expires_at IS NULL OR l.expires_at > now())
          )
    )`

const lockSharedApplicationSQL = `SELECT pg_advisory_xact_lock(hashtext('doorstep:shared-application:' || current_schema()), hashtext($1))`

const sharedHolderSQL = `
WITH peers AS (
    SELECT a.id, a.name
    FROM apps a
    JOIN unnest($1::text[], $2::text[]) AS p (name, environment)
        ON a.name = p.name AND a.environment = p.environment
),
peer_deployments AS NOT MATERIALIZED (
    SELECT d.id, d.number, d.state, d.kind, p.name AS app
    FROM deployments d
    JOIN peers p ON p.id = d.app_id
    WHERE NOT (
        d.state = $8
        AND EXISTS (
            SELECT 1 FROM gate_results g
            WHERE g.deployment_id = d.id AND g.phase = $9 AND g.name = $10 AND g.status = $11
        )
    )
)
SELECT holder.id, holder.number, holder.app
FROM (
    SELECT d.id, d.number, d.app, 0 AS rank
    FROM peer_deployments d
    WHERE d.state = ANY($3::text[])
    UNION ALL
    SELECT q.deployment_id, d.number, d.app, 1
    FROM queue_entries q
    JOIN peer_deployments d ON d.id = q.deployment_id
    WHERE q.lease_expires_at > now()
       OR (
           d.state = $4
           AND d.kind = $5
           AND q.available_at <= now()
           AND (q.priority, -q.deployment_id) > ($6::integer, -$7::bigint)
       )
) holder
ORDER BY holder.rank, holder.id
LIMIT 1`

type claimRejectedError struct {
	reason SkipReason
}

func (e *claimRejectedError) Error() string {
	return "target was " + string(e.reason) + " while claiming"
}

type claimResult struct {
	deployment core.Deployment
	claim      Claim
	appID      AppID
	superseded []core.DeploymentID
	found      bool
}

func (s *Store) Claim(ctx context.Context, workerID string, lease time.Duration) (core.Deployment, Claim, bool, error) {
	if err := validateClaimArgs(workerID, lease); err != nil {
		return core.Deployment{}, Claim{}, false, fmt.Errorf("claim: %w", err)
	}

	r, err := s.claimRetrying(ctx, workerID, lease, nil, Holds{})
	return r.deployment, r.claim, r.found, err
}

func validateClaimArgs(workerID string, lease time.Duration) error {
	if strings.TrimSpace(workerID) == "" {
		return errors.New("worker ID must not be empty")
	}
	if lease <= 0 {
		return fmt.Errorf("lease must be positive, got %s", lease)
	}
	return nil
}

func (s *Store) claimRetrying(ctx context.Context, workerID string, lease time.Duration, limit BatchLimit, holds Holds) (claimResult, error) {
	excluded := []AppID{}
	var skipped []SkippedTarget
	for {
		r, err := s.claimOnce(ctx, workerID, lease, excluded, limit, holds)
		if rejected, ok := errors.AsType[*claimRejectedError](err); ok {
			excluded = append(excluded, r.appID)
			skipped = append(skipped, SkippedTarget{AppID: r.appID, Reason: rejected.reason})
			continue
		}
		r.claim.Skipped = skipped
		return r, err
	}
}

func (s *Store) claimOnce(ctx context.Context, workerID string, lease time.Duration, excluded []AppID, limit BatchLimit, holds Holds) (claimResult, error) {
	var r claimResult
	err := s.InTx(ctx, func(tx *Store) error {
		if _, err := tx.db.Exec(ctx, lockGlobalFreezeSharedSQL); err != nil {
			return fmt.Errorf("wait for global freeze: %w", err)
		}
		var id core.DeploymentID
		err := tx.db.QueryRow(ctx, claimSQL, workerID, lease, core.ClaimableStates(), excluded,
			core.StateQueued, core.KindRollback, core.LockFreeze).
			Scan(&id, &r.appID, &r.claim.Attempt, &r.claim.LeaseExpiresAt, &r.claim.Priority, &r.claim.PreviousHolder, &r.claim.ExpiredLease)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim queue entry: %w", err)
		}

		var contended, frozen bool
		err = tx.db.QueryRow(ctx, recheckClaimSQL, r.appID, id, core.StateQueued, core.KindRollback, core.LockFreeze).
			Scan(&contended, &frozen)
		if err != nil {
			return fmt.Errorf("recheck claim of deployment %d: %w", id, err)
		}
		switch {
		case contended:
			return &claimRejectedError{reason: SkipLeased}
		case frozen:
			return &claimRejectedError{reason: SkipFrozen}
		}

		r.deployment, err = tx.GetDeployment(ctx, id)
		if err != nil {
			return err
		}
		if holds.Shared != nil && r.deployment.State == core.StateQueued {
			_, held, err := tx.lockSharedHolder(ctx, r.deployment.ID, r.claim.Priority, holds.Shared(r.deployment.Target))
			if err != nil {
				return err
			}
			if held {
				return &claimRejectedError{reason: SkipShared}
			}
		}
		r.found = true
		if limit != nil {
			if err := tx.batch(ctx, &r, workerID, lease, limit); err != nil {
				return err
			}
		}
		return tx.holdForPromotionOrder(ctx, r.deployment, holds.After)
	})
	if _, ok := errors.AsType[*claimRejectedError](err); ok {
		return claimResult{appID: r.appID}, err
	}
	if err != nil {
		return claimResult{}, err
	}
	return r, nil
}

func (s *Store) lockSharedHolder(ctx context.Context, id core.DeploymentID, priority core.Priority, shared SharedApplication) (core.QueueWait, bool, error) {
	if shared.Key == "" {
		return core.QueueWait{}, false, nil
	}
	if _, err := s.db.Exec(ctx, lockSharedApplicationSQL, shared.Key); err != nil {
		return core.QueueWait{}, false, fmt.Errorf("wait for apps sharing application %s: %w", shared.Key, err)
	}
	return s.sharedHolder(ctx, id, priority, shared)
}

func (s *Store) sharedHolder(ctx context.Context, id core.DeploymentID, priority core.Priority, shared SharedApplication) (core.QueueWait, bool, error) {
	if shared.Key == "" || len(shared.Peers) == 0 {
		return core.QueueWait{}, false, nil
	}
	names := make([]string, 0, len(shared.Peers))
	environments := make([]string, 0, len(shared.Peers))
	for _, p := range shared.Peers {
		names = append(names, p.App)
		environments = append(environments, p.Environment)
	}
	w := core.QueueWait{Reason: core.WaitSharedApplication, ArgoCDApplication: shared.Key}
	err := s.db.QueryRow(ctx, sharedHolderSQL, names, environments, core.ActiveStates(),
		core.StateQueued, core.KindRollback, priority, id,
		core.StateStaging, core.GatePhaseStaging, core.StagingLockGate, core.GatePending).Scan(&w.DeploymentID, &w.DeploymentNumber, &w.App)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.QueueWait{}, false, nil
	}
	if err != nil {
		return core.QueueWait{}, false, fmt.Errorf("check apps sharing application %s: %w", shared.Key, err)
	}
	return w, true, nil
}

func (s *Store) FillWaits(ctx context.Context, entries []core.QueueEntry, holds Holds) error {
	now := time.Now()
	for i := range entries {
		e := &entries[i]
		if e.Position != 1 || e.InFlight() || e.Deployment.State != core.StateQueued {
			continue
		}
		w, held, err := s.wait(ctx, *e, now, holds)
		if err != nil {
			return fmt.Errorf("wait of deployment %d: %w", e.Deployment.ID, err)
		}
		if held {
			e.WaitingFor = &w
		}
	}
	return nil
}

func (s *Store) wait(ctx context.Context, e core.QueueEntry, now time.Time, holds Holds) (core.QueueWait, bool, error) {
	d := e.Deployment
	if d.Kind != core.KindRollback {
		locks, err := s.BlockingFreezes(ctx, d.Target)
		if err != nil {
			return core.QueueWait{}, false, err
		}
		if l, ok := core.BindingLock(locks); ok {
			if l.Global {
				return core.QueueWait{Reason: core.WaitGlobalFreeze, Lock: l}, true, nil
			}
			return core.QueueWait{Reason: core.WaitAppLocked, App: l.Target.App, Lock: l}, true, nil
		}
	}
	if e.AvailableAt.After(now) {
		return s.gateWait(ctx, e)
	}
	if holds.Shared != nil {
		w, held, err := s.sharedHolder(ctx, d.ID, e.Priority, holds.Shared(d.Target))
		if err != nil || held {
			return w, held, err
		}
	}
	if holds.After == nil {
		return core.QueueWait{}, false, nil
	}
	order, err := s.PromotionOrder(ctx, d, holds.After(d.Target))
	if err != nil || order.Wait == nil {
		return core.QueueWait{}, false, err
	}
	return *order.Wait, true, nil
}

func (s *Store) gateWait(ctx context.Context, e core.QueueEntry) (core.QueueWait, bool, error) {
	results, err := s.ListGateResults(ctx, e.Deployment.ID)
	if err != nil {
		return core.QueueWait{}, false, err
	}
	for _, g := range results {
		if g.Phase == core.GatePhaseBefore && g.Status == core.GatePending {
			retry := e.AvailableAt
			return core.QueueWait{Reason: core.WaitGatePending, Gate: g.Name, GateMessage: g.Message, RetryAt: &retry}, true, nil
		}
	}
	return core.QueueWait{}, false, nil
}
